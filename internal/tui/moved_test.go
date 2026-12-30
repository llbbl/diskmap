package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// movedApp is a viewer with an archive in a temporary folder, which seems to be a drive.
type movedApp struct {
	*app
	home, data, archive string
}

func setupMoved(t *testing.T) *movedApp {
	t.Helper()
	a, dataDir := setup(t)
	archive, err := filepath.EvalSymlinks(t.TempDir())
	if err := errors.Join(err, os.WriteFile(dataDir+"/x", nil, 0o600)); err != nil { // an empty data_dir could be a missing drive
		t.Fatal(err)
	}
	a.volume = func(string) (mount.Volume, error) {
		return mount.Volume{Mounted: true, Local: true, UUID: "U-1", MountPoint: "/", Free: 5 << 30}, nil
	}
	return &movedApp{a, os.Getenv("HOME"), dataDir, archive}
}

func (a *movedApp) must(errs ...error) {
	a.t.Helper()
	if err := errors.Join(errs...); err != nil {
		a.t.Fatal(err)
	}
}

func (a *movedApp) change(do func(r *record.Record) error) {
	a.t.Helper()
	r, err := record.Open(a.data, os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	a.must(do(r), r.Close())
}

func (a *movedApp) recorded() []record.Move {
	a.t.Helper()
	list, err := record.Read(a.data, os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	return list.Moves
}

func (a *movedApp) entry(name string) record.Move {
	return record.Move{Plan: "p", Entry: name, Source: a.home + "/" + name, DestinationName: "nas", Root: a.archive, Destination: a.archive + "/" + name,
		VolumeUUID: "U-1", Kind: moves.Folder, Files: 2, Bytes: 3 << 10}
}

// job copies m to its destination.
func (a *movedApp) job(m record.Move) transfer.Job {
	a.t.Helper()
	var st unix.Stat_t
	a.must(unix.Lstat(m.Root, &st))
	return transfer.Job{ID: m.ID, Source: m.Source, Kind: m.Kind, Root: m.Root, Dev: uint64(st.Dev), Ino: st.Ino, Target: m.Destination}
}

// moveAway moves a folder with two files to the archive, and returns the move.
func (a *movedApp) moveAway(name string) record.Move {
	a.t.Helper()
	m := a.entry(name)
	for path, size := range map[string]int{"/a": 1 << 10, "/sub/b": 2 << 10} {
		a.must(os.MkdirAll(filepath.Dir(m.Source+path), 0o755), os.WriteFile(m.Source+path, bytes.Repeat([]byte(path[1:2]), size), 0o600))
	}
	a.change(func(r *record.Record) (err error) {
		m.ID, err = r.Begin(m)
		a.must(err)
		job := a.job(m)
		files, err := transfer.Copy(a.t.Context(), job)
		return errors.Join(err, r.Verify(m.ID, files), transfer.Publish(job), transfer.Discard(job), r.Change(m.ID, record.Removing), r.Change(m.ID, record.Done))
	})
	a.must(os.RemoveAll(m.Source))
	return m
}

// isBack expects the folder that moveAway made, and nothing left over.
func (a *movedApp) isBack(m record.Move) {
	a.t.Helper()
	for path, size := range map[string]int{"/a": 1 << 10, "/sub/b": 2 << 10} {
		if got, err := os.ReadFile(m.Source + path); err != nil || !bytes.Equal(got, bytes.Repeat([]byte(path[1:2]), size)) {
			a.t.Errorf("%s: %d bytes, %v", path, len(got), err)
		}
	}
	if state := a.stateOf(m); state != record.Returned {
		a.t.Errorf("state %v", state)
	}
	a.noStaging()
}

func (a *movedApp) stateOf(m record.Move) record.State {
	a.t.Helper()
	all := a.recorded()
	i := slices.IndexFunc(all, func(other record.Move) bool { return other.ID == m.ID })
	if i < 0 {
		a.t.Fatalf("no move %s", m.ID)
	}
	return all[i].State
}

// interrupt leaves a copy back of m that is in place, but not recorded as finished.
func (a *movedApp) interrupt(m record.Move) {
	a.t.Helper()
	back := m
	back.Source, back.Destination, back.Root = m.Destination, m.Source, a.home
	job := a.job(back)
	_, err := transfer.Copy(a.t.Context(), job)
	a.must(err, transfer.Publish(job))
	a.change(func(r *record.Record) error { return r.BeginReturn(m.ID) })
}

// printed returns what the terminal shows once the viewer has quit.
func (a *movedApp) printed() string {
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(a.t.Context())
	cancel()
	_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	return out.String()
}

func (a *movedApp) noStaging() {
	a.t.Helper()
	a.gone(a.home + "/.diskmap-staging")
}

func (a *movedApp) gone(path string) {
	a.t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		a.t.Errorf("%s: %v", path, err)
	}
}

// pauseBack lets a real copy back wait at its first report of a phase.
func (a *movedApp) pauseBack(phase apply.Phase) (running, resume chan struct{}) {
	running, resume = make(chan struct{}), make(chan struct{})
	a.returner = func(ctx context.Context, req apply.Request, id, code string) (apply.Back, error) {
		report, paused := req.Progress, false
		req.Progress = func(p apply.Progress) {
			report(p)
			if p.Phase == phase && !paused {
				paused = true
				close(running)
				<-resume
			}
		}
		return apply.CopyBack(ctx, req, id, code)
	}
	return running, resume
}

// pauseStart lets a real copy back wait before it does anything.
func (a *movedApp) pauseStart() (running, resume chan struct{}) {
	running, resume = make(chan struct{}), make(chan struct{})
	a.returner = func(ctx context.Context, req apply.Request, id, code string) (apply.Back, error) {
		close(running)
		<-resume
		return apply.CopyBack(ctx, req, id, code)
	}
	return running, resume
}

// neverRuns makes any copy back an error.
func (a *movedApp) neverRuns() {
	a.returner = func(context.Context, apply.Request, string, string) (apply.Back, error) {
		a.t.Error("ran a copy back")
		return apply.Back{}, nil
	}
}

func TestMoved_ListsTheNewestFirst(t *testing.T) {
	a := setupMoved(t)
	files := []record.File{{Path: "a", Kind: record.Regular, Size: 1 << 10, Ino: 1, Ctime: 1, SHA256: [32]byte{1}}, {Path: "b", Kind: record.Regular, Size: 2 << 10, Ino: 2, Ctime: 1, SHA256: [32]byte{1}}}
	for _, m := range []struct {
		name   string
		states []record.State
		back   bool
	}{
		{"copying", nil, false}, {"verified", []record.State{}, false}, {"failed", []record.State{record.Failed}, false}, {"removing", []record.State{record.Removing}, false},
		{"done", []record.State{record.Removing, record.Done}, false}, {"begun", []record.State{record.Removing, record.Done}, true}, {"returned", []record.State{record.Returned}, false},
	} {
		a.change(func(r *record.Record) error {
			id, err := r.Begin(a.entry(m.name))
			if m.states != nil {
				err = errors.Join(err, r.Verify(id, files))
			}
			for _, state := range m.states {
				if state == record.Returned {
					err = errors.Join(err, r.BeginReturn(id))
				}
				err = errors.Join(err, r.Change(id, state))
			}
			if m.back {
				err = errors.Join(err, r.BeginReturn(id))
			}
			return err
		})
	}
	a.press("3")
	a.shows("m moved folders")
	a.press("m")
	var rows []string
	for line := range strings.Lines(a.text()) {
		if strings.Contains(line, "~/") {
			fields := strings.Fields(strings.TrimPrefix(line, ">"))
			rows = append(rows, strings.Join(fields[2:], " ")) // without the date and time
		}
	}
	want := []string{"returned 3.0 KiB ~/returned", "done 3.0 KiB copy back not finished ~/begun", "done 3.0 KiB ~/done", "removing 3.0 KiB ~/removing",
		"failed 3.0 KiB ~/failed", "verified 3.0 KiB ~/verified", "copying 3.0 KiB ~/copying"}
	if !slices.Equal(rows, want) {
		t.Errorf("rows %q, want %q", rows, want)
	}
	a.shows("to " + a.archive + "/returned")
	a.press("end")
	a.shows("to " + a.archive + "/copying")

	a.neverRuns()
	a.press("enter")
	a.shows("The archive has no finished copy of this move, because its state is \"copying\".")
	a.press("y", "esc")
	if !strings.HasSuffix(a.selectedRow(), "~/copying") {
		t.Errorf("back at %q", a.selectedRow())
	}
	a.press("r")
	if !strings.HasSuffix(a.selectedRow(), "~/copying") {
		t.Errorf("at %q after reading the list again", a.selectedRow())
	}
	a.press("esc")
	a.shows("No scan is open.")
}

func TestMoved_NoList(t *testing.T) {
	a := setupMoved(t)
	a.press("3", "m")
	a.shows("Nothing was moved yet.")
	a.press("enter", "y", "down")
	a.shows("Nothing was moved yet.")

	a.moveAway("old")
	inData, inConfig := a.data+"/moves.db", filepath.Dir(os.Getenv("DISKMAP_CONFIG"))+"/moves.db"
	a.must(os.WriteFile(inConfig, []byte("no database"), 0o600))
	a.press("r")
	a.shows("Warning: Only "+inData+" could be read: ", "~/old")
	a.press("enter")
	a.shows("This can't be copied back now:", "one of them can't be used, so nothing can be moved.")
	a.press("esc")

	a.must(os.WriteFile(inData, []byte("no database"), 0o600))
	a.press("r")
	a.shows("Problem: the record of moves can't be read: ", "Press r to try again")
	a.press("enter", "y")
	a.must(os.RemoveAll(a.data))
	a.press("r")
	a.shows("Problem: the record of moves can't be read: ", "drive not mounted?")
}

func TestMoved_Refused(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	a.neverRuns()
	a.press("3", "m")
	lookup := a.volume
	for _, tc := range []struct {
		name  string
		cause func()
		want  string
	}{
		{"drive away", func() {
			a.volume = func(root string) (mount.Volume, error) {
				if root == a.archive {
					return mount.Volume{}, fs.ErrNotExist
				}
				return lookup(root)
			}
		}, "The archived copy can't be checked, because its drive isn't there or isn't known to be the recorded one: file does not exist."},
		{"taken", func() { a.volume = lookup; a.must(os.Mkdir(m.Source, 0o755)) }, "is there already, and diskmap never merges folders or replaces anything."},
		{"no config", func() { t.Setenv("DISKMAP_CONFIG", a.home+"/none.toml") }, "Problem: load config "},
	} {
		tc.cause()
		before := snapshot(t, a.home)
		a.press("enter")
		a.shows(tc.want)
		a.hides("y copy back")
		a.hides("Press y")
		a.press("y")
		a.shows(tc.want)
		if after := snapshot(t, a.home); a.run != nil || !reflect.DeepEqual(before, after) {
			t.Errorf("%s: before %v\nafter  %v", tc.name, before, after)
		}
		a.press("esc")
	}
}

func TestMoved_CopiesBack(t *testing.T) {
	const name = "x\x1b[2J\u202e  y"
	const shown = `x\x1b[2J\u202e  y`
	a := setupMoved(t)
	m := a.moveAway(name)
	archive := snapshot(t, a.archive)
	a.press("3", "m")
	a.shows("~/" + shown)
	home := snapshot(t, a.home)
	a.press("enter")
	a.shows("Nothing is in the way of copying this back.", "To copy: 2 files with 3.0 KiB", "From: "+a.archive+"/"+shown, "To: "+a.home+"/"+shown,
		"Free there: 5.0 GiB, on the volume mounted at /", "This check changed nothing.\nPress y to copy this back. Esc goes back.", "y copy back  esc back")
	a.hides("pproval code")
	a.hides("diskmap back")
	for _, k := range everyKey() { // none of them may start it
		if s := k.String(); s == "enter" || s == "q" || s == "ctrl+c" || s == "?" || s == "esc" {
			continue
		}
		a.settle(a.send(k))
		if a.page != reportsPage {
			a.press("3")
		}
		if a.run != nil {
			t.Fatalf("%s started it", k)
		}
	}
	if after := snapshot(t, a.home); !reflect.DeepEqual(home, after) {
		t.Errorf("before %v\nafter  %v", home, after)
	}

	a.press("y")
	a.shows("Copied back 2 files with 3.0 KiB:", "To: "+a.home+"/"+shown, "The archived copy stays where it is.", "esc list")
	a.hides("Problem: ")
	a.isBack(m)
	if after := snapshot(t, a.archive); !reflect.DeepEqual(archive, after) {
		t.Errorf("archive before %v\nafter  %v", archive, after)
	}
	a.press("esc")
	if row := a.selectedRow(); !strings.Contains(row, "  returned  ") {
		t.Errorf("the list has %q", row)
	}
	a.press("enter")
	a.shows("This was already copied back to ")
	a.hides("Press y")
}

func TestMoved_TakenAfterTheCheck(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	a.press("3", "m", "enter")
	a.shows("Press y to copy this back.")
	a.must(os.Mkdir(m.Source, 0o755), os.WriteFile(m.Source+"/mine", []byte("mine"), 0o600))
	before, archive := snapshot(t, m.Source), snapshot(t, a.archive)
	a.press("y")
	a.shows("This can't be copied back now:", "is there already", "This run copied nothing back.", "Problem: this move can't be copied back now")
	if after := snapshot(t, m.Source); !reflect.DeepEqual(before, after) || !reflect.DeepEqual(archive, snapshot(t, a.archive)) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	a.noStaging()
	if m := a.recorded()[0]; m.State != record.Done || m.Returning() {
		t.Errorf("recorded %+v", m)
	}
	a.press("r")
	a.shows("This can't be copied back now:")
	a.hides("This run")

	// The viewer passes the code of the check on the screen, and doesn't make its own.
	a.must(os.RemoveAll(m.Source))
	a.press("r")
	a.moved.check.back.Code = "000000000000"
	a.press("y")
	a.shows("Problem: the code doesn't approve copying this back as it is now.")
	a.gone(m.Source)
}

func TestMoved_FinishesAndCleansUp(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	a.interrupt(m)
	a.press("3", "m")
	a.shows("copy back not finished  ~/old")
	a.press("enter")
	a.shows("An earlier copy back was interrupted, unless it is still running.", "Press y to finish it.", "y finish")
	a.press("y")
	a.shows("Finished the copy back that was interrupted:")
	a.isBack(m)

	a.must(os.MkdirAll(a.home+"/.diskmap-staging/"+m.ID, 0o700))
	a.press("r")
	a.shows("Only its staging folder is left, and a run removes that:", "Press y to remove that folder.", "y clean up")
	a.press("y")
	a.shows("Removed what was left of the staging folder.")
	a.isBack(m)
}

// Both are complete in spite of the stop, because everything was in place before.
func TestMoved_StopWhileFinishingOrCleaningUp(t *testing.T) {
	const stays = "What is at the original place already stays there."
	a := setupMoved(t)
	m := a.moveAway("old")
	a.interrupt(m)
	running, resume := a.pauseStart()
	a.press("3", "m", "enter")
	next := a.send(key("y"))
	receive(t, running)
	a.shows("Checking the original place and what is left in the staging folder…")
	a.press("esc")
	a.shows("Stopping safely… " + stays)
	close(resume)
	a.settle(next)
	a.shows("Finished the copy back that was interrupted:")
	a.isBack(m)

	a.must(os.MkdirAll(a.home+"/.diskmap-staging/"+m.ID, 0o700))
	a.press("r")
	a.shows("y clean up")
	running, resume = a.pauseStart()
	next = a.send(key("y"))
	receive(t, running)
	a.press("q")
	a.shows("After a stop: " + stays)
	a.press("x")
	a.shows("Stopping safely… " + stays)
	close(resume)
	a.settle(next)
	if out := a.printed(); !a.quit || out != "Removed what was left of the staging folder. The files were copied back before.\n" {
		t.Errorf("quit = %v, printed\n%s", a.quit, out)
	}
	a.isBack(m)

	b := madeUpBack(apply.RunFinish)
	if copies := (&applyRun{back: &b, progress: hostileProgress(apply.Copying)}).backStop(); !strings.HasPrefix(copies, "The unfinished copy is discarded") {
		t.Errorf("a run that copies after all says %q", copies)
	}
}

func TestMoved_OnlyTheCheckedFolder(t *testing.T) {
	a := setupMoved(t)
	second := a.moveAway("second")
	first := a.moveAway("first") // the newest is at the top
	a.neverRuns()
	nothing := func(what string) {
		t.Helper()
		if a.run != nil {
			t.Fatalf("%s: started a copy back", what)
		}
	}
	a.press("3", "m", "enter")
	a.shows("Press y to copy this back.", "~/first")
	a.press("esc", "y")
	nothing("after esc")
	a.press("enter", "esc", "down", "y")
	nothing("on another row")
	a.press("up", "enter", "?", "y", "?")
	nothing("below the help")
	a.shows("Press y to copy this back.")
	again := a.send(key("r"))
	a.press("y")
	nothing("while it is checked again")
	a.settle(again)
	a.shows("Press y to copy this back.")

	a.press("esc")
	late := a.send(key("enter"))()
	a.press("esc", "down")
	check := a.send(key("enter"))
	a.settle(a.send(late))
	a.shows("Copy back of ~/second", "Checking the archived copy")
	a.press("y")
	nothing("after a late reply")
	a.settle(check)
	a.shows("~/second", "Press y to copy this back.")
	a.hides("~/first")

	a.returner = apply.CopyBack
	a.press("y")
	a.shows("Copied back 2 files")
	a.isBack(second)
	a.gone(first.Source)
	if state := a.stateOf(first); state != record.Done {
		t.Errorf("the other one is %v", state)
	}
	a.press("esc")
	if !strings.HasSuffix(a.selectedRow(), "~/second") {
		t.Errorf("back at %q", a.selectedRow())
	}
}

func TestMoved_EscStops(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	archive := snapshot(t, a.archive)
	running, resume := a.pauseBack(apply.Copying)
	a.press("3", "m", "enter")
	next := a.send(key("y"))
	receive(t, running)
	next = a.send(next())
	a.shows("Copying "+a.archive+"/old, 3.0 KiB", "to "+a.home+"/old", " of 3.0 KiB copied", "esc stop safely")
	a.press("1")
	a.shows("Copy back: ", "3 shows details.")
	a.press("esc", "r", "3", "y", "r")
	if a.run.stopping {
		t.Error("stopped by a key on another page")
	}
	a.press("6")
	a.shows("A copy back is running. A scan or an import can start once it has ended.")
	a.press("3", "esc")
	a.shows("Stopping safely… The unfinished copy is discarded")
	close(resume)
	a.settle(next)
	a.shows("Problem: stopped: ", "context canceled", "To check this folder again and go on from there, press m on the report in the viewer, or run: diskmap back "+m.ID)
	a.gone(m.Source)
	a.noStaging()
	if after := snapshot(t, a.archive); !reflect.DeepEqual(archive, after) {
		t.Errorf("archive before %v\nafter  %v", archive, after)
	}

	a.returner = apply.CopyBack
	a.press("esc")
	a.shows("copy back not finished  ~/old")
	a.press("enter")
	a.shows("An earlier copy back was interrupted", "copies everything again.", "Press y to copy this back.")
	a.press("y")
	a.shows("Copied back 2 files")
	a.isBack(m)
}

// This phase comes once the files are in place.
func TestMoved_EscTooLate(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	running, resume := a.pauseBack(apply.Copied)
	a.press("3", "m", "enter")
	next := a.send(key("y"))
	receive(t, running)
	a.press("esc")
	close(resume)
	a.settle(next)
	a.shows("Copied back 2 files")
	a.hides("Problem: ")
	a.isBack(m)
}

func TestMoved_QuitAsksStopsAndWaits(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	running, resume := a.pauseBack(apply.Copying)
	a.press("3", "m", "enter")
	next := a.send(key("y"))
	receive(t, running)
	a.press("q")
	a.shows("The copy back is still running.", "x stop and quit  esc stay")
	a.press("esc", "ctrl+c", "y", "enter")
	if a.quit || a.run.stopping {
		t.Fatal("stopped without a choice")
	}
	a.press("x")
	a.shows("Stopping safely", "diskmap quits as soon as the copy back has ended.")
	close(resume)
	a.settle(next)
	if !a.quit {
		t.Fatal("did not quit after the copy back")
	}
	a.gone(m.Source)
	a.noStaging()
	if out := a.printed(); !strings.HasPrefix(out, "Problem: stopped: ") ||
		!strings.HasSuffix(out, "\nTo check this folder again and go on from there, press m on the report in the viewer, or run: diskmap back "+m.ID+"\n") {
		t.Errorf("printed\n%s", out)
	}
}

// The files are in place by then, so the stop comes too late, but the viewer still has to wait for the end.
func TestMoved_QuitTooLate(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	running, resume := a.pauseBack(apply.Copied)
	a.press("3", "m", "enter")
	next := a.send(key("y"))
	receive(t, running)
	a.press("q", "x")
	a.shows("diskmap quits as soon as the copy back has ended.")
	if a.quit || !a.runs() {
		t.Fatal("did not wait for the copy back")
	}
	close(resume)
	a.settle(next)
	if out := a.printed(); !a.quit || !strings.HasPrefix(out, "Copied back 2 files with 3.0 KiB:\n") || strings.Contains(out, "To check this folder again") {
		t.Errorf("quit = %v, printed\n%s", a.quit, out)
	}
	a.isBack(m)
}

func TestMoved_SignalWaits(t *testing.T) {
	a := setupMoved(t)
	m := a.moveAway("old")
	running, resume := a.pauseBack(apply.Copying)
	a.press("3", "m", "enter")
	a.send(key("y"))
	receive(t, running)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	ended := make(chan error, 1)
	stop := a.run.cancel
	stopped := make(chan struct{})
	a.run.cancel = func() { stop(); close(stopped) }
	go func() {
		ended <- run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	receive(t, stopped)
	if len(ended) != 0 {
		t.Error("did not wait for the copy back")
	}
	close(resume)
	if err := receive(t, ended); err == nil || !strings.HasPrefix(out.String(), "Waiting for the copy back to end safely.\nProblem: stopped: ") {
		t.Errorf("%v, printed\n%s", err, out.String())
	}
	a.gone(m.Source)
}

func TestMoved_NotDuringAScan(t *testing.T) {
	a := setupMoved(t)
	a.moveAway("old")
	a.neverRuns()
	a.press("3", "m", "enter")
	a.app.job = &job{}
	a.press("y")
	a.shows("The import is still running. A copy back can start once it has ended.")
}

func TestMoved_CrashIsAnError(t *testing.T) {
	a := setupMoved(t)
	a.moveAway("old")
	a.returner = func(context.Context, apply.Request, string, string) (apply.Back, error) { panic("boom") }
	a.press("3", "m", "enter", "y")
	a.shows("Problem: the copy back crashed: boom. Check the folder again to see how far it got")
}

// A lookup of a drive that was lost may never return, and nothing may wait for it.
func TestMoved_LostDriveHoldsNothingUp(t *testing.T) {
	for _, leave := range []string{"esc", "1", "r"} {
		a := setupMoved(t)
		a.moveAway("old")
		a.neverRuns()
		a.press("3", "m")
		started, release := make(chan struct{}, 9), make(chan struct{})
		a.volume = func(string) (mount.Volume, error) {
			started <- struct{}{}
			<-release
			return mount.Volume{}, nil
		}
		reply := inBackground(a.send(key("enter")))
		receive(t, started)
		a.shows("Checking the archived copy", "esc stop")
		a.press("y")
		a.send(key(leave))
		before := a.text()
		close(release)
		a.settle(a.send(receive(t, reply)))
		if a.text() != before {
			t.Errorf("%s: a late reply changed the screen:\n%s", leave, a.text())
		}
	}
}

func madeUpBack(next string) apply.Back {
	m := record.Move{ID: "ABCDEFGHIJKLMNOPQRSTUVWXYZ", Source: "/home/me/Documents/tapes", Root: "/mnt/archive", Destination: "/mnt/archive/tapes", Kind: moves.Folder,
		Files: 12, Bytes: 4 << 20, State: record.Done, At: [record.Returned + 1]int64{clock.UnixNano()}}
	if next != apply.RunCopy {
		m.ReturningAt = 1
	}
	b := apply.Back{Move: m, To: &mount.Volume{MountPoint: "/home", Free: 50 << 30}, Next: next, Code: "0123456789ab"}
	if next == "" {
		b.Move.ReturningAt, b.Code = 0, ""
		b.Obstacles = []apply.Obstacle{{Code: apply.BackDrive, Reason: "The archived copy can't be checked, because its drive isn't there.", Advice: "Connect the recorded drive and check again."}}
	}
	return b
}

// showBack shows a list with this move and its check.
func (a *app) showBack(b apply.Back) {
	a.page, a.run = reportsPage, nil
	a.moved = &moved{home: "/home/me", listed: true, list: record.List{Moves: []record.Move{b.Move}}}
	a.moved.check = &backCheck{cancel: func() {}, move: b.Move, back: b, lines: backPage(b, "/home/me")}
}

func TestMoved_At80Columns(t *testing.T) {
	a, _ := setup(t)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 34})
	page := func(want string) {
		t.Helper()
		a.showsPage(want)
	}
	b := madeUpBack(apply.RunCopy)
	a.showBack(b)
	page(`     4.0 MiB  ~/Documents/tapes
              to /mnt/archive/tapes
              move ABCDEFGHIJKLMNOPQRSTUVWXYZ, done

Nothing is in the way of copying this back. The archived copy has the recorded
names, kinds, sizes and times. Contents were not read.
  To copy: 12 files with 4.0 MiB
  From: /mnt/archive/tapes
  To: /home/me/Documents/tapes
  Free there: 50 GiB, on the volume mounted at /home

A run compares the contents with the record before it puts anything in place.
The archived copy stays where it is.
The record has no extended attributes, which include resource forks on macOS.
They come from the archived copy, and nothing can show whether they are still
complete. Access control lists and file flags don't come back.

This check changed nothing.
Press y to copy this back. Esc goes back.
y copy back  esc back  ↑↓ scroll  r check again  ? help  q quit`)

	a.run = &applyRun{back: &b, cancel: func() {}, progress: runProgress{home: "/home/me", Progress: apply.Progress{Phase: apply.Copying, Bytes: 1 << 20,
		Entry: moves.Entry{Source: b.Move.Destination, Destination: b.Move.Source, Kind: moves.Folder, Logical: 4 << 20}}}}
	page(`Copy back of ~/Documents/tapes

Copying /mnt/archive/tapes, 4.0 MiB
  to /home/me/Documents/tapes
  1.0 MiB of 4.0 MiB copied

The archived copy stays. Leaving this page doesn't stop the copy back.
esc stop safely  1-6 other pages  ? help  q quit`)
	a.press("q")
	page(`The copy back is still running.

x    stop it safely and quit
esc  stay and let it run

After a stop: The unfinished copy is discarded, unless its files are being put
in place already. Then the rest follows.
Copy back: 1.0 MiB of 4.0 MiB copied. 3 shows details.
x stop and quit  esc stay`)
	a.press("esc", "esc")
	a.shows("Stopping safely… The unfinished copy is discarded, unless its files are being")

	b.Move.State = record.Returned
	a.run.finished, a.run.lines = true, b.Outcome(nil)
	page(`Copy back of ~/Documents/tapes

Copied back 12 files with 4.0 MiB:
  From: /mnt/archive/tapes
  To: /home/me/Documents/tapes

The archived copy stays where it is. A new plan can offer this folder again.
To keep it here, add it to [protect] in the config.
esc list  ↑↓ scroll  r check again  ? help  q quit`)

	a.showBack(madeUpBack(""))
	page(`     4.0 MiB  ~/Documents/tapes
              to /mnt/archive/tapes
              move ABCDEFGHIJKLMNOPQRSTUVWXYZ, done

This can't be copied back now:
  The archived copy can't be checked, because its drive isn't there.
    Connect the recorded drive and check again.

This check changed nothing.
esc back  ↑↓ scroll  r check again  ? help  q quit`)

	a.showBack(madeUpBack(apply.RunFinish))
	page(`     4.0 MiB  ~/Documents/tapes
              to /mnt/archive/tapes
              move ABCDEFGHIJKLMNOPQRSTUVWXYZ, done

An earlier copy back was interrupted, unless it is still running. Files of it
are at the original place already. A run puts the rest there, if any is left
in its staging folder, and records that it is finished.
  From: /mnt/archive/tapes
  To: /home/me/Documents/tapes

This check changed nothing.
Press y to finish it. Esc goes back.
y finish  esc back  ↑↓ scroll  r check again  ? help  q quit`)
	a.press("esc")
	page("> " + clock.Format("2006-01-02 15:04") + `  done       4.0 MiB  copy back not finished  ~/Documents/tap…
                ~/Documents/tapes
                The copy back isn't finished.
                to /mnt/archive/tapes
esc back  ↑↓ move  enter check  r read again  ? help  q quit`)
	a.send(tea.WindowSizeMsg{Width: 40, Height: 10})
	a.shows("4.0 MiB")
	b = madeUpBack(apply.RunCopy)
	b.Warnings = []apply.Obstacle{{Code: apply.BackVolume, Reason: "It isn't on the same volume."}}
	a.showBack(b)
	a.shows("y copy back despite warning  ")
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.shows("y copy back despite warning  esc back  ↑↓ scroll  r check again  ? help  q quit")
}

