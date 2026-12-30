package tui

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

const (
	modeLine = "Move mode on: y deletes originals."
	willMove = "Move mode: y copies what is in this plan, verifies the copies, and then deletes the originals, without asking again."
	modeOn   = "Move mode is on."
	allStay  = "If the copy or the check after it has a problem or a new warning, or you press Esc before the removal begins, all originals stay. If the removal stops or can't finish a folder, D goes on with what is left. M switches this off."
	dLater   = "To delete the originals of what was copied, press D on the check of this plan in the viewer, or run: diskmap apply <plan> --remove <code>"
	useD     = "To delete the originals, press esc for the new check of the plan, and D there."

	// codeAfter is the removal code of the check after the copy.
	codeAfter = "fedcba987654"
)

// setupMove shows a check in move mode. The copy is ready to succeed, and the next check then finds all of it copied and
// has the same warning as the one on the screen.
func setupMove(t *testing.T) (a *app, copies *pausedCopy, removals *pausedRemoval, after *apply.Checked) {
	t.Helper()
	a, copies, _ = setupCopy(t)
	copies.res = apply.Result{Copied: []moves.Entry{entry("tapes")}}
	removals = newPausedRun[apply.Removal]()
	a.remover = removals.run
	res, _ := everything(os.Getenv("HOME"))
	after = &res
	after.Plan, after.Interrupted, after.RemovalCode = nil, nil, codeAfter
	after.Removable = append([]record.Move{movedNow("tapes")}, after.Removable...)
	a.press("M")
	a.checker = func(context.Context, apply.Request) (apply.Checked, error) { return *after, nil }
	return a, copies, removals, after
}

// movedNow is what the record has once entry(name) was copied.
func movedNow(name string) record.Move {
	e := entry(name)
	return record.Move{ID: "m-" + name, Entry: e.ID, Source: e.Source, Root: "/mnt/archive", Destination: e.Destination, VolumeUUID: "U-1",
		Kind: e.Kind, Bytes: e.Logical, State: record.Verified}
}

// startMoving returns the command that waits for the next event, once the copy runs.
func (a *app) startMoving(p *pausedCopy) tea.Cmd {
	a.t.Helper()
	next := a.send(key("y"))
	receive(a.t, p.running)
	return next
}

// moveHostile shows a move of a plan with unsafe names in every place.
func (a *app) moveHostile(p runProgress) {
	a.copyHostile(p)
	a.run.moves, a.run.latest = true, make(chan runProgress, 1)
}

func TestMoveMode_LineOnEveryPage(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	res, volume := everything(os.Getenv("HOME"))
	a.checker, a.volume = fake(res, nil), volume
	if a.moveMode || newModel().moveMode {
		t.Fatal("on at start")
	}
	a.hides(modeOn)

	pages := map[string]func(){
		"saved plans":   func() {},
		"check":         func() { a.press("enter") },
		"copy question": func() { a.press("enter", "c") },
		"copying":       func() { a.run = &applyRun{cancel: func() {}} },
		"report":        func() { a.press("esc") },
		"moved folders": func() { a.press("esc", "m") },
		"home":          func() { a.press("1") },
		"browse":        func() { a.press("2") },
		"history":       func() { a.press("4") },
		"doctor":        func() { a.press("5") },
		"new scan":      func() { a.press("6") },
		"help":          func() { a.press("?") },
		"quit question": func() { a.job, a.asking = &job{}, true },
		"leaving":       func() { a.job, a.leaving = &job{}, true },
	}
	for name, enter := range pages {
		for _, on := range []bool{true, false} {
			a.job, a.run, a.asking, a.leaving, a.help, a.moved = nil, nil, false, false, false, nil
			a.page = reportsPage
			a.settle(a.loadPlans(""))
			a.press("M")
			if a.moveMode != on {
				t.Fatalf("%s: M didn't switch the mode", name)
			}
			enter()
			for _, size := range [][2]int{{400, 40}, {80, 24}, {40, 10}, {40, 3}} {
				a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				for line, want := range map[string]bool{modeLine: on && name == "check", modeOn: on && name != "check"} {
					if strings.Contains(a.text(), line) != want || strings.Contains(a.View().Content, bold.Render(line)) != want {
						t.Errorf("%s at %v: the mode is %v, but shows\n%s", name, size, on, a.text())
					}
				}
			}
		}
	}
}

func TestMoveMode_SwitchesOnACheck(t *testing.T) {
	a, _, _ := setupCopy(t)
	before := a.text()
	a.shows(moves.Note)
	off := func() {
		t.Helper()
		if a.moveMode || a.run != nil || a.text() != before {
			t.Errorf("shows\n%s\nwant\n%s", a.text(), before)
		}
	}
	checked := a.applying.check
	a.applying.check = &planCheck{cancel: func() {}}
	if a.press("M"); a.moveMode {
		t.Error("M switched the mode on during a check")
	}
	a.applying.check = checked
	a.press("y")
	off()
	a.press("M")
	a.shows(willMove, allStay, modeLine, "y move", "Only y starts without asking.")
	a.hides("Nothing starts before you confirm it.")
	a.press("M")
	off()
	a.press("esc", "M", "enter")
	a.shows(willMove, allStay, modeLine, "y move", "Only y starts without asking.")
	a.press("M")
	off()
}

