package tui

import (
	"context"
	"maps"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/apply"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

const (
	modeLine = "Move mode on. M on saved plans ends it."
	wouldDo  = "Move mode: y would copy what is in this plan, verify the copies, and then delete the originals."
	notYet   = "y does nothing yet. The move itself comes with the next change."
)

func TestMoveMode_LineOnEveryPage(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	res, volume := everything(os.Getenv("HOME"))
	a.checker, a.volume = fake(res, nil), volume
	if a.moveMode || newModel().moveMode {
		t.Fatal("on at start")
	}
	a.hides(modeLine)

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
				if strings.Contains(a.text(), modeLine) != on || strings.Contains(a.View().Content, bold.Render(modeLine)) != on {
					t.Errorf("%s at %v: the mode is %v, but shows\n%s", name, size, on, a.text())
				}
			}
		}
	}
}

func TestMoveMode_SwitchesOnACheck(t *testing.T) {
	a, _, _ := setupCopy(t)
	before := a.text()
	a.press("M")
	a.shows(wouldDo, notYet, modeLine)
	a.press("M")
	if a.text() != before {
		t.Errorf("shows\n%s\nwant\n%s", a.text(), before)
	}
}

func TestMoveMode_SaysWhatYWouldDo(t *testing.T) {
	const earlier, there = "It would also delete the originals of ", "What is already there would be compared instead of copied"
	const nothing, useD = "there is nothing here that y could move", "D deletes the originals of what was copied earlier, once you confirm it."
	for name, tc := range map[string]struct {
		change       func(res *apply.Checked)
		wants, hides []string
	}{
		"none copied earlier": {func(res *apply.Checked) { res.Removable, res.RemovalCode = nil, "" }, []string{wouldDo, notYet}, []string{earlier, there, nothing}},
		"originals gone":      {func(res *apply.Checked) { res.Removable, res.RemovalCode = res.Removable[:1], "" }, []string{wouldDo, notYet}, []string{earlier}},
		"one copied earlier": {func(res *apply.Checked) { res.Removable = res.Removable[3:] },
			[]string{wouldDo, earlier + "1 folder copied earlier with this plan.", notYet}, nil},
		"some copied earlier": {func(*apply.Checked) {}, []string{wouldDo, earlier + "3 folders copied earlier with this plan.", notYet}, nil},
		"already there": {func(res *apply.Checked) { res.Plan.Seen = []moves.Entry{entry("album")} },
			[]string{wouldDo, there + ", and its originals deleted too.", notYet}, nil},
		"all copied":  {func(res *apply.Checked) { res.Before = res.Removable[:2] }, []string{nothing, useD}, []string{wouldDo}},
		"all is done": {func(res *apply.Checked) { res.Before, res.RemovalCode = make([]record.Move, 2), "" }, []string{nothing}, []string{wouldDo, useD}},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, _ := setupCopy(t)
			res, _ := everything(os.Getenv("HOME"))
			tc.change(&res)
			a.checker = fake(res, nil)
			a.press("r", "M")
			a.shows(tc.wants...)
			for _, unwanted := range tc.hides {
				a.hides(unwanted)
			}
		})
	}
}

// With the real check, so that only y itself keeps the made-up folders as they are.
func TestMoveMode_YStartsNothing(t *testing.T) {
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
	a.press("a", "M", "y", "enter")
	a.shows(wouldDo, notYet, "Press c to copy")
	screen := a.text()
	for _, k := range []string{"y", "enter", "y"} {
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

func TestMoveMode_OnlyYAfterCOrDStarts(t *testing.T) {
	for _, open := range []string{"c", "D"} {
		a, copies, _ := setupCopy(t)
		removals := newPausedRun[apply.Removal]()
		a.remover = removals.run
		close(copies.resume)
		close(removals.resume)
		calls, others := &copies.calls, &removals.calls
		if open == "D" {
			calls, others = others, calls
		}
		a.press("M")
		a.onlyYStarts(open, calls)
		if *others != 1 { // from the other key and then y
			t.Errorf("%s: %d other runs", open, *others)
		}
	}
}

func TestMoveMode_CopyAndRemovalStayTheSame(t *testing.T) {
	a, dataDir, target := setupReal(t, "old")
	docs := os.Getenv("HOME") + "/Documents"
	before := snapshot(t, docs)
	a.press("a", "enter", "M", "c")
	a.shows("Press y to copy what is in the plan", "The originals stay.")
	a.press("y")
	a.shows("Copied and checked 1 folder", apply.Untouched)
	if after := snapshot(t, docs); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	a.press("M") // nothing happens while a result is shown
	a.shows(modeLine)
	a.press("esc")
	a.shows("there is nothing here that y could move. D deletes")
	a.press("D")
	a.shows("Press y to delete these originals.")
	a.press("y")
	a.shows("Originals removed:")
	if _, err := os.Lstat(docs + "/old"); !os.IsNotExist(err) {
		t.Errorf("the original: %v", err)
	}
	if _, err := os.Lstat(target + "/diskmap-test/old/x"); err != nil {
		t.Error(err)
	}
	list, err := record.Read(dataDir, os.Getenv("DISKMAP_CONFIG"))
	if err != nil || len(list.Moves) != 1 || list.Moves[0].State != record.Done {
		t.Errorf("recorded %+v, %v", list.Moves, err)
	}
}

func TestMoveMode_Fits(t *testing.T) {
	a, _, _ := setupCopy(t)
	res, _ := everything(os.Getenv("HOME"))
	res.Plan.Seen = []moves.Entry{entry("album")}
	a.checker = fake(res, nil)
	a.press("r", "M")
	for _, width := range []int{80, 40} {
		a.send(tea.WindowSizeMsg{Width: width, Height: 24})
		l := a.layout()
		for _, line := range append(l.body, l.foot[:len(l.foot)-1]...) { // the hints may be cut off
			if ansi.StringWidth(line) > width {
				t.Errorf("%d columns: too wide: %q", width, line)
			}
		}
	}
}

func TestMoveMode_At80Columns(t *testing.T) {
	a, _, _ := setupCopy(t)
	res, _ := everything(os.Getenv("HOME"))
	res.Interrupted, res.Notes = nil, nil
	a.checker = fake(res, nil)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.press("r", "end", "M")
	a.applying.check.path = "/data/plans/a.json"
	_, page, _ := strings.Cut(a.text(), "No scan open\n")
	const want = `Move mode: y would copy what is in this plan, verify the copies, and then
delete the originals. It would also delete the originals of 3 folders copied
earlier with this plan.
y does nothing yet. The move itself comes with the next change.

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
Move mode on. M on saved plans ends it.
esc back  ↑↓ scroll  c copy  D delete originals  r check again  ? help  q quit`
	if page != want {
		t.Errorf("shows\n%s\nwant\n%s", page, want)
	}
}

func TestMoveMode_HelpNamesTheKeys(t *testing.T) {
	_, section, _ := strings.Cut(helpText, "\nSaved plans\n")
	section, _, _ = strings.Cut(section, "\nMoved folders\n")
	for _, want := range []string{"\n  M                    switch move mode on or off.", "\n  y                    in move mode, on a checked plan: does nothing yet."} {
		if !strings.Contains(section, want) {
			t.Errorf("no %q in\n%s", want, section)
		}
	}
	a, _ := setupApply(t, "a.json")
	a.shows("M move mode")
}