func TestMoved_FitsAndIsSafe(t *testing.T) {
	a, _ := setup(t)
	unsafe := func(next string) apply.Back {
		b := madeUpBack(next)
		b.Move.Source, b.Move.Destination = "/home/me/"+hostile, "/"+strings.Repeat("long", 60)+hostile
		b.Notes, b.NotKept, b.To.MountPoint = []string{hostile}, []string{hostile}, hostile
		b.Warnings = []apply.Obstacle{{Reason: hostile, Advice: hostile}}
		if next == "" {
			b.Obstacles = b.Warnings
		}
		return b
	}
	running := func(p runProgress) {
		b := unsafe(apply.RunCopy)
		a.showBack(b)
		a.run = &applyRun{back: &b, cancel: func() {}, progress: p}
	}
	for state, enter := range map[string]func(){
		"list": func() {
			a.showBack(unsafe(apply.RunFinish))
			a.moved.check, a.moved.list.Notes = nil, []string{strings.Repeat(hostile, 9)}
		},
		"no list":   func() { a.showBack(unsafe("")); a.moved.check, a.moved.err = nil, errors.New(hostile) },
		"checking":  func() { a.showBack(unsafe("")); a.moved.check.lines = nil },
		"check":     func() { a.showBack(unsafe(apply.RunCopy)) },
		"finish":    func() { a.showBack(unsafe(apply.RunFinish)) },
		"clean up":  func() { a.showBack(unsafe(apply.RunCleanUp)) },
		"refused":   func() { a.showBack(unsafe("")) },
		"starts":    func() { running(runProgress{}) },
		"copying":   func() { running(hostileProgress(apply.Copying)) },
		"elsewhere": func() { running(hostileProgress(apply.Reading)); a.press("1") },
		"stopping":  func() { running(hostileProgress(apply.Reading)); a.run.stopping = true },
		"asking":    func() { running(hostileProgress(apply.Copying)); a.asking = true },
		"leaving":   func() { running(hostileProgress(apply.Copying)); a.leaving = true },
		"ended": func() {
			running(runProgress{})
			b := *a.run.back
			b.Move.State, b.Lost = record.Returned, []string{hostile}
			a.run.finished, a.run.lines = true, append(b.Outcome(nil), problem(apply.Explain(t.Context(), "", errors.New(hostile)))...)
		},
	} {
		t.Run(state, func(t *testing.T) {
			a.asking, a.leaving = false, false
			enter()
			for _, size := range [][2]int{{200, 60}, {80, 24}, {40, 10}, {20, 5}, {1, 1}} {
				a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				lines := strings.Split(a.text(), "\n")
				if len(lines) > size[1] {
					t.Errorf("%v: %d lines", size, len(lines))
				}
				for _, line := range lines {
					if ansi.StringWidth(line) > size[0] {
						t.Errorf("%v: too wide: %q", size, line)
					}
					if strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) || r == '\ufffd' }) {
						t.Errorf("%v: unsafe line %q", size, line)
					}
				}
			}
			// Only the lines of the list may be cut off, and the row that is selected has its place in full below.
			a.send(tea.WindowSizeMsg{Width: 40, Height: 10})
			if l := a.layout(); state != "list" && state != "elsewhere" {
				for _, line := range l.body {
					if ansi.StringWidth(line) > 40 {
						t.Errorf("cut off: %q", line)
					}
				}
			} else if state == "list" && !strings.Contains(strings.Join(l.body, "\n"), `~/bad\x1b[2J`) {
				t.Errorf("no place in\n%s", strings.Join(l.body, "\n"))
			}
		})
	}
}

func TestMoved_HelpNamesTheKeys(t *testing.T) {
	_, section, _ := strings.Cut(helpText, "\nMoved folders\n")
	section, _, _ = strings.Cut(section, "\nHistory\n")
	for _, key := range []string{"↑ ↓ j k", "enter", "y", "r", "esc"} {
		if !strings.Contains("\n"+section, fmt.Sprintf("\n  %s ", key)) {
			t.Errorf("no %q in\n%s", key, section)
		}
	}
	if !strings.Contains(helpText, "\n  m                    list the moved folders") {
		t.Error("the help doesn't say how to get to the list")
	}
}