// The question can have said that the originals stay, so y after a key that closed it must not move anything.
func TestMoveMode_StrayKeyAtAQuestion(t *testing.T) {
	const off = "Move mode is off now, because a key that doesn't answer the question closed it."
	a, copies, removals, _ := setupMove(t)
	close(copies.resume)
	close(removals.resume)
	res, _ := everything(os.Getenv("HOME"))
	a.checker = fake(res, nil)
	check := a.applying.check
	for _, keys := range [][]string{{"c", "o", "p", "y"}, {"D", "a", "y"}, {"D", "c", "y"}, {"c", "M", "y"}, {"c", "r", "y"}, {"c", "1", "3", "y"}} {
		a.backTo(check)
		a.moveMode, a.applying.modeOff = true, false
		a.press(keys...)
		if copies.calls+removals.calls != 0 || a.run != nil || a.moveMode {
			t.Fatalf("%q: %d copies, %d removals, the mode is %v", keys, copies.calls, removals.calls, a.moveMode)
		}
		a.shows(off, "c copy")
		a.hides(modeOn)
		a.hides(modeLine)
	}
	a.press("esc", "enter")
	a.hides(off)

	// Without the mode there is nothing to say, and esc is an answer.
	a.press("c", "a")
	a.hides(off)
	a.press("esc", "M", "enter", "c", "?", "?", "down", "esc")
	a.shows(willMove, modeLine)
}

func TestMoveMode_PlanFileGone(t *testing.T) {
	a, copies, removals, _ := setupMove(t)
	if err := os.Remove(a.applying.check.path); err != nil {
		t.Fatal(err)
	}
	a.press("y")
	a.shows(apply.Untouched, "Problem: ")
	if out := a.run.outcome(); !a.run.failed || out[0] != apply.Untouched || copies.calls+removals.calls != 0 {
		t.Errorf("failed: %v, %d copies, %d removals, prints %q", a.run.failed, copies.calls, removals.calls, out)
	}
}

func TestMoveMode_SaysWhatYDoes(t *testing.T) {
	const earlier, there = "It also deletes the originals of ", "What is already there is compared instead of copied"
	const nothing, onlyD = "there is nothing here that y could move", "D deletes the originals of what was copied earlier, once you confirm it."
	for name, tc := range map[string]struct {
		change       func(res *apply.Checked)
		wants, hides []string
	}{
		"none copied earlier": {func(res *apply.Checked) { res.Removable, res.RemovalCode = nil, "" }, []string{willMove}, []string{earlier, there, nothing}},
		"originals gone":      {func(res *apply.Checked) { res.Removable, res.RemovalCode = res.Removable[:1], "" }, []string{willMove}, []string{earlier}},
		"one copied earlier": {func(res *apply.Checked) { res.Removable = res.Removable[3:] },
			[]string{willMove, earlier + "1 folder copied earlier with this plan."}, nil},
		"some copied earlier": {func(*apply.Checked) {}, []string{willMove, earlier + "3 folders copied earlier with this plan."}, nil},
		"already there": {func(res *apply.Checked) { res.Plan.Seen = []moves.Entry{entry("album")} },
			[]string{willMove, there + ", and its originals are deleted too.", "This check did not compare the contents. If diskmap"}, nil},
		"all copied":  {func(res *apply.Checked) { res.Before = res.Removable[:2] }, []string{nothing, onlyD, "Nothing starts before you confirm it."}, []string{willMove, "y move"}},
		"all is done": {func(res *apply.Checked) { res.Before, res.RemovalCode = make([]record.Move, 2), "" }, []string{nothing}, []string{willMove, onlyD}},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, _ := setupCopy(t)
			res, _ := everything(os.Getenv("HOME"))
			tc.change(&res)
			a.checker = fake(res, nil)
			a.press("esc", "M", "enter")
			a.shows(tc.wants...)
			for _, unwanted := range tc.hides {
				a.hides(unwanted)
			}
			if tc.wants[0] == nothing {
				a.shows(modeOn)
				a.press("y")
				if a.run != nil {
					t.Error("moves nothing")
				}
				return
			}
			a.hides("The originals stay until")
			a.hides("keep the originals.")
			a.press("M")
			a.shows(moves.Note)
			if name == "already there" {
				a.shows("This check did not compare the contents, so keep the originals.")
			}
		})
	}
}

// With the real check, so that only y itself keeps the made-up folders as they are.
func TestMoveMode_OffYStartsNothing(t *testing.T) {
	a, _, target := setupReal(t, "old")
	home := os.Getenv("HOME")
	a.copier = func(context.Context, apply.Request, string) (apply.Result, error) {
		t.Error("ran a copy")
		return apply.Result{}, nil
	}
	a.remover = func(context.Context, apply.Request, string) (apply.Removal, error) {
		t.Error("ran a removal")
		return apply.Removal{}, nil
	}
	before, there := snapshot(t, home), snapshot(t, target)
	a.press("a", "M", "y", "M", "enter")
	a.shows("Press c to copy", "Nothing starts before you confirm it.")
	screen := a.text()
	for _, k := range []string{"y", "enter"} {
		if a.send(key(k)) != nil || a.run != nil || a.applying.check.asks || a.text() != screen {
			t.Errorf("%q did something:\n%s", k, a.text())
		}
	}
	if after := snapshot(t, home); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	if after := snapshot(t, target); !maps.Equal(there, after) {
		t.Errorf("at the destination before %v\nafter  %v", there, after)
	}
}

