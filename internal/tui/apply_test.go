package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

// setupApply shows the list of these saved plans, the newest first. They only have the form of a plan, so no test needs a
// scan, but only a fake check accepts them.
func setupApply(t *testing.T, names ...string) (a *app, dir string) {
	t.Helper()
	a, dataDir := setup(t)
	a.lastUsed = longAgo
	a.checker = func(context.Context, apply.Request) (apply.Checked, error) {
		t.Error("ran a check")
		return apply.Checked{}, nil
	}
	a.copier = func(context.Context, apply.Request, string) (apply.Result, error) {
		t.Error("ran a copy")
		return apply.Result{}, nil
	}
	a.remover = func(context.Context, apply.Request, string) (apply.Removal, error) {
		t.Error("ran a removal")
		return apply.Removal{}, nil
	}
	dir = dataDir + "/plans"
	for i, name := range names {
		savePlan(t, dir+"/"+name, i)
	}
	a.press("3", "a")
	return a, dir
}

func savePlan(t *testing.T, path string, daysAgo int) {
	t.Helper()
	at := clock.AddDate(0, 0, -daysAgo)
	body := `{"format": 2, "entries": [{"id": "1", "logical_bytes": 1048576}, {"id": "2", "allocated_bytes": 2097152}]}`
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600), os.Chtimes(path, at, at)); err != nil {
		t.Fatal(err)
	}
}

// everything has something in each part of a check: warnings, moves in each state and both codes.
func everything(home string) (apply.Checked, func(string) (mount.Volume, error)) {
	move := func(name, root string, state record.State) record.Move {
		return record.Move{Source: home + "/Documents/" + name, Root: root, Destination: root + "/" + name, VolumeUUID: "U-1", Kind: moves.Folder, Bytes: 5 << 20, State: state}
	}
	made := &moves.Plan{Index: "/data/index.db", About: "Ages are counted from the scan.",
		Destinations: []*moves.Destination{{Name: "nas", Root: "/mnt/archive", Free: 9 << 30, Need: 3 << 20}},
		Entries: []moves.Entry{{ID: "1", Source: home + "/Documents/tapes", DestinationName: "nas", Destination: "/mnt/archive/tapes", Kind: moves.Folder,
			Files: 3, Logical: 3 << 20, Allocated: 3 << 20, IdleDays: 800, Reason: "Last used long ago.", Warnings: []string{"some files are hard links to each other"}}}}
	res := apply.Checked{Plan: made, Notes: []string{"the record in /data is older"}, RemovalCode: "0123456789ab",
		Interrupted: []record.Move{move("half", "/mnt/archive", record.Copying)},
		Removable: []record.Move{move("gone", "/mnt/archive", record.Done), move("begun", "/mnt/archive", record.Removing),
			move("away", "/mnt/shelf", record.Verified), move("there", "/mnt/archive", record.Verified)}}
	return res, func(root string) (mount.Volume, error) {
		return mount.Volume{Mounted: root == "/mnt/archive", UUID: "U-1"}, nil
	}
}

func fake(res apply.Checked, err error) func(context.Context, apply.Request) (apply.Checked, error) {
	return func(context.Context, apply.Request) (apply.Checked, error) { return res, err }
}

