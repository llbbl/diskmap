package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/apply"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

const (
	removalCode = "0123456789ab" // of everything
	toRemove    = "Press D to delete the originals"
	goOn        = "To go on with what is left, press D on the check of this plan in the viewer, or run: diskmap apply <plan> --remove <code>\n"
)

type pausedRemoval = pausedRun[apply.Removal]

// setupRemoval shows a check with both codes. A copy counts as an error.
func setupRemoval(t *testing.T) (a *app, p *pausedRemoval, path string) {
	t.Helper()
	a, _, path = setupCopy(t)
	a.copier = func(context.Context, apply.Request, string) (apply.Result, error) {
		t.Error("ran a copy")
		return apply.Result{}, nil
	}
	p = newPausedRun[apply.Removal]()
	a.remover = p.run
	return a, p, path
}

// startRemoving confirms the removal and returns the command that waits for the next event.
func (a *app) startRemoving(p *pausedRemoval) tea.Cmd {
	a.t.Helper()
	a.press("D")
	next := a.send(key("y"))
	receive(a.t, p.running)
	return next
}

// partlyRemoved is a run that finished one entry and failed within the next one.
func partlyRemoved() (apply.Removal, error) {
	move := func(name string) record.Move {
		return record.Move{Source: os.Getenv("HOME") + "/Documents/" + name, Destination: "/mnt/archive/" + name, Kind: moves.Folder, Bytes: 4 << 20, State: record.Verified}
	}
	why := errors.New("the original changed")
	return apply.Removal{Before: []record.Move{move("old")},
		Gone: []apply.Originals{{Move: move("tapes"), Removed: transfer.Removed{Files: 3, Bytes: 4 << 20}, Begun: true}},
		Left: []apply.Originals{{Move: move("photos"), Removed: transfer.Removed{Files: 1, Bytes: 1 << 20, Missing: 2, Stayed: []string{"sub"}}, Begun: true, Err: why},
			{Move: move("films")}}}, why
}

func TestRemove_OnlyYStarts(t *testing.T) {
	a, p, _ := setupRemoval(t)
	close(p.resume) // a removal that shouldn't start ends at once
	copies := 0
	a.copier = func(context.Context, apply.Request, string) (apply.Result, error) {
		copies++
		return apply.Result{}, nil
	}
	a.onlyYStarts("D", &p.calls)
	if copies != 1 { // from c and then y
		t.Errorf("%d copies", copies)
	}
}

func TestRemove_PassesTheCodeOfTheCheckOnScreen(t *testing.T) {
	a, p, _ := setupRemoval(t)
	close(p.resume)
	res, _ := everything(os.Getenv("HOME"))
	res.RemovalCode = "ba9876543210"
	a.checker = fake(res, nil)
	a.press("D", "y")
	if p.code != removalCode {
		t.Errorf("code %q of a check that wasn't shown", p.code)
	}
	a.press("r")
	p.calls = 0
	a.press("D", "y")
	if p.code != res.RemovalCode {
		t.Errorf("code %q after a new check", p.code)
	}
}

func TestRemove_StartsOneRunLikeTheCommand(t *testing.T) {
	a, p, path := setupRemoval(t)
	next := a.startRemoving(p)
	for _, k := range []string{"enter", "D", "enter", "c", "y"} {
		if a.send(key(k)) != nil {
			t.Errorf("%q did something during the removal", k)
		}
	}
	a.wantsRequest(p.req, path)
	if p.code != removalCode {
		t.Errorf("code %q", p.code)
	}
	close(p.resume)
	a.settle(next)
	a.press("D")
	a.press("y") // the result has no question
	if p.calls != 1 {
		t.Errorf("%d removals", p.calls)
	}
}