func TestMoveMode_OnlyYOnACheckMoves(t *testing.T) {
	a, copies, removals, _ := setupMove(t)
	close(copies.resume)
	close(removals.resume)
	check := a.applying.check
	still := func(what string) {
		t.Helper()
		if copies.calls+removals.calls != 0 || a.run != nil {
			t.Fatalf("%s started a run", what)
		}
	}
	for _, k := range everyKey() {
		a.backTo(check)
		a.moveMode = true
		a.settle(a.send(k))
		a.settle(a.send(tea.PasteMsg{Content: "y"}))
		still(k.String())
	}
	for what, enter := range map[string]func(){
		"y on another page":    func() { a.press("1") },
		"y in the help":        func() { a.press("?") },
		"y before quitting":    func() { a.asking = true },
		"y on the list":        func() { a.press("esc") },
		"y during the check":   func() { a.applying.check = &planCheck{cancel: func() {}} },
		"y during an import":   func() { a.job = &job{} },
		"y without the switch": func() { a.press("M") },
	} {
		a.backTo(check)
		a.moveMode = true
		enter()
		a.press("y")
		still(what)
	}
	a.backTo(check)
	a.moveMode, a.job = true, &job{}
	a.press("y")
	a.shows("The import is still running. A move can start once it has ended.")

	// The questions of c and D come first, and their y does only what they ask.
	a.backTo(check)
	a.moveMode = true
	a.press("c", "y")
	if copies.calls != 1 || removals.calls != 0 || a.run.moves {
		t.Errorf("%d copies and %d removals after c and y", copies.calls, removals.calls)
	}
}