// showsLines expects each line as a whole line of the screen, in this order.
func (a *app) showsLines(lines []apply.Line) {
	a.t.Helper()
	screen := strings.Split(a.text(), "\n")
	for _, l := range lines {
		want := strings.Repeat(" ", l.Indent) + l.Text
		at := slices.IndexFunc(screen, func(line string) bool { return strings.TrimRight(line, " ") == want })
		if at < 0 {
			a.t.Errorf("%q is missing or in the wrong place:\n%s", want, a.text())
			continue
		}
		screen = screen[at+1:]
	}
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err == nil {
			found[path] = fmt.Sprint(st.Mode(), st.Size(), st.ModTime())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func TestApply_List(t *testing.T) {
	a, dir := setupApply(t, "b.json", "c.json", "a.json")
	if err := os.WriteFile(dir+"/c.json", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := clock.AddDate(0, 0, -1)
	if err := os.Chtimes(dir+"/c.json", at, at); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	var rows []string
	for line := range strings.Lines(a.text()) {
		if strings.Contains(line, ".json") && !strings.Contains(line, dir) {
			rows = append(rows, strings.Join(strings.Fields(strings.TrimPrefix(line, ">")), " "))
		}
	}
	day := func(ago int) string { return clock.AddDate(0, 0, -ago).Format("2006-01-02 15:04") }
	if want := []string{day(0) + " 3.0 MiB 2 folders b.json", day(1) + " Can't be read c.json", day(2) + " 3.0 MiB 2 folders a.json"}; !slices.Equal(rows, want) {
		t.Errorf("rows %q, want %q", rows, want)
	}
	a.shows(dir + "/b.json")
	a.hides("Problem: ")
	a.press("down")
	a.shows(dir+"/c.json", "Problem: ")

	a.press("enter")
	a.shows("Saved plan "+dir+"/c.json", "Problem: "+dir+"/c.json can't be used as a plan")
	a.hides("pproval code")
	a.press("esc")
	if !strings.HasSuffix(a.selectedRow(), "c.json") {
		t.Errorf("back at %q", a.selectedRow())
	}
	savePlan(t, dir+"/new.json", -1)
	a.press("r")
	a.shows("new.json")
	if !strings.HasSuffix(a.selectedRow(), "c.json") {
		t.Errorf("at %q after reading the list again", a.selectedRow())
	}
	a.press("esc")
	a.shows("No scan is open.", "a saved plans")
}

func TestApply_NoList(t *testing.T) {
	a, dir := setupApply(t)
	a.shows("No saved plans yet.")
	a.press("enter", "down")
	a.shows("No saved plans yet.")
	if err := os.Remove(filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.shows("Problem: data_dir ", "drive not mounted?")
	a.hides("No saved plans yet.")
}

func TestApply_SaysTheSameAsTheCommand(t *testing.T) {
	a, dir := setupApply(t, "a.json")
	home := os.Getenv("HOME")
	res, volume := everything(home)
	a.checker, a.volume = fake(res, nil), volume
	a.send(tea.WindowSizeMsg{Width: 600, Height: 100})
	a.press("enter")
	file, err := moves.Read(t.Context(), dir+"/a.json")
	if err != nil {
		t.Fatal(err)
	}
	approval, code := res.Approval(file)
	d, e := res.Plan.Destinations[0], res.Plan.Entries[0]
	want := slices.Concat(res.Earlier(home), []apply.Line{{Text: "Index " + res.Plan.Index}, {Text: res.Plan.About}, {Text: res.Plan.Title(d)},
		{Indent: 2, Text: d.Status()}, {Indent: 2, Text: "Removing the originals later would free about 3.0 MiB on the source."}, {Indent: 2, Text: e.Line(home)}, {Indent: 14, Text: e.Target()}, {Indent: 14, Text: e.Evidence()[0]},
		{Indent: 14, Text: e.Evidence()[1]}, {Text: "Together: needs 3.0 MiB at the destinations, would free about 3.0 MiB on the source."},
		{Text: "Clones, snapshots and later changes can make that less."}, {Text: moves.Note}}, approval, res.Removals(home, volume))
	if code != file.Code {
		t.Errorf("code %q", code)
	}
	a.showsLines(want)
	a.shows("Approval code: "+file.Code, "Removal code: 0123456789ab", "The drive with this copy isn't", "Press D to delete the originals")
}

func TestApply_Refused(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	home := os.Getenv("HOME")
	res, volume := everything(home)
	res.Plan = nil
	refused := moves.Refused{"~/a: its files changed", "~/b: it is\n gone"}
	a.checker, a.volume = fake(res, refused), volume
	a.press("enter")
	a.showsLines(slices.Concat(res.Earlier(home),
		[]apply.Line{{Text: "Problem: the plan no longer holds:"}, {Indent: 2, Text: "~/a: its files changed"}, {Indent: 2, Text: `~/b: it is\n gone`}},
		res.Removals(home, volume))) // what was copied can still be removed
	a.hides("pproval code")

	a.checker = fake(apply.Checked{}, refused)
	a.press("r")
	a.shows("~/a: its files changed")
	a.hides("diskmap apply")
}

func TestApply_LateRepliesAreIgnored(t *testing.T) {
	for name, leave := range map[string]func(a *app){
		"esc":          func(a *app) { a.press("esc") },
		"another plan": func(a *app) { a.press("esc", "down"); a.send(key("enter")) },
		"r":            func(a *app) { a.send(key("r")) },
		"another page": func(a *app) { a.press("1", "3") },
		"left":         func(a *app) { a.press("esc", "esc") },
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := setupApply(t, "a.json", "b.json")
			a.checker = fake(apply.Checked{}, errors.New("late"))
			late := a.send(key("enter"))()
			leave(a)
			before := a.text()
			a.settle(a.send(late))
			if a.text() != before {
				t.Errorf("a late reply changed the screen:\n%s", a.text())
			}
		})
	}
	t.Run("list", func(t *testing.T) {
		a, _ := setupApply(t, "a.json")
		late := a.loadPlans("")()
		a.press("esc")
		a.settle(a.send(late))
		a.shows("No scan is open.")
	})
}

func TestApply_LeavingStopsTheCheck(t *testing.T) {
	for _, leave := range []string{"esc", "1", "r", "quit"} {
		t.Run(leave, func(t *testing.T) {
			a, _ := setupApply(t, "a.json")
			started, stopped := make(chan struct{}, 9), make(chan error, 9)
			a.checker = func(ctx context.Context, _ apply.Request) (apply.Checked, error) {
				started <- struct{}{}
				<-ctx.Done()
				stopped <- ctx.Err()
				return apply.Checked{Removable: []record.Move{{Root: "/mnt/archive", State: record.Verified}}}, ctx.Err()
			}
			a.volume = func(string) (mount.Volume, error) {
				t.Error("looked up a drive after the check was stopped")
				return mount.Volume{}, nil
			}
			check := a.send(key("enter"))
			reply := inBackground(check)
			receive(t, started)
			a.shows("Checking the plan", "esc stop")
			if leave == "quit" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				done := make(chan error, 1)
				go func() {
					done <- run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
				}()
				if err := receive(t, done); err == nil {
					t.Error("no error after a signal")
				}
			} else {
				a.send(key(leave))
			}
			if err := receive(t, stopped); !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			receive(t, reply)
			// A command that only starts now must not check anything.
			check()
			if len(started) != 0 {
				t.Error("checked after it was stopped")
			}
		})
	}
}

func TestApply_ChecksAgain(t *testing.T) {
	a, dir := setupApply(t, "a.json", "b.json")
	calls := 0
	a.checker = func(_ context.Context, req apply.Request) (apply.Checked, error) {
		calls++
		file, err := moves.Read(t.Context(), dir+"/b.json")
		if err != nil || req.File.Hash != file.Hash || req.Home != os.Getenv("HOME") {
			t.Errorf("checks %+v, %v", req, err)
		}
		return apply.Checked{Notes: []string{fmt.Sprintf("check %d", calls)}}, nil
	}
	a.press("down", "enter")
	a.shows("Warning: check 1")
	if err := os.WriteFile(dir+"/b.json", []byte(`{"format": 2, "entries": [{"id": "3"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.shows("Warning: check 2")
	a.hides("check 1")
	a.press("1", "3")
	a.shows("Warning: check 2")
}

func TestApply_StrayKeysDoNothing(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	calls := 0
	res, volume := everything("/home/me")
	a.volume = volume
	a.checker = func(context.Context, apply.Request) (apply.Checked, error) { calls++; return res, nil }
	a.press("enter")
	before, disk := a.text(), snapshot(t, os.Getenv("HOME"))
	for _, k := range []string{"enter", "y", " ", "d", "a", "f", "p", "s", "x"} {
		if cmd := a.send(key(k)); cmd != nil || a.text() != before {
			t.Errorf("%q did something:\n%s", k, a.text())
		}
	}
	if calls != 1 {
		t.Errorf("%d checks", calls)
	}
	if after := snapshot(t, os.Getenv("HOME")); !maps.Equal(disk, after) {
		t.Errorf("before %v\nafter  %v", disk, after)
	}
}

// With the real check, from the preview that saved the plan.
func TestApply_RealCheck(t *testing.T) {
	a, dataDir, _ := setupPlan(t, "Documents/old", "Documents/tapes")
	a.press("p", "a")
	if a.applying != nil {
		t.Fatal("a left a preview that isn't saved")
	}
	a.press("s")
	a.shows("a check a saved plan")
	home := os.Getenv("HOME")
	before := snapshot(t, home)
	a.press("a", "enter")
	path := plans(t, dataDir)[0]
	file, err := moves.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	a.shows("Saved plan "+path, "To nas at "+drive+": 2 folders, needs 400 MiB", "~/Documents/tapes", "to "+drive+"/diskmap-test/old", "Approval code: "+file.Code)
	a.hides("Removal code")
	if err := os.Rename(home+"/Documents/tapes", home+"/Documents/tapes2"); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.shows("Problem: the plan no longer holds:", "  ~/Documents/tapes: it is not in a plan made now", "Make a new plan with")
	a.hides("pproval code")
	if err := os.Rename(home+"/Documents/tapes2", home+"/Documents/tapes"); err != nil {
		t.Fatal(err)
	}
	a.press("r", "esc", "r")
	after := snapshot(t, home)
	delete(before, home+"/Documents")
	delete(after, home+"/Documents") // its time changed
	if !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	a.press("esc")
	a.shows(moves.Saved + path)
}

func TestApply_At80Columns(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	res, volume := everything(os.Getenv("HOME"))
	res.Interrupted, res.Removable = nil, res.Removable[3:]
	a.checker, a.volume = fake(res, nil), volume
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.press("enter")
	a.applying.check.path = "/data/plans/a.json"
	_, page, _ := strings.Cut(a.text(), "No scan open\n")
	const want = `Saved plan /data/plans/a.json

Warning: the record in /data is older
Index /data/index.db
Ages are counted from the scan.

To nas at /mnt/archive: 1 folder, needs 3.0 MiB
  It has 9.0 GiB free now.
  Removing the originals later would free about 3.0 MiB on the source.
     3.0 MiB  800 days old  ~/Documents/tapes
              to /mnt/archive/tapes
              3 files, 3.0 MiB allocated. Last used long ago.
              Warning: some files are hard links to each other.

Together: needs 3.0 MiB at the destinations, would free about 3.0 MiB on the
source.
Clones, snapshots and later changes can make that less.
Nothing was moved just now. diskmap apply can copy what is in a saved plan.
The originals stay until you approve their removal too, so a copy alone frees
no space.

esc back  ↑↓ scroll  c copy  D delete originals  r check again  ? help  q quit`
	if page != want {
		t.Errorf("shows\n%s\nwant\n%s", page, want)
	}
	a.press("end")
	a.showsPage(`
The plan still holds. Approval code: 65b35741b622
The code changes when the file changes.

Recorded as copied. A removal deletes the originals that still match their
copy:
     5.0 MiB  ~/Documents/there
              to /mnt/archive/there

For each entry, a removal reads all of the copy again first, and each original
right before it deletes it. That takes about as long as the copy did. What
doesn't match stays.
After removal the archive has the only copy. Local Time Machine snapshots can
hold the space for about a day.

Removal code: 0123456789ab
The code changes when another entry is copied.

Press c to copy, which keeps the originals. Press D to delete the originals of
what was copied. Nothing starts before you confirm it. The codes are only for
diskmap apply.
esc back  ↑↓ scroll  c copy  D delete originals  r check again  ? help  q quit`)
}

func hostileMoves() []record.Move {
	return []record.Move{{Source: "/" + hostile, Destination: "/" + hostile, Kind: moves.Folder, State: record.Verified},
		{Source: "/" + strings.Repeat("long", 60), Destination: "/" + hostile, Kind: moves.Files, State: record.Removing}}
}

// checkHostile checks a plan with unsafe names in every place.
func (a *app) checkHostile() {
	a.press("3")
	a.applying = &applying{listed: true, files: []moves.SavedFile{{Path: "/" + hostile, Err: errors.New(hostile), Saved: time.Now()}}}
	made := &moves.Plan{Index: hostile, About: hostile, Destinations: []*moves.Destination{{Name: hostile, Root: hostile}},
		Entries: []moves.Entry{{Source: "/" + hostile, DestinationName: hostile, Destination: hostile, Reason: hostile, Warnings: []string{hostile}}}}
	res := apply.Checked{Plan: made, Notes: []string{hostile}, Interrupted: hostileMoves(), Removable: hostileMoves(), RemovalCode: "0123456789ab"}
	path := write(a.t, `{"format": 2, "entries": [{"id": "1"}]}`)
	a.checker = fake(res, nil)
	a.settle(a.checkPlan(path))
	a.applying.check.path = hostile
}

func TestApply_EveryLineCanBeReached(t *testing.T) {
	a, _ := setupApply(t)
	a.checkHostile()
	for _, size := range [][2]int{{80, 24}, {40, 10}, {20, 8}} {
		a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		a.press("g")
		seen := ""
		for range 400 {
			seen += a.text() + "\n"
			a.press("down")
		}
		body, _, _ := a.applyView()
		for _, line := range body {
			if !strings.Contains(seen, line) {
				t.Errorf("%v: %q never shows", size, line)
			}
		}
	}
}

// A lookup of a drive that was lost may never return, and nothing may wait for it.
func TestApply_LostDriveHoldsNothingUp(t *testing.T) {
	for _, during := range []string{"check", "removals"} {
		for _, leave := range []string{"esc", "1", "r", "quit"} {
			t.Run(during+", "+leave, func(t *testing.T) {
				a, _ := setupApply(t, "a.json")
				started, release := make(chan struct{}, 9), make(chan struct{})
				res, _ := everything(os.Getenv("HOME"))
				a.volume = func(string) (mount.Volume, error) {
					started <- struct{}{}
					<-release
					return mount.Volume{}, nil
				}
				a.checker = func(_ context.Context, req apply.Request) (apply.Checked, error) {
					if during == "check" {
						_, _ = req.Volume("")
					}
					return res, nil
				}
				reply := inBackground(a.send(key("enter")))
				receive(t, started)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					if leave != "quit" {
						a.send(key(leave))
					}
					_ = run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
				}()
				receive(t, done)
				if len(reply) != 0 {
					t.Error("the lookup had ended")
				}
				close(release)
				receive(t, reply)
			})
		}
	}
}

func TestApply_SaysWhatItsCodesAreFor(t *testing.T) {
	const approve, remove = "Press c to copy", "Press D to delete the originals"
	for name, tc := range map[string]struct {
		change func(res *apply.Checked) error
		flags  []string
	}{
		"both":          {func(*apply.Checked) error { return nil }, []string{approve, remove}},
		"only approval": {func(res *apply.Checked) error { res.Removable, res.RemovalCode = nil, ""; return nil }, []string{approve}},
		"only removal":  {func(res *apply.Checked) error { res.Before = res.Removable[:2]; return nil }, []string{remove}},
		"refused":       {func(*apply.Checked) error { return errors.New("no") }, []string{remove}},
		"none":          {func(res *apply.Checked) error { *res = apply.Checked{}; return errors.New("no") }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := setupApply(t, "a.json")
			res, volume := everything(os.Getenv("HOME"))
			err := tc.change(&res)
			a.checker, a.volume = fake(res, err), volume
			a.send(tea.WindowSizeMsg{Width: 400, Height: 100})
			a.press("enter")
			for _, flag := range []string{approve, remove} {
				if strings.Contains(a.text(), flag) != slices.Contains(tc.flags, flag) {
					t.Errorf("wrong about %q:\n%s", flag, a.text())
				}
			}
		})
	}
}

// Both entries would go under the same removal code, so the page has to tell them apart wherever the line breaks.
func TestApply_ShowsEverySpaceOfAName(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	home := os.Getenv("HOME")
	page := func(change func(res *apply.Checked)) string {
		res, volume := everything(home)
		change(&res)
		a.checker, a.volume = fake(res, nil), volume
		a.press("enter")
		defer a.press("esc")
		return a.text()
	}
	a.send(tea.WindowSizeMsg{Width: 80, Height: 200})
	for length := range 70 {
		start := strings.Repeat("a", length)
		for where, change := range map[string]func(res *apply.Checked, name string){
			"recorded source": func(res *apply.Checked, name string) { res.Removable[3].Source = home + "/" + name },
			"recorded target": func(res *apply.Checked, name string) { res.Removable[3].Destination = "/" + name },
			"source":          func(res *apply.Checked, name string) { res.Plan.Entries[0].Source = home + "/" + name },
			"target":          func(res *apply.Checked, name string) { res.Plan.Entries[0].Destination = "/" + name },
		} {
			one := page(func(res *apply.Checked) { change(res, start+" b") })
			two := page(func(res *apply.Checked) { change(res, start+"  b") })
			if one == two {
				t.Fatalf("%s: a double space after %d letters doesn't show:\n%s", where, length, two)
			}
		}
	}
}

func TestApply_CutsNothingOff(t *testing.T) {
	a, dir := setupApply(t)
	home := os.Getenv("HOME")
	name := strings.Repeat("a-long--name/", 30) + strings.Repeat("-", 150) + hostile + strings.Repeat("終わり", 40)
	savePlan(t, dir+"/a.json", 0)
	file, err := moves.Read(t.Context(), dir+"/a.json")
	if err != nil {
		t.Fatal(err)
	}
	res, volume := everything(home)
	d, e, m := res.Plan.Destinations[0], &res.Plan.Entries[0], &res.Removable[3]
	res.Plan.Index, d.Root, e.Source, e.Destination, m.Source, m.Destination = "/1"+name, "/2"+name, "/3"+name, "/4"+name, "/5"+name, "/6"+name
	res.Notes = []string{"7" + name}
	a.volume = volume
	squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
	for width := 14; width <= 90; width++ { // 14 is the smallest one with room for a code
		a.send(tea.WindowSizeMsg{Width: width, Height: 2000})
		for _, refused := range []error{nil, moves.Refused{"8" + name, "9" + name}} {
			a.checker = fake(res, refused)
			a.applying = &applying{}
			a.settle(a.checkPlan(dir + "/a.json"))
			a.applying.check.path = "/0" + name
			text := a.text()
			wants := []string{"/0" + name, "7" + name, "/5" + name, "/6" + name}
			codes := []string{res.RemovalCode}
			if refused == nil {
				wants, codes = append(wants, "/1"+name, res.Plan.Title(d), e.Line(home), e.Target()), append(codes, file.Code)
			} else {
				wants = append(wants, "8"+name, "9"+name)
			}
			for _, want := range wants {
				if !strings.Contains(squeeze(text), squeeze(clean(want))) {
					t.Fatalf("%d columns: %q isn't all there:\n%s", width, clean(want), text)
				}
			}
			for _, code := range codes {
				if !strings.Contains(text, code) {
					t.Errorf("%d columns: the code %s is not in one piece:\n%s", width, code, text)
				}
			}
		}
	}
}

func TestApply_RefusedWithoutLastUse(t *testing.T) {
	a, _ := setupApply(t, "a.json") // its check, copy and removal fail the test if they run
	a.lastUsed = nil
	a.press("enter")
	a.shows("Problem: apply is not available on this system, because it has no last-use dates")
	a.hides("c copy")
	a.hides("D delete originals")
	a.press("c", "y", "D", "y")
	if a.run != nil {
		t.Error("started a run")
	}
}