// The checks before a removal belong to apply.Remove, so a file that changed after the one on the screen must reach it.
func TestRemove_PlanChangedAfterTheCheck(t *testing.T) {
	a, _, path := setupRemoval(t)
	a.remover = apply.Remove
	if err := os.WriteFile(path, []byte(`{"format": 2, "entries": [{"id": "3"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, os.Getenv("HOME"))
	a.press("D")
	a.press("y")
	a.shows("Problem: nothing was removed: nothing was copied with this file as it is now")
	if after := snapshot(t, os.Getenv("HOME")); !reflect.DeepEqual(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

// Another copy with the same plan gives the removal another code, so the one on the screen no longer approves anything.
func TestRemove_AnotherEntryCopiedAfterTheCheck(t *testing.T) {
	a, _, path := setupRemoval(t)
	a.checker, a.remover = apply.Check, apply.Remove
	file, err := moves.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	home := os.Getenv("HOME")
	copied := func(id string) {
		t.Helper()
		all, err := record.Open(home+"/data", os.Getenv("DISKMAP_CONFIG"))
		if err != nil {
			t.Fatal(err)
		}
		name, err := all.Begin(record.Move{Plan: file.Hash, Entry: id, Source: home + "/Documents/" + id, DestinationName: "nas", Root: "/mnt/archive",
			Destination: "/mnt/archive/" + id, VolumeUUID: "U-1", Kind: moves.Folder, Files: 1, Bytes: 1})
		if err == nil {
			err = all.Verify(name, []record.File{{Path: "x", Kind: record.Regular, Size: 1, Ino: 1, Ctime: 1, SHA256: [32]byte{1}}})
		}
		if err := errors.Join(err, all.Close()); err != nil {
			t.Fatal(err)
		}
	}
	copied("1")
	a.press("r", "D")
	a.shows("~/Documents/1")
	copied("2")
	a.press("y")
	a.shows("Problem: nothing was removed: the code doesn't approve removing the originals of what is copied now", "~/Documents/2")
}

func TestRemove_NeedsACode(t *testing.T) {
	a, _, _ := setupRemoval(t)
	res, _ := everything(os.Getenv("HOME"))
	a.checker = fake(res, errors.New("no")) // what was copied can still be removed
	a.press("r", "D")
	if !a.applying.check.asks {
		t.Error("no question for the originals of a refused plan")
	}
	res.Removable, res.RemovalCode = res.Removable[:1], ""
	a.checker = fake(res, nil)
	a.press("esc", "r", "D", "enter")
	a.shows("Originals removed before:")
	a.hides(toRemove)
	a.hides("D delete")
	if a.applying.check.asks {
		t.Error("asks without a code")
	}
}

func TestRemove_QuestionListsWhatTheCheckDoes(t *testing.T) {
	a, _, _ := setupRemoval(t)
	res, volume := everything(os.Getenv("HOME"))
	a.send(tea.WindowSizeMsg{Width: 600, Height: 100})
	all := strings.Join(plain(res.Removals(os.Getenv("HOME"), volume)), "\n")
	a.shows(all)
	want, _, _ := strings.Cut(all, "\n\nRemoval code: ")
	a.press("D")
	_, list, _ := strings.Cut(a.text(), "Esc goes back.\n\n")
	_, list, _ = strings.Cut(list, "\n\n") // the line with the plan's path
	list, hints, _ := strings.Cut(list, "\n\n\n")
	if list != want || strings.Contains(hints, "code") {
		t.Errorf("lists\n%s\nwant\n%s", list, want)
	}
	a.shows("reads all of the copy again first", "What doesn't match stays.", "After removal the archive has the only copy.")

	// A long list starts at its top, and can be read to its end.
	res.Removable = nil
	for i := range 40 {
		res.Removable = append(res.Removable, record.Move{Source: fmt.Sprintf("/home/me/n%d.", 39-i), Destination: "/mnt/archive/n", Kind: moves.Folder, State: record.Verified})
	}
	a.checker = fake(res, nil)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.press("esc", "r", "end", "D")
	a.shows("Press y to delete these originals.", "/home/me/n0.")
	seen := ""
	for range 200 {
		seen += a.text()
		a.press("down")
	}
	for i := range 40 {
		if !strings.Contains(seen, fmt.Sprintf("/home/me/n%d.", i)) {
			t.Errorf("folder %d never shows", i)
		}
	}
	a.shows("hold the space for about a day.", "y delete")
}

func TestRemove_Progress(t *testing.T) {
	a, p, _ := setupRemoval(t)
	next := a.startRemoving(p)
	a.shows("Checking the record of copies…", "esc stop safely")
	for _, phase := range []apply.Phase{apply.Started, apply.Reading, apply.Removing, apply.Removed} {
		p.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: phase}) // none may block, and all but one get lost
	}
	next = a.send(next())
	a.shows("  Removed\n", "Finished so far: the originals of 1 folder.")
	last := apply.Progress{Entry: entry("photos"), Phase: apply.Removing, Bytes: 1 << 20}
	p.req.Progress(last)
	next = a.send(next())
	a.showsLines(append(last.Comparing(os.Getenv("HOME")), apply.Line{Indent: 2, Text: last.Read()}))
	a.shows("Comparing the originals and the copy of ~/Documents/photos, 4.0 MiB", "1.0 MiB of 4.0 MiB read again while removing", "the originals of 1 folder.")
	a.press("1")
	a.shows("Removal: 1.0 MiB of 4.0 MiB read again while removing. 3 shows details.")
	if p.ctx.Err() != nil {
		t.Error("another page stopped the removal")
	}
	close(p.resume)
	a.settle(next)
	a.shows("Removal ended. 3 shows the result.")
	a.press("3")
	a.shows("This run removed no file.")
}

func TestRemove_EscStops(t *testing.T) {
	a, p, _ := setupRemoval(t)
	next := a.startRemoving(p)
	a.press("?", "esc", "1", "esc", "3")
	if p.ctx.Err() != nil {
		t.Error("stopped by esc on another page")
	}
	a.press("esc")
	a.shows("Stopping safely… What was removed stays removed. The other originals stay.")
	if p.ctx.Err() == nil || !a.runs() {
		t.Error("the stop did not reach the removal, or did not wait for it")
	}
	a.press("esc", "1")
	a.shows("Removal stopping. 3 shows details.")
	a.press("3")
	p.res, p.err = partlyRemoved()
	close(p.resume)
	a.settle(next)
	a.shows("Not finished:", "Reason: the run stopped before it.", "Problem: stopped before the removal was finished: context canceled")
	a.press("esc")
	a.shows(toRemove)
}

func TestRemove_QuitAsksStopsAndWaits(t *testing.T) {
	for i, quit := range []string{"q", "ctrl+c", "q"} {
		page := []string{"1", "3", "6"}[i]
		a, p, _ := setupRemoval(t)
		next := a.startRemoving(p)
		a.press(page, quit)
		a.shows("The removal of originals is still running.", "x stop and quit  esc stay")
		a.press("esc", quit, quit, "enter", "y")
		if a.quit || a.leaving || a.run.stopping || p.ctx.Err() != nil {
			t.Fatalf("page %s: stopped without a choice", page)
		}
		a.press("x")
		a.shows("What was removed stays removed.", "diskmap quits as soon as the removal has ended.", "Ctrl-C closes the viewer")
		if a.quit || p.ctx.Err() == nil {
			t.Fatalf("page %s: quit = %v, err = %v", page, a.quit, p.ctx.Err())
		}
		p.res, p.err = partlyRemoved()
		close(p.resume)
		a.settle(next)
		if !a.quit {
			t.Fatal("did not quit after the removal")
		}
		var out bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
		if !strings.HasPrefix(out.String(), "Originals removed before:\n") || strings.Count(out.String(), "Not finished:\n") != 1 || !strings.HasSuffix(out.String(), goOn) {
			t.Errorf("printed\n%s", out.String())
		}
	}

	a, p, _ := setupRemoval(t)
	next := a.startRemoving(p)
	a.press("q", "x", "esc")
	close(p.resume)
	a.settle(next)
	if a.quit {
		t.Error("quit after esc")
	}
}

func TestRemove_SecondCtrlCClosesTheViewer(t *testing.T) {
	a, p, _ := setupRemoval(t)
	a.startRemoving(p)
	p.res, p.err = partlyRemoved()
	a.press("ctrl+c", "x")
	var out, screen bytes.Buffer
	closed, ended := make(chan bool, 1), make(chan error, 1)
	go func() {
		ended <- run(t.Context(), func() { closed <- strings.Contains(screen.String(), "\x1b[?1049l") }, a.model, &out,
			tea.WithInput(strings.NewReader("\x03")), tea.WithOutput(&screen))
	}()
	if !receive(t, closed) {
		t.Error("the terminal wasn't given back")
	}
	if err := a.waitsFor(p, ended, &out); err != nil {
		t.Error(err)
	}
}

func TestRemove_SignalWaits(t *testing.T) {
	a, p, _ := setupRemoval(t)
	a.startRemoving(p)
	p.res, p.err = partlyRemoved()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	receive(t, p.ctx.Done())
	if err := a.waitsFor(p, ended, &out); err == nil {
		t.Error("no error after a signal")
	}
}

// waitsFor expects that the program ends only after the removal, and prints how that ended.
func (a *app) waitsFor(p *pausedRemoval, ended <-chan error, out *bytes.Buffer) error {
	a.t.Helper()
	select {
	case <-ended:
		a.t.Fatal("did not wait for the removal")
	case <-time.After(50 * time.Millisecond):
	}
	close(p.resume)
	err := receive(a.t, ended)
	if !strings.HasPrefix(out.String(), "Waiting for the removal to end safely.\nOriginals removed before:\n") ||
		!strings.HasSuffix(out.String(), "\nProblem: stopped before the removal was finished: context canceled\n"+goOn) {
		a.t.Errorf("printed\n%s", out.String())
	}
	return err
}

func TestRemove_IsTheOnlyJob(t *testing.T) {
	a, p, path := setupRemoval(t)
	started := a.countJobs(path)
	next := a.startRemoving(p)
	a.tryJobs()
	a.shows("A removal is running. A scan or an import can start once it has ended.")
	if *started != 0 || p.calls != 1 {
		t.Errorf("%d other jobs, %d removals", *started, p.calls)
	}
	close(p.resume)
	a.settle(next)
	if *started != 1 {
		t.Errorf("%d checks after the removal", *started)
	}
}

func TestRemove_NotDuringAnotherJob(t *testing.T) {
	a, removal, _ := setupRemoval(t)
	a.job = &job{}
	a.press("D")
	a.shows("The import is still running. A removal can start once it has ended.")
	if a.applying.check.asks {
		t.Error("asks during an import")
	}

	a.job = nil
	p := newPausedRun[apply.Result]()
	a.copier = p.run
	next := a.startCopying(p)
	a.press("D")
	a.press("y")
	close(p.resume)
	a.settle(next)
	if removal.calls != 0 {
		t.Error("a removal ran during the copy")
	}
}

func TestRemove_ResultSaysTheSameAsTheCommand(t *testing.T) {
	a, p, _ := setupRemoval(t)
	home := os.Getenv("HOME")
	next := a.startRemoving(p)
	p.res, p.err = partlyRemoved()
	close(p.resume)
	check := a.send(next())
	a.shows("Checking what a removal of originals covers…")
	a.settle(check)
	a.send(tea.WindowSizeMsg{Width: 600, Height: 100})
	lines, err := p.res.Lines(t.Context(), home, p.err)
	a.shows(strings.Join(plain(lines), "\n") + "\nProblem: " + err.Error() + "\n")
	checked, volume := everything(home)
	a.showsLines(checked.Removals(home, volume))
	a.shows("Removed 1 file with 1.0 MiB. Already gone before: 2 files.", "Stays, because it isn't empty: ~/Documents/photos/sub", "Reason: the original changed",
		"This run removed 4 files with 5.0 MiB.", "Problem: the removal isn't finished for 2 folders", "press esc for the new check of the plan, and D there.")

	a.press("1")
	a.shows("Removal ended with a problem. 3 shows the result.")
	a.press("3", "r")
	a.shows(toRemove)
	a.hides("Not finished:")
}

func TestRemove_AllFinished(t *testing.T) {
	a, p, _ := setupRemoval(t)
	next := a.startRemoving(p)
	p.res, _ = partlyRemoved()
	p.res.Before, p.res.Left = nil, nil
	res, _ := everything(os.Getenv("HOME"))
	a.checker = fake(apply.Checked{Before: make([]record.Move, 2), Removable: res.Removable[:1]}, nil)
	close(p.resume)
	a.settle(next)
	a.shows("This run removed 3 files with 4.0 MiB.", "The plan was checked again after that:\n\nOriginals removed before:")
	for _, unwanted := range []string{"Problem: ", "To delete the originals", apply.Untouched} {
		a.hides(unwanted)
	}
	if last := a.run.outcome(); last[len(last)-1] != "This run removed 3 files with 4.0 MiB." {
		t.Errorf("prints %q", last)
	}
	a.press("D", "y", "esc")
	a.shows("Everything in this plan was copied before.", "Originals removed before:")
	a.hides(apply.Untouched) // not true in this session
	a.hides(toRemove)
	a.press("D")
	if a.applying.check.asks {
		t.Error("asks to delete what is gone")
	}
	a.press("y", "esc")
	if a.applying.check != nil || p.calls != 1 {
		t.Errorf("%d removals, check %v", p.calls, a.applying.check)
	}
}

func TestRemove_ResultWithoutACheck(t *testing.T) {
	a, p, path := setupRemoval(t)
	next := a.startRemoving(p)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	p.res, p.err = partlyRemoved()
	close(p.resume)
	a.settle(next)
	a.shows("Originals removed:", "Not finished:", "No removal code to show. Press esc for the new check of the plan.")
	a.press("esc")
	a.shows("Problem: ")
	a.hides("Not finished:")
	a.hides(toRemove)
}

func TestRemove_LateRepliesAreIgnored(t *testing.T) {
	a, p, _ := setupRemoval(t)
	a.startRemoving(p)
	old := a.run
	close(p.resume)
	receive(t, old.done)
	a.settle(a.send(runEndedMsg{old}))
	for _, left := range []bool{false, true} {
		if left {
			a.press("esc")
		}
		before := a.text()
		for _, late := range []tea.Msg{runEndedMsg{old}, runProgressMsg{old, hostileProgress(apply.Removing)}} {
			if a.send(late) != nil || a.text() != before {
				t.Errorf("left the result: %v, a late reply did something:\n%s", left, a.text())
			}
		}
	}
	p.calls, p.resume = 0, make(chan struct{})
	next := a.startRemoving(p)
	if a.send(runEndedMsg{old}) != nil || !a.runs() {
		t.Error("an old removal ended the new one")
	}
	close(p.resume)
	a.settle(next)
}

func TestRemove_CrashIsAnError(t *testing.T) {
	a, _, _ := setupRemoval(t)
	a.remover = func(context.Context, apply.Request, string) (apply.Removal, error) { panic("boom") }
	a.press("D")
	a.press("y")
	a.shows("Problem: the removal crashed: boom. Check the plan again to see how far it got")
}

// removeHostile shows a removal with unsafe names in every place.
func (a *app) removeHostile(p runProgress) {
	a.copyHostile(p)
	a.run.removing = true
}

func TestRemove_At80Columns(t *testing.T) {
	a, p, path := setupRemoval(t)
	res, volume := everything(os.Getenv("HOME"))
	res.Interrupted, res.Removable, res.Notes = nil, res.Removable[3:], nil
	a.checker, a.volume = fake(res, nil), volume
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.press("r", "D")
	a.applying.check.path = "/data/plans/a.json"
	a.showsPage(`Press y to delete these originals. This can't be undone. Esc goes back.

Saved plan /data/plans/a.json

Recorded as copied. A removal deletes the originals that still match their
copy:
     5.0 MiB  ~/Documents/there
              to /mnt/archive/there

For each entry, a removal reads all of the copy again first, and each original
right before it deletes it. That takes about as long as the copy did. What
doesn't match stays.
After removal the archive has the only copy. Local Time Machine snapshots can
hold the space for about a day.
y delete  esc back  ↑↓ scroll  ? help  q quit`)
	a.press("esc")
	a.applying.check.path = path
	next := a.startRemoving(p)
	a.run.path = "/data/plans/a.json"
	p.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: apply.Removed})
	p.req.Progress(apply.Progress{Entry: entry("photos"), Phase: apply.Removing, Bytes: 1 << 20})
	next = a.send(next())
	a.showsPage(`Saved plan /data/plans/a.json

Comparing the originals and the copy of ~/Documents/photos, 4.0 MiB
  copied to /mnt/archive/photos
  1.0 MiB of 4.0 MiB read again while removing

Finished so far: the originals of 1 folder.
A stop takes effect before the next original goes, also within a folder. What
was removed stays removed. Leaving this page doesn't stop the removal.
esc stop safely  1-6 other pages  ? help  q quit`)
	a.press("q")
	a.showsPage(`The removal of originals is still running.

x    stop it safely and quit. What was removed stays removed
     The other originals stay, and another removal goes on with them
esc  stay and let it run
Removal: 1.0 MiB of 4.0 MiB read again while removing. 3 shows details.
x stop and quit  esc stay`)
	a.press("esc")
	a.leaving, a.run.stopping = true, true
	a.showsPage(`Stopping safely… What was removed stays removed. The other originals stay.

diskmap quits as soon as the removal has ended.
Ctrl-C closes the viewer and waits without it. Another Ctrl-C then ends diskmap
at once, which can leave something unfinished behind.
Removal stopping. 3 shows details.
esc stay in diskmap  ctrl+c close the viewer now`)
	a.leaving, a.run.stopping = false, false
	p.res, p.err = partlyRemoved()
	p.res.Before, p.res.Left = nil, p.res.Left[:1]
	a.run.path = path
	close(p.resume)
	a.settle(next)
	a.run.path = "/data/plans/a.json"
	a.showsPage(`Saved plan /data/plans/a.json

Originals removed:
     4.0 MiB  ~/Documents/tapes
              to /mnt/archive/tapes
              Removed 3 files with 4.0 MiB.

Not finished:
     4.0 MiB  ~/Documents/photos
              to /mnt/archive/photos
              Removed 1 file with 1.0 MiB. Already gone before: 2 files.
              Stays, because it isn't empty: ~/Documents/photos/sub
              Reason: the original changed
              The removal of this entry has begun. Once the reason is dealt
              with, run the same command again. It goes on with what is left,
              if anything.

This run removed 4 files with 5.0 MiB.
Problem: the removal isn't finished for 1 folder

The plan was checked again after that:
esc back  ↑↓ scroll  r check again  ? help  q quit`)
}

// With the real check, copy and removal. One original changed after the copy.
func TestRemove_Real(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs := os.Getenv("HOME") + "/Documents"
	a.press("a", "enter", "c", "y")
	a.shows("Copied and checked 2 folders", "Removal code: ")
	want := map[string][]byte{}
	for _, name := range []string{"/old/x", "/old/sub/y", "/tapes/x", "/tapes/sub/y"} {
		body, err := os.ReadFile(docs + name)
		if err != nil {
			t.Fatal(err)
		}
		want[name] = body
	}
	if err := os.WriteFile(docs+"/tapes/sub/y", []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, docs)

	a.press("esc", "D", "y")
	a.shows("Originals removed:\n", "Removed 2 files with 101 MiB.", "Not finished:\n",
		"/Documents/tapes/sub/y\": it has another size than when it was copied", "This run removed 2 files with 101 MiB.",
		"Problem: the removal isn't finished for 1 folder", "Originals removed before:\n", "Recorded as copied.")

	after := snapshot(t, docs)
	for path := range before {
		if path == docs || strings.HasPrefix(path, docs+"/old") { // the time of the first one changed
			delete(before, path)
		}
	}
	delete(after, docs)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	for name, body := range want {
		if got, err := os.ReadFile(target + "/diskmap-test" + name); err != nil || !bytes.Equal(got, body) {
			t.Errorf("%s: the copy has %d bytes, %v", name, len(got), err)
		}
	}
	if _, err := os.Lstat(docs + "/old"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the original: %v", err)
	}
	list, err := record.Read(dataDir, os.Getenv("DISKMAP_CONFIG"))
	states := map[string]record.State{}
	for _, m := range list.Moves {
		states[strings.TrimPrefix(m.Source, docs+"/")] = m.State
	}
	if want := map[string]record.State{"old": record.Done, "tapes": record.Verified}; err != nil || !reflect.DeepEqual(states, want) {
		t.Errorf("recorded %v, %v", states, err)
	}
}