func TestMoveMode_CopiesChecksAndRemoves(t *testing.T) {
	a, copies, removals, after := setupMove(t)
	path, checks := a.applying.check.path, 0
	checking, checked := make(chan apply.Request, 1), make(chan struct{})
	a.checker = func(_ context.Context, req apply.Request) (apply.Checked, error) {
		if checks++; checks == 1 {
			checking <- req
			<-checked
		}
		return *after, nil
	}
	next := a.startMoving(copies)
	a.shows("Checking the plan, the folders and earlier copies…", "esc stop safely")
	a.wantsRequest(copies.req, path)
	copies.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: apply.Copied})
	copies.req.Progress(apply.Progress{Entry: entry("photos"), Phase: apply.Reading, Bytes: 1 << 20})
	next = a.send(next())
	a.shows("Copying ~/Documents/photos, 4.0 MiB", "1.0 MiB of 4.0 MiB read back", "Copied and checked so far: 1 folder.",
		"Once everything is copied and checked, the originals are deleted. Esc before that keeps all of them. Leaving this page doesn't stop the move.")
	a.hides("The originals stay.")
	a.press("6")
	a.shows("A move is running.", "Move: 1.0 MiB of 4.0 MiB read back. 3 shows details.")
	a.press("3")

	// A plan file that changes now can't change what is moved.
	if err := os.WriteFile(path, []byte(`{"format": 2, "entries": [{"id": "3"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	close(copies.resume)
	again := receive(t, checking)
	next = a.send(next())
	a.shows("Everything is copied. Checking the plan again before the first original goes…")
	a.press("1")
	a.shows("Move: checking again. 3 shows details.")
	a.press("3")
	if removals.calls != 0 {
		t.Error("the removal didn't wait for the check")
	}
	close(checked)
	receive(t, removals.running)
	next = a.send(next())
	a.shows("Checking the record of copies…")
	if copies.code != copies.req.File.Code || removals.code != codeAfter || again.File != copies.req.File || removals.req.File != copies.req.File {
		t.Errorf("codes %q and %q", copies.code, removals.code)
	}
	removals.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: apply.Removing, Bytes: 1 << 20})
	next = a.send(next())
	a.shows("Comparing the originals and the copy of ~/Documents/tapes", "Finished so far: the originals of 0 folders.", "A stop takes effect before the next original goes")

	removals.res, _ = partlyRemoved()
	removals.res.Before, removals.res.Left = nil, nil
	close(removals.resume)
	a.settle(next)
	a.shows("Copied and checked 1 folder with 4.0 MiB.", "Originals removed:\n", "This run removed 3 files with 4.0 MiB.", "The plan was checked again after that:")
	a.hides(apply.Untouched)
	a.hides("Problem: ")
	if out := a.run.outcome(); a.run.failed || slices.ContainsFunc(out, func(l string) bool { return strings.Contains(l, "press D") }) {
		t.Errorf("failed: %v, prints %q", a.run.failed, out)
	}
	a.press("y") // the result has no key that moves
	if copies.calls != 1 || removals.calls != 1 {
		t.Errorf("%d copies, %d removals", copies.calls, removals.calls)
	}
}

func TestMoveMode_StopsBeforeDeleting(t *testing.T) {
	const fresh = "a new warning"
	failing := func(err error) func(a *app, _ *pausedCopy, after *apply.Checked) {
		return func(a *app, _ *pausedCopy, after *apply.Checked) {
			calls := 0
			a.checker = func(context.Context, apply.Request) (apply.Checked, error) {
				if calls++; calls == 1 {
					return *after, err
				}
				return *after, nil
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(a *app, copies *pausedCopy, after *apply.Checked)
		esc    bool // while the copy ends
		wants  []string
	}{
		"copy failed after one folder": {func(_ *app, copies *pausedCopy, _ *apply.Checked) { copies.res, copies.err = partly() }, false,
			[]string{"Copied and checked 1 folder with 4.0 MiB.", "Not copied:\n  ~/Documents/photos", "Problem: the drive is full"}},
		"one folder not recorded": {func(_ *app, copies *pausedCopy, _ *apply.Checked) {
			copies.res.Refused = []apply.Refusal{{Entry: entry("album"), Err: errors.New("other contents")}}
			copies.err = errors.New("1 folder could not be recorded as a copy")
		}, false, []string{"Copied and checked 1 folder", "Reason: other contents", "Problem: 1 folder could not be recorded as a copy"}},
		"esc stopped the copy": {func(_ *app, copies *pausedCopy, _ *apply.Checked) { copies.err = context.Canceled }, true,
			[]string{"Copied and checked 1 folder", "Problem: stopped before everything was copied: context canceled"}},
		"esc too late for the copy": {func(*app, *pausedCopy, *apply.Checked) {}, true,
			[]string{"Copied and checked 1 folder", "Problem: stopped before the first original was deleted: context canceled"}},
		"cancelled during the check": {func(a *app, _ *pausedCopy, after *apply.Checked) {
			a.checker = func(context.Context, apply.Request) (apply.Checked, error) {
				if a.run != nil && !a.run.finished {
					a.run.cancel()
				}
				return *after, nil
			}
		}, false, []string{"Copied and checked 1 folder", "Problem: stopped before the first original was deleted: context canceled"}},
		"warning of the copy": {func(_ *app, copies *pausedCopy, _ *apply.Checked) { copies.res.Notes = []string{fresh} }, false,
			[]string{"Warning: " + fresh, "Problem: there is a warning that the check before the copy didn't have, so no original was deleted"}},
		"warning of the check": {func(_ *app, _ *pausedCopy, after *apply.Checked) { after.Notes = append(after.Notes, fresh) }, false,
			[]string{"Warning: " + fresh, "Problem: there is a warning that the check before the copy didn't have, so no original was deleted"}},
		"check refused": {failing(moves.Refused{"~/a: its files changed"}), false,
			[]string{"Problem: the check after the copy failed, so no original was deleted: the plan no longer holds:\n  ~/a: its files changed"}},
		"not all copied": {func(_ *app, _ *pausedCopy, after *apply.Checked) { after.Plan = &moves.Plan{} }, false,
			[]string{"Problem: the check after the copy doesn't find all of the plan copied, so no original was deleted"}},
		"a copy interrupted": {func(_ *app, _ *pausedCopy, after *apply.Checked) { after.Interrupted = []record.Move{movedNow("half")} }, false,
			[]string{"Problem: the check after the copy doesn't find all of the plan copied, so no original was deleted"}},
		"copied by another run": {func(_ *app, _ *pausedCopy, after *apply.Checked) {
			after.Removable = append(after.Removable, movedNow("other"))
		}, false, []string{"Problem: something else copied ", "/Documents/other with this plan meanwhile, so no original was deleted"}},
		"no removal code": {func(_ *app, _ *pausedCopy, after *apply.Checked) { after.RemovalCode = "" }, false,
			[]string{"Problem: the check after the copy found no originals to delete"}},
		"copy crashed": {func(a *app, copies *pausedCopy, _ *apply.Checked) {
			run := a.copier
			a.copier = func(ctx context.Context, req apply.Request, code string) (apply.Result, error) {
				_, _ = run(ctx, req, code)
				panic("boom")
			}
		}, false, []string{"Problem: the copy crashed: boom. Check the plan again to see how far it got"}},
		"check crashed": {func(a *app, _ *pausedCopy, after *apply.Checked) {
			calls := 0
			a.checker = func(context.Context, apply.Request) (apply.Checked, error) {
				if calls++; calls == 1 {
					panic("boom")
				}
				return *after, nil
			}
		}, false, []string{"Copied and checked 1 folder", "Problem: the check after the copy crashed: boom."}},
	} {
		t.Run(name, func(t *testing.T) {
			a, copies, removals, after := setupMove(t)
			a.send(tea.WindowSizeMsg{Width: 400, Height: 100})
			tc.change(a, copies, after)
			next := a.startMoving(copies)
			if tc.esc {
				a.press("esc")
				a.shows("Stopping safely…", "The originals stay too.")
			}
			close(copies.resume)
			a.settle(next)
			if removals.calls != 0 {
				t.Fatal("ran a removal")
			}
			a.shows(append(tc.wants, apply.Untouched)...)
			if strings.Contains(a.text(), useD) != (after.RemovalCode != "") {
				t.Errorf("wrong about D:\n%s", a.text())
			}
			if out := a.run.outcome(); !a.run.failed || out[len(out)-1] != dLater {
				t.Errorf("failed: %v, prints %q", a.run.failed, out)
			}
		})
	}
}

// The second check has the context that Esc cancels, so it doesn't go on for long after that.
func TestMoveMode_EscStopsTheSecondCheck(t *testing.T) {
	a, copies, removals, after := setupMove(t)
	checking, calls := make(chan struct{}, 1), 0
	a.checker = func(ctx context.Context, _ apply.Request) (apply.Checked, error) {
		if calls++; calls > 1 {
			return *after, nil
		}
		checking <- struct{}{}
		select {
		case <-ctx.Done():
			return apply.Checked{}, ctx.Err()
		case <-time.After(5 * time.Second):
			t.Error("esc didn't reach the check")
			return *after, nil
		}
	}
	close(copies.resume)
	next := a.startMoving(copies)
	receive(t, checking)
	next = a.send(next())
	a.press("esc")
	a.shows("Stopping safely… What was copied stays, and so do the originals.")
	a.settle(next)
	a.shows("Copied and checked 1 folder", "Problem: stopped before the first original was deleted: context canceled", apply.Untouched, useD)
	if removals.calls != 0 {
		t.Error("ran a removal")
	}
}

// A plan file that changed since the check has another code, which the real copy refuses.
func TestMoveMode_FileChangedAfterTheCheck(t *testing.T) {
	a, _, removals, _ := setupMove(t)
	a.copier = apply.Run
	if err := os.WriteFile(a.applying.check.path, []byte(`{"format": 2, "entries": [{"id": "3"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.press("y")
	a.shows("Problem: nothing was copied: the code doesn't approve this file as it is now", apply.Untouched)
	if removals.calls != 0 {
		t.Error("ran a removal")
	}
}

func TestMoveMode_RemovalProblems(t *testing.T) {
	a, copies, removals, _ := setupMove(t)
	next := a.startMoving(copies)
	removals.res, removals.err = partlyRemoved()
	close(copies.resume)
	close(removals.resume)
	a.settle(next)
	a.shows("Copied and checked 1 folder", "Originals removed:\n", "Not finished:\n", "Reason: the original changed", "Problem: the removal isn't finished for 2 folders", useD)
	a.hides(apply.Untouched)
	if out := strings.Join(a.run.outcome(), "\n") + "\n"; !strings.HasSuffix(out, goOn) {
		t.Errorf("prints\n%s", out)
	}

	a, copies, _, _ = setupMove(t)
	close(copies.resume)
	a.remover = func(context.Context, apply.Request, string) (apply.Removal, error) { panic("boom") }
	a.press("y")
	a.shows("Copied and checked 1 folder", "Problem: the removal crashed: boom. Check the plan again to see how far it got")
	a.hides(apply.Untouched)
	if out := strings.Join(a.run.outcome(), "\n") + "\n"; !strings.HasSuffix(out, goOn) {
		t.Errorf("prints\n%s", out)
	}
}

func TestMoveMode_QuitAsksStopsAndWaits(t *testing.T) {
	const kept, partial = "The move is still running. No original was deleted yet.", "The removal of originals is still running."
	for at, tc := range map[stage]struct{ asks, stops, prints string }{
		copying:    {kept, "The unfinished copy is discarded. What was copied and checked before stays. The originals stay too.", dLater + "\n"},
		rechecking: {kept, "What was copied stays, and so do the originals.", dLater + "\n"},
		deleting:   {partial, "What was removed stays removed. The other originals stay.", goOn},
	} {
		for _, signal := range []bool{false, true} {
			a, copies, removals, after := setupMove(t)
			checking, checked := make(chan struct{}, 1), make(chan struct{})
			a.checker = func(context.Context, apply.Request) (apply.Checked, error) {
				checking <- struct{}{}
				<-checked
				return *after, nil
			}
			next, ctx := a.startMoving(copies), copies.ctx
			removals.res, removals.err = partlyRemoved()
			if at == copying {
				copies.err = context.Canceled
			} else {
				close(copies.resume)
				receive(t, checking)
				next = a.send(next())
			}
			if at == deleting {
				close(checked)
				receive(t, removals.running)
				next = a.send(next())
			}
			end := func() {
				switch at {
				case copying:
					close(copies.resume)
				case rechecking:
					close(checked)
				case deleting:
					close(removals.resume)
				}
			}

			var out bytes.Buffer
			stopped, stop := context.WithCancel(t.Context())
			stop()
			quit := func() error {
				return run(stopped, stop, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
			}
			if signal {
				ended := make(chan error, 1)
				go func() { ended <- quit() }()
				receive(t, ctx.Done())
				end()
				if err := receive(t, ended); err == nil || !strings.HasPrefix(out.String(), "Waiting for the move to end safely.\n") {
					t.Errorf("stage %d: %v, printed\n%s", at, err, out.String())
				}
			} else {
				a.press("q")
				a.shows(tc.asks, "x stop and quit  esc stay")
				a.press("esc", "q", "enter", "y")
				if a.quit || a.leaving || ctx.Err() != nil {
					t.Fatalf("stage %d: stopped without a choice", at)
				}
				a.press("x")
				a.shows(tc.stops, "diskmap quits as soon as the move has ended.")
				if a.quit || ctx.Err() == nil {
					t.Fatalf("stage %d: quit = %v, err = %v", at, a.quit, ctx.Err())
				}
				end()
				a.settle(next)
				if !a.quit {
					t.Fatal("did not quit after the move")
				}
				_ = quit()
			}
			if want := map[bool]int{true: 1}[at == deleting]; removals.calls != want {
				t.Errorf("stage %d: %d removals", at, removals.calls)
			}
			if !strings.Contains(out.String(), "Copied and checked 1 folder with 4.0 MiB.\n") || !strings.HasSuffix(out.String(), tc.prints) ||
				strings.Contains(out.String(), apply.Untouched) != (at != deleting) {
				t.Errorf("stage %d: printed\n%s", at, out.String())
			}
		}
	}
}

func TestMoveMode_CopyAndRemovalStayTheSame(t *testing.T) {
	a, dataDir, target := setupReal(t, "old")
	docs := os.Getenv("HOME") + "/Documents"
	before := snapshot(t, docs)
	a.press("a", "M", "enter", "c")
	a.shows("Press y to copy what is in the plan", "The originals stay.")
	a.press("y")
	a.shows("Copied and checked 1 folder", apply.Untouched)
	if after := snapshot(t, docs); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	a.press("M") // nothing happens while a result is shown
	a.shows(modeOn)
	a.press("esc")
	a.shows("there is nothing here that y could move. D deletes")
	a.press("y", "D")
	a.shows("Press y to delete these originals.")
	a.press("y")
	a.shows("Originals removed:")
	wantStates(t, dataDir, map[string]record.State{"old": record.Done})
	wantCopy(t, target+"/diskmap-test/old", 101<<20)
	gone(t, docs+"/old")
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is there: %v", path, err)
	}
}

// wantCopy expects the files that setupReal makes in each folder. x has one letter and then only zeros.
func wantCopy(t *testing.T, folder string, length int) {
	t.Helper()
	for name, size := range map[string]int{"/x": length, "/sub/y": 3 << 10} {
		got, err := os.ReadFile(folder + name)
		if err != nil || len(got) != size || got[0] != 'x' || bytes.Count(got, []byte{0}) != size-1 {
			t.Errorf("%s%s isn't what was made: %d bytes, %v", folder, name, len(got), err)
		}
	}
}

// wantStates compares the newest move of each folder with the record.
func wantStates(t *testing.T, dataDir string, want map[string]record.State) {
	t.Helper()
	list, err := record.Read(dataDir, os.Getenv("DISKMAP_CONFIG"))
	states := map[string]record.State{}
	for _, m := range slices.Backward(list.Moves) {
		states[filepath.Base(m.Source)] = m.State
	}
	if err != nil || !maps.Equal(states, want) {
		t.Errorf("recorded %v, %v, want %v", states, err, want)
	}
}

// pauses makes a run wait at the first progress that at accepts.
func pauses(req *apply.Request, at func(apply.Progress) bool, reached, resume chan struct{}) {
	report, waited := req.Progress, false
	req.Progress = func(p apply.Progress) {
		report(p)
		if !waited && at(p) {
			waited = true
			reached <- struct{}{}
			<-resume
		}
	}
}

// With the real copy, check and removal. Esc comes while the second folder is copied, and the next y then moves both.
func TestMoveMode_RealEscWhileCopying(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs, reached, resume := os.Getenv("HOME")+"/Documents", make(chan struct{}, 1), make(chan struct{})
	first := ""
	a.copier = func(ctx context.Context, req apply.Request, code string) (apply.Result, error) {
		pauses(&req, func(p apply.Progress) bool {
			if first == "" {
				first = filepath.Base(p.Entry.Source)
			}
			return filepath.Base(p.Entry.Source) != first && p.Phase == apply.Copying
		}, reached, resume)
		return apply.Run(ctx, req, code)
	}
	before := snapshot(t, docs)
	a.press("a", "M", "enter")
	next := a.send(key("y"))
	receive(t, reached)
	a.press("esc")
	close(resume)
	a.settle(next)
	a.shows("Copied and checked 1 folder with 101 MiB.", "Not copied:", apply.Untouched, "Problem: stopped before everything was copied", useD)
	if after := snapshot(t, docs); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	if left, err := filepath.Glob(target + "/.diskmap-staging/*"); err != nil || len(left) > 0 {
		t.Errorf("staged %q, %v", left, err)
	}
	second := map[string]string{"old": "tapes", "tapes": "old"}[first]
	gone(t, target+"/diskmap-test/"+second)
	wantStates(t, dataDir, map[string]record.State{first: record.Verified, second: record.Failed})

	a.copier = apply.Run
	a.press("esc")
	a.shows(willMove, "It also deletes the originals of 1 folder copied earlier with this plan.")
	a.press("y")
	a.shows("Copied and checked 1 folder with 101 MiB.", "Originals removed:\n", "This run removed 4 files with 202 MiB.")
	a.hides("Problem: ")
	for _, name := range []string{"old", "tapes"} {
		gone(t, docs+"/"+name)
		wantCopy(t, target+"/diskmap-test/"+name, 101<<20)
	}
	wantStates(t, dataDir, map[string]record.State{"old": record.Done, "tapes": record.Done})
	a.press("esc")
	a.shows("there is nothing here that y could move.")
	a.press("esc", "esc", "esc", "m") // the list, the preview and the report
	a.shows("done", "~/Documents/old", "~/Documents/tapes")
}

// Esc comes when the only folder is already copied and recorded, so the real copy still succeeds.
func TestMoveMode_RealEscAfterTheCopy(t *testing.T) {
	a, dataDir, target := setupReal(t, "old")
	docs, reached, resume := os.Getenv("HOME")+"/Documents", make(chan struct{}, 1), make(chan struct{})
	var copyErr error
	a.copier = func(ctx context.Context, req apply.Request, code string) (apply.Result, error) {
		pauses(&req, func(p apply.Progress) bool { return p.Phase == apply.Copied }, reached, resume)
		res, err := apply.Run(ctx, req, code)
		copyErr = err
		return res, err
	}
	before := snapshot(t, docs)
	a.press("a", "M", "enter")
	checks := 0
	a.checker = func(ctx context.Context, req apply.Request) (apply.Checked, error) {
		checks++
		return apply.Check(ctx, req)
	}
	next := a.send(key("y"))
	receive(t, reached)
	a.press("esc")
	close(resume)
	a.settle(next)
	if copyErr != nil || checks != 1 { // the one that the result shows
		t.Errorf("the copy ended with %v, %d checks", copyErr, checks)
	}
	a.shows("Copied and checked 1 folder with 101 MiB.", apply.Untouched, "Problem: stopped before the first original was deleted: context canceled", useD)
	if after := snapshot(t, docs); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	wantCopy(t, target+"/diskmap-test/old", 101<<20)
	wantStates(t, dataDir, map[string]record.State{"old": record.Verified})
}

// The folder that is copied second changes while the first one is copied.
func TestMoveMode_RealCopyErrorKeepsAll(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs := os.Getenv("HOME") + "/Documents"
	first, second := "", ""
	a.copier = func(ctx context.Context, req apply.Request, code string) (apply.Result, error) {
		report := req.Progress
		req.Progress = func(p apply.Progress) {
			report(p)
			if first == "" {
				first = filepath.Base(p.Entry.Source)
				second = map[string]string{"old": "tapes", "tapes": "old"}[first]
				if err := os.WriteFile(docs+"/"+second+"/sub/y", []byte("changed"), 0o600); err != nil {
					t.Error(err)
				}
			}
		}
		return apply.Run(ctx, req, code)
	}
	a.press("a", "M", "enter", "y")
	a.shows("Copied and checked 1 folder with 101 MiB.", "Not copied:\n  ~/Documents/"+second, apply.Untouched, "Problem: the plan no longer holds:", useD)
	wantCopy(t, docs+"/"+first, 101<<20)
	wantCopy(t, target+"/diskmap-test/"+first, 101<<20)
	if body, err := os.ReadFile(docs + "/" + second + "/sub/y"); err != nil || string(body) != "changed" {
		t.Errorf("the original has %q, %v", body, err)
	}
	wantStates(t, dataDir, map[string]record.State{first: record.Verified})
}

func TestMoveMode_RealOriginalChangedBeforeTheRemoval(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs := os.Getenv("HOME") + "/Documents"
	a.remover = func(ctx context.Context, req apply.Request, code string) (apply.Removal, error) {
		if err := os.WriteFile(docs+"/tapes/sub/y", []byte("changed"), 0o600); err != nil {
			t.Error(err)
		}
		return apply.Remove(ctx, req, code)
	}
	a.press("a", "M", "enter", "y")
	a.shows("Copied and checked 2 folders", "Originals removed:\n", "This run removed 2 files with 101 MiB.", "Not finished:\n",
		"/Documents/tapes/sub/y\": it has another size than when it w", "Problem: the removal isn't finished for 1 folder", useD)
	gone(t, docs+"/old")
	if body, err := os.ReadFile(docs + "/tapes/sub/y"); err != nil || string(body) != "changed" {
		t.Errorf("the original has %q, %v", body, err)
	}
	if st, err := os.Stat(docs + "/tapes/x"); err != nil || st.Size() != 101<<20 {
		t.Errorf("the other original: %v", err)
	}
	wantCopy(t, target+"/diskmap-test/old", 101<<20)
	wantCopy(t, target+"/diskmap-test/tapes", 101<<20)
	wantStates(t, dataDir, map[string]record.State{"old": record.Done, "tapes": record.Verified})
}

// D goes on after Esc stopped the removal between two folders.
func TestMoveMode_RealEscWhileRemoving(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs, reached, resume := os.Getenv("HOME")+"/Documents", make(chan struct{}, 1), make(chan struct{})
	first := ""
	a.remover = func(ctx context.Context, req apply.Request, code string) (apply.Removal, error) {
		pauses(&req, func(p apply.Progress) bool { first = filepath.Base(p.Entry.Source); return p.Phase == apply.Removed }, reached, resume)
		return apply.Remove(ctx, req, code)
	}
	a.press("a", "M", "enter")
	next := a.send(key("y"))
	receive(t, reached)
	next = a.send(next())
	a.press("esc")
	a.shows("Stopping safely… What was removed stays removed. The other originals stay.")
	stopped := first
	close(resume)
	a.settle(next)
	second := map[string]string{"old": "tapes", "tapes": "old"}[stopped]
	a.shows("Copied and checked 2 folders", "This run removed 2 files with 101 MiB.", "Not finished:\n", "Problem: stopped before the removal was finished: context canceled", useD)
	gone(t, docs+"/"+stopped)
	wantCopy(t, docs+"/"+second, 101<<20)
	wantStates(t, dataDir, map[string]record.State{stopped: record.Done, second: record.Verified})

	a.remover = apply.Remove
	a.press("esc", "D")
	a.shows("Press y to delete these originals.")
	a.press("y")
	a.shows("This run removed 2 files with 101 MiB.")
	a.hides("Problem: ")
	for _, name := range []string{"old", "tapes"} {
		gone(t, docs+"/"+name)
		wantCopy(t, target+"/diskmap-test/"+name, 101<<20)
	}
	wantStates(t, dataDir, map[string]record.State{"old": record.Done, "tapes": record.Done})
}

// One folder is at its target in full, and something else has the name of the other one there.
func TestMoveMode_RealAdoptedAndKeptBeside(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs, there := os.Getenv("HOME")+"/Documents", target+"/diskmap-test"
	same := transferSameVolume
	t.Cleanup(func() { transferSameVolume = same })
	transferSameVolume = func(uint64, uint64) bool { return false }
	volume := a.volume
	a.volume = func(root string) (mount.Volume, error) {
		v, err := volume(root)
		v.Local = true
		return v, err
	}
	sparse(t, there+"/old/other", 5, 900)
	sparse(t, there+"/tapes/x", 101<<20, 800)
	sparse(t, there+"/tapes/sub/y", 3<<10, 800)
	for _, name := range []string{"/x", "/sub/y", "/sub", ""} {
		st, err := os.Stat(docs + "/tapes" + name)
		if err == nil {
			err = os.Chtimes(there+"/tapes"+name, st.ModTime(), st.ModTime())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	conf := os.Getenv("DISKMAP_CONFIG")
	body, err := os.ReadFile(conf)
	if err := errors.Join(err, os.WriteFile(conf, append(body, "[destinations.nas.taken]\n\"~/Documents\" = \"keep-both\"\n"...), 0o600)); err != nil {
		t.Fatal(err)
	}
	a.settle(a.loadPreview(map[string]bool{}))
	a.press("s", "a", "M", "enter")
	a.shows(willMove, "What is already there is compared instead of copied", "so this is kept beside it.", "Already at the destination, not verified: 1 folder")
	a.press("y")
	a.shows("Copied and checked 1 folder with 101 MiB.", "Read and recorded 1 folder with 101 MiB, not copied.", apply.Adopted, "This run removed 4 files with 202 MiB.")
	a.hides("Problem: ")
	beside, err := filepath.Glob(there + "/old (diskmap *)")
	if err != nil || len(beside) != 1 {
		t.Fatalf("beside it: %q, %v", beside, err)
	}
	wantCopy(t, beside[0], 101<<20)
	wantCopy(t, there+"/tapes", 101<<20)
	if other, err := os.ReadFile(there + "/old/other"); err != nil || len(other) != 5 {
		t.Errorf("what was there has %d bytes, %v", len(other), err)
	}
	gone(t, docs+"/old")
	gone(t, docs+"/tapes")
	wantStates(t, dataDir, map[string]record.State{"old": record.Done, "tapes": record.Done})
}

func TestMoveMode_Fits(t *testing.T) {
	a, copies, removals, after := setupMove(t)
	fits := func(what string) {
		t.Helper()
		for _, width := range []int{80, 40} {
			a.send(tea.WindowSizeMsg{Width: width, Height: 24})
			for _, line := range a.layout().body { // the status and the hints may be cut off
				if ansi.StringWidth(line) > width {
					t.Errorf("%s, %d columns: too wide: %q", what, width, line)
				}
			}
			wants := []string{modeOn}
			if what == "check" {
				wants = []string{modeLine, "y move  c copy  D delete", "q quit"}
			}
			a.shows(wants...)
		}
	}
	fits("check")
	next := a.startMoving(copies)
	copies.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: apply.Reading})
	next = a.send(next())
	fits("copying")
	a.press("q")
	fits("quit question")
	a.press("esc")
	a.run.progress.home, a.run.progress.stage = "", rechecking
	fits("checking")
	a.press("1")
	fits("checking, on another page")
	a.shows("Move: checking again. 3 shows details.")
	a.press("3")
	removals.res, removals.err = partlyRemoved()
	after.Notes = nil
	close(copies.resume)
	close(removals.resume)
	a.settle(next)
	fits("result")
}

func TestMoveMode_At80Columns(t *testing.T) {
	a, copies, removals, after := setupMove(t)
	res, _ := everything(os.Getenv("HOME"))
	res.Interrupted, res.Notes = nil, nil
	checked := *after
	checked.Notes = nil
	a.checker = fake(res, nil)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 28})
	a.press("r")
	path := a.applying.check.path
	a.applying.check.path = "/data/plans/a.json"
	page := func(want string) {
		t.Helper()
		_, got, _ := strings.Cut(a.text(), "No scan open\n")
		if got != want {
			t.Errorf("shows\n%s\nwant\n%s", got, want)
		}
	}
	page(`Move mode: y copies what is in this plan, verifies the copies, and then
deletes the originals, without asking again. It also deletes the originals of
3 folders copied earlier with this plan.
If the copy or the check after it has a problem or a new warning, or you press
Esc before the removal begins, all originals stay. If the removal stops or
can't finish a folder, D goes on with what is left. M switches this off.

Saved plan /data/plans/a.json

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

Move mode on: y deletes originals.
esc back  y move  c copy  D delete originals  r check again  ? help  q quit`)

	a.applying.check.path = path
	a.checker = fake(checked, nil)
	next := a.startMoving(copies)
	removals.res, _ = partlyRemoved()
	removals.res.Before, removals.res.Left = nil, nil
	close(copies.resume)
	close(removals.resume)
	a.settle(next)
	a.run.path = "/data/plans/a.json"
	a.applying.check.removals = a.applying.check.removals[:3]
	a.applying.check.removalCode = ""
	page(`Saved plan /data/plans/a.json

Copied and checked 1 folder with 4.0 MiB.

Originals removed:
     4.0 MiB  ~/Documents/tapes
              to /mnt/archive/tapes
              Removed 3 files with 4.0 MiB.

This run removed 3 files with 4.0 MiB.

The plan was checked again after that:

Recorded as copied. A removal deletes the originals that still match their
copy:
     5.0 MiB  ~/Documents/there
              to /mnt/archive/there
` + strings.Repeat("\n", 7) + `Move mode is on.
esc back  ↑↓ scroll  r check again  ? help  q quit`)
}

func TestMoveMode_HelpNamesTheKeys(t *testing.T) {
	_, section, _ := strings.Cut(helpText, "\nSaved plans\n")
	section, _, _ = strings.Cut(section, "\nMoved folders\n")
	for _, want := range []string{"\n  M                    switch move mode on or off, on the list or on a checked plan.",
		"\n  y                    in move mode, on a checked plan: copy, verify, then delete the originals, without asking again"} {
		if !strings.Contains(section, want) {
			t.Errorf("no %q in\n%s", want, section)
		}
	}
	a, _ := setupApply(t, "a.json")
	a.shows("M move mode")
}
