package tui

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
)

// walked writes the index of a scan of /r. It has files with a size in GiB, and folders that end in
// "/" and couldn't be read. Folders get their IDs in the order of their names.
func walked(t *testing.T, dataDir string, end int64, items map[string]int64) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	w, err := index.Create(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{"/r": 1}
	err = w.AddDir(index.Dir{ID: 1, Name: "/r"})
	var folder func(path string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			parent := folder(filepath.Dir(path))
			ids[path] = int64(len(ids) + 1)
			err = errors.Join(err, w.AddDir(index.Dir{ID: ids[path], Parent: parent, Name: filepath.Base(path)}))
		}
		return ids[path]
	}
	for _, path := range slices.Sorted(maps.Keys(items)) {
		if dir, ok := strings.CutSuffix(path, "/"); ok {
			err = errors.Join(err, w.AddSkip(folder(dir), index.Unreadable))
		} else {
			err = errors.Join(err, w.AddFile(index.File{Dir: folder(filepath.Dir(path)), Name: filepath.Base(path), Allocated: items[path] << 30}))
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/r"}, FinishedAt: end, Scope: &index.Scope{OneFilesystem: true}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

// setupCompare has two scans whose folders have different IDs. The new one is open.
func setupCompare(t *testing.T) (a *app, dataDir, before, after string) {
	t.Helper()
	a, dataDir = setup(t)
	before = walked(t, dataDir, scanEnd, map[string]int64{"/r/docs/a": 5, "/r/gone/x": 20, "/r/gone/deep/y": 1, "/r/locked/x": 9, "/r/same/z": 1, "/r/tmp/x": 3})
	after = walked(t, dataDir, scanEnd+60, map[string]int64{"/r/added/n": 40, "/r/added/more/n": 2, "/r/bigger/n": 1, "/r/docs/a": 7, "/r/locked/": 0, "/r/same/z": 1, "/r/tmp/x": 1})
	a.settle(a.Init())
	a.press("4", "g")
	return a, dataDir, before, after
}

// setupCompared shows the comparison of these scans.
func setupCompared(t *testing.T) (a *app, dataDir, before, after string) {
	t.Helper()
	a, dataDir, before, after = setupCompare(t)
	a.press("c", "down", "c")
	a.shows("Overall change")
	return a, dataDir, before, after
}

func TestCompare_Marking(t *testing.T) {
	a, dataDir, before, _ := setupCompare(t)
	a.shows("c compare")
	a.press("down", "c")
	if row := a.selectedRow(); !strings.Contains(row, "(marked)") {
		t.Errorf("selected %q", row)
	}
	a.shows("here it unmarks")
	a.press("up")
	a.shows("c compare with the marked scan")
	a.press("down", "c")
	a.hides("(marked)")
	if a.mark != nil || a.comparison != nil {
		t.Error("c on the marked scan did not only unmark it")
	}

	a.press("c", "r")
	a.shows("(marked)")
	if err := os.Remove(before); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.shows("no longer marked")
	a.hides("(marked)")

	junk := filepath.Join(dataDir, "index-20000101-000000.000.db")
	if err := os.WriteFile(junk, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.press("r", "end", "c")
	a.shows("This scan can't be compared: ")
	if a.mark != nil {
		t.Error("marked a scan that can't be read")
	}
}

func TestCompare_MarkedScanReplaced(t *testing.T) {
	a, _, before, _ := setupCompare(t)
	other := walked(t, t.TempDir(), scanEnd+999, nil)
	a.press("down", "c")
	overwrite(t, before, other)
	a.press("up", "c")
	a.shows("Problem: ", filepath.Base(before), "deleted or replaced", "Press r to compare what is there now")
	a.press("esc")
	a.shows("(marked)")
	a.press("r")
	a.shows("no longer marked")
	a.hides("(marked)")
}

func TestCompare_SameTotalsAsTheCLI(t *testing.T) {
	a, _, before, after := setupCompared(t)
	want, err := diff.Open(t.Context(), before, after)
	if err != nil {
		t.Fatal(err)
	}
	a.send(tea.WindowSizeMsg{Width: 400, Height: 90})
	a.shows(want.States()...)
	a.shows(want.Roots[0].Line("/"), diff.Note, "Old scan: "+filepath.Base(before), "New scan: "+filepath.Base(after), diff.About(want.Old), diff.About(want.New),
		"Old scan, missing: nothing, every folder was read", "New scan, missing: contents of 1 folder could not be read")
	last := 0
	for _, s := range diff.Sections {
		title := want.Title(s)
		if title == "" {
			continue
		}
		at := strings.Index(a.text(), title)
		if at < last {
			t.Errorf("%q is missing or in the wrong place:\n%s", title, a.text())
		}
		last = at
		rows, err := want.Page(s, 0, firstRows)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			a.shows(row.Line("/"))
		}
	}
	a.seekRow("/r/locked")
	a.shows("9.0 GiB in the old index and 0 B in the new one.", "New index: could not be read in full.")
	a.seekRow("/r/docs")
	a.shows("/r/docs (only the files directly in it)", "5.0 GiB before, 7.0 GiB now.")
	for _, bad := range []string{" moved", "Warning", "freed"} {
		a.hides(bad)
	}
}

func TestCompare_WarningsAndRoots(t *testing.T) {
	a, dataDir := setup(t)
	export := func(end int, roots string) string { return fmt.Sprintf(`[1,2,{"timestamp":%d},%s]`, end, roots) }
	before := add(t, dataDir, export(scanEnd, gduFolder("/mnt/r", gduFile("x", 1, 1)))).Path
	after := walkedAt(t, dataDir, scanEnd+60, "/mnt/r", "/other")
	a.settle(a.Init())
	a.press("4", "g", "c", "down", "c")
	a.send(tea.WindowSizeMsg{Width: 400, Height: 90})
	want, err := diff.Open(t.Context(), before, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Warnings) < 2 {
		t.Fatalf("warnings %v", want.Warnings)
	}
	for _, w := range want.Warnings {
		a.shows("Warning: " + diff.Explain(w))
	}
	a.shows("Not compared, only in the new index: /other", "Old scan, excluded: not recorded in this index", "New scan, excluded: nothing")
	a.press("x")
	a.shows("Warning: "+diff.Explain(diff.Reversed), "Not compared, only in the old index: /other")
}

// walkedAt writes the index of a scan of empty roots.
func walkedAt(t *testing.T, dataDir string, end int64, roots ...string) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	w, err := index.Create(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for i, root := range roots {
		if err := w.AddDir(index.Dir{ID: int64(i + 1), Name: root}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: roots, FinishedAt: end, Scope: &index.Scope{}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

// The scan that ended first is the old side, whatever its name says and whichever was marked.
func TestCompare_OrderAndSwap(t *testing.T) {
	for name, tc := range map[string]struct {
		ends []int64 // in the order of the names
		old  int     // position in ends
	}{
		"one after the other": {[]int64{scanEnd, scanEnd + 60}, 0},
		"overlapping":         {[]int64{scanEnd + 60, scanEnd}, 1},
		"the same second":     {[]int64{scanEnd, scanEnd}, 0},
		"no times":            {[]int64{0, 0}, 0},
	} {
		for _, keys := range [][]string{{"g", "c", "down", "c"}, {"end", "c", "up", "c"}} {
			t.Run(fmt.Sprint(name, keys[0]), func(t *testing.T) {
				a, dataDir := setup(t)
				paths := []string{walked(t, dataDir, tc.ends[0], map[string]int64{"/r/a/x": 1}), walked(t, dataDir, tc.ends[1], map[string]int64{"/r/a/x": 1, "/r/b/x": 2})}
				a.settle(a.Init())
				a.press("4")
				a.press(keys...)
				if a.comparison.old.Path != paths[tc.old] || a.comparison.new.Path != paths[1-tc.old] {
					t.Fatalf("compared %s with %s", a.comparison.old.Path, a.comparison.new.Path)
				}
				signs := []string{"+2.0 GiB  added    /r/b", "-2.0 GiB  removed  /r/b"}
				a.shows(signs[tc.old])
				a.press("x")
				a.shows(signs[1-tc.old])
				a.hides(signs[tc.old])
				if a.comparison.old.Path != paths[1-tc.old] {
					t.Error("the sides are not swapped")
				}
			})
		}
	}
}

func TestCompare_LoadsMoreRows(t *testing.T) {
	a, dataDir := setup(t)
	items := map[string]int64{"/r/x": 1}
	walked(t, dataDir, scanEnd, items)
	for i := range firstRows + pageSize + 5 {
		items[fmt.Sprintf("/r/new-%03d/x", i)] = int64(i + 1)
	}
	walked(t, dataDir, scanEnd+60, items)
	a.settle(a.Init())
	a.press("4", "g", "c", "down", "c")
	rows := func() int { return len(a.comparison.rows[diff.Growth]) }
	if rows() != firstRows {
		t.Fatalf("%d rows", rows())
	}
	a.seekRow("and 205 more, +")
	a.press("enter")
	if rows() != firstRows+pageSize || !strings.Contains(a.selectedRow(), "new-204") {
		t.Errorf("%d rows, selected %q", rows(), a.selectedRow())
	}
	a.press("end")
	a.press("enter")
	if rows() != firstRows+pageSize+5 || !strings.Contains(a.selectedRow(), "new-004") {
		t.Errorf("%d rows, selected %q", rows(), a.selectedRow())
	}
	a.hides("Enter loads more")
}

func TestCompare_EnterShowsTheFolderInItsScan(t *testing.T) {
	a, _, before, after := setupCompared(t)
	for _, tc := range []struct {
		row, scan string
		switches  bool
		open      bool
	}{
		{"/r/added", after, false, false},
		{"/r/gone", before, true, false},
		{"/r/tmp", after, true, true},
		{"/r/bigger", after, false, false},
		{"/r/locked", after, false, false},
	} {
		a.seekRow(tc.row)
		row := a.selectedRow()
		a.press("enter")
		if a.page != browsePage || a.open.path != tc.scan || a.open.sel.path() != tc.row || a.open.sel.open != tc.open {
			t.Fatalf("%s: page %d, selected %s in %s", tc.row, a.page, a.open.sel.path(), a.open.path)
		}
		a.shows("esc comparison")
		if says := strings.Contains(a.notice, "Browse has another scan open now: 2023-11-1") && strings.Contains(a.notice, filepath.Base(tc.scan)); says != tc.switches {
			t.Errorf("%s: notice %q", tc.row, a.notice)
		}
		a.press("esc")
		if a.page != historyPage || a.selectedRow() != row {
			t.Errorf("back on page %d at %q, want %q", a.page, a.selectedRow(), row)
		}
	}
	a.press("x")
	a.seekRow("/r/gone") // is added now, so it is in the new scan, which has the same path as before
	a.press("enter")
	if a.open.path != before || a.open.sel.path() != "/r/gone" {
		t.Errorf("selected %s in %s", a.open.sel.path(), a.open.path)
	}
	a.press("esc", "esc")
	if a.comparison != nil || a.page != historyPage || a.cursor != 1 {
		t.Errorf("page %d, cursor %d", a.page, a.cursor)
	}
	a.shows("(marked)", filepath.Base(before))
}

func TestCompare_LateRepliesAreIgnored(t *testing.T) {
	a, _, before, _ := setupCompare(t)
	a.press("c", "down")
	first := a.send(key("c"))
	a.shows("Reading and comparing both scans")
	late := first() // finished, but the reply isn't handled yet
	second := a.send(key("x"))
	a.settle(a.send(late))
	a.shows("Reading and comparing both scans")
	if a.comparison.new.Path != before {
		t.Error("the sides are not swapped")
	}
	a.press("esc")
	if msg := second().(comparedMsg); !errors.Is(msg.err, context.Canceled) {
		t.Errorf("err = %v", msg.err)
	} else {
		a.settle(a.send(msg))
	}
	if a.comparison != nil {
		t.Error("a late reply brought the comparison back")
	}
	a.shows("(marked)")
	a.press("c")
	a.shows("Overall change")
}

// Leaving the comparison also stops opening a scan for one of its folders.
func TestCompare_LeavingStopsTheWayToBrowse(t *testing.T) {
	for _, leave := range []string{"esc", "x"} {
		a, _, _, after := setupCompared(t)
		a.seekRow("/r/gone")
		opening := a.send(key("enter"))
		a.shows("Opening the scan")
		a.settle(a.refresh()) // must leave the request alone
		a.press(leave)
		msg := opening().(openedMsg)
		a.settle(a.send(msg))
		if a.page != historyPage || a.open.path != after || a.pending != "" {
			t.Errorf("%s: page %d, open %s, pending %q", leave, a.page, a.open.path, a.pending)
		}
		if _, err := msg.reader.Children(t.Context(), 0, index.BySize, 0, 1); err == nil {
			t.Error("the unused reader is still open")
		}
	}
}

// A scan that was still being opened from the list must not hide the comparison.
func TestCompare_StaysWhenAnEarlierOpenEnds(t *testing.T) {
	a, _, before, _ := setupCompare(t)
	a.press("down")
	opening := a.send(key("enter"))
	a.press("c", "up", "c")
	a.settle(opening)
	if a.page != historyPage || a.open.path != before {
		t.Errorf("page %d, open %s", a.page, a.open.path)
	}
	a.shows("Overall change")
}

func TestCompare_StaysOnOtherPagesAndAfterANewScan(t *testing.T) {
	a, dataDir, _, _ := setupCompared(t)
	a.seekRow("/r/gone")
	row, result := a.selectedRow(), a.comparison.result
	a.press("1", "2", "4")
	time.Sleep(2 * time.Millisecond)
	a.plan(first)
	a.press("y")
	a.shows("Import finished")
	a.press("4")
	if a.comparison.result != result || a.selectedRow() != row || len(a.scans) != 3 {
		t.Errorf("selected %q, want %q", a.selectedRow(), row)
	}
	a.press("enter")
	if a.open.sel.path() != "/r/gone" || a.open.path == current(t, dataDir) {
		t.Errorf("selected %s in %s", a.open.sel.path(), a.open.path)
	}
}

func TestRun_WaitsUntilTheComparisonEnds(t *testing.T) {
	a, _, _, _ := setupCompare(t)
	a.press("c", "down")
	compare := a.send(key("c"))
	v := a.comparison
	v.reading.Lock() // as the command does while it reads
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	select {
	case <-done:
		t.Error("ended while the indexes were open")
	case <-time.After(100 * time.Millisecond):
	}
	v.reading.Unlock()
	if !t.Failed() {
		<-done
	}
	// A command that only starts now must not open them again.
	if msg := compare().(comparedMsg); !errors.Is(msg.err, context.Canceled) {
		t.Errorf("err = %v", msg.err)
	}
}

func TestCompare_ReplacedBeforeDrillDown(t *testing.T) {
	ways := maps.Clone(replaceBy)
	ways["another scan in the same file"] = rewrite
	for name, replace := range ways {
		t.Run(name+", swapped at once", func(t *testing.T) {
			a, _, before, _ := setupCompared(t)
			a.shows("+13 GiB  39 GiB before, 52 GiB now")
			replace(t, before, walked(t, t.TempDir(), scanEnd+500, map[string]int64{"/r/different/file": 99}))
			a.press("x")
			a.shows("-13 GiB  52 GiB before, 39 GiB now", "added    /r/gone")
			a.hides("/r/different")
		})
		t.Run(name, func(t *testing.T) {
			a, _, before, after := setupCompared(t)
			other := walked(t, t.TempDir(), scanEnd+5, map[string]int64{"/r/a/x": 1, "/r/b/x": 1, "/r/c/x": 1, "/r/d/x": 1})
			a.seekRow("/r/gone")
			replace(t, before, other)
			a.press("enter")
			a.shows("The scan that was compared is no longer at its path", "Press r to compare again", "Overall change", "removed  /r/gone")
			if a.page != historyPage || a.open.path != after || a.pending != "" {
				t.Errorf("page %d, open %s", a.page, a.open.path)
			}
			a.press("x")
			a.shows("-13 GiB  52 GiB before, 39 GiB now", "added    /r/gone")
			a.seekRow("/r/gone")
			a.press("enter")
			a.shows("The scan that was compared is no longer at its path")
			a.press("x", "r")
			if strings.HasPrefix(name, "another ") {
				a.shows("/r/d", "Overall change")
				a.hides("/r/gone")
			} else {
				a.shows("Problem: ", "Press r to try again, or esc for the list of scans.")
			}
			a.press("esc")
			if len(a.scans) == 0 || a.comparison != nil {
				t.Error("History is not usable")
			}
			a.shows("(latest) (open)")
		})
	}
}

// Browse still has the file that was compared, so its folders are the right ones. Once it has
// followed the replacement, they aren't.
func TestCompare_OpenScanReplaced(t *testing.T) {
	a, _, _, after := setupCompared(t)
	overwrite(t, after, walked(t, t.TempDir(), scanEnd+5, map[string]int64{"/r/a/x": 1, "/r/b/x": 1}))
	a.seekRow("/r/bigger")
	a.press("enter")
	if a.page != browsePage || a.open.sel.path() != "/r/bigger" {
		t.Fatalf("page %d, selected %s", a.page, a.open.sel.path())
	}
	a.press("r", "esc")
	if a.open.summary.FinishedAt.Unix() != scanEnd+5 {
		t.Fatal("Browse has the old file")
	}
	a.press("enter")
	a.shows("The scan that was compared is no longer at its path")
	if a.page != historyPage {
		t.Errorf("on page %d", a.page)
	}
}

func TestCompare_Refuses(t *testing.T) {
	a, dataDir, before, _ := setupCompare(t)
	if err := os.Link(before, filepath.Join(dataDir, "index-20000101-000000.000.db")); err != nil {
		t.Fatal(err)
	}
	a.press("r", "end", "c", "up", "c")
	a.shows("Problem: both are the same index")
	a.press("esc", "end", "c", "g", "c", "down")
	if err := os.Remove(before); err != nil {
		t.Fatal(err)
	}
	a.press("c")
	a.shows("Problem: ", "no such file")
	a.press("esc", "g", "enter")
	if a.page != browsePage {
		t.Errorf("on page %d", a.page)
	}
}

func TestCompare_EveryLineCanBeReached(t *testing.T) {
	a, _, _, _ := setupCompared(t)
	for _, size := range [][2]int{{80, 24}, {80, 12}, {40, 16}, {30, 8}} {
		a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for _, notice := range []string{"", strings.Repeat("notice ", 40)} {
			a.press("g")
			seen := ""
			for range 200 {
				a.notice = notice
				seen += a.text() + "\n"
				a.press("down")
			}
			body, _, _ := a.compareLines()
			for _, line := range body {
				if line := strings.TrimLeft(ansi.Truncate(ansi.Strip(line), size[0], "…"), "> "); !strings.Contains(seen, line) {
					t.Errorf("%v: %q never shows", size, line)
				}
			}
		}
		a.notice = ""
		a.press("end")
		last := a.comparison.at
		if last.section != diff.Unresolved {
			t.Errorf("%v: end went to %v", size, last)
		}
	}
	// The reasons of an unknown row fit no small screen at once, but scrolling shows them.
	seen := a.text()
	for range 20 {
		a.press("down")
		seen += a.text()
	}
	for _, want := range []string{"New index: could", "in full."} {
		if !strings.Contains(seen, want) {
			t.Errorf("%q never shows", want)
		}
	}
}

// A scan that opens slowly must not take the place of a row that was shown since.
func TestReveal_StopsAnEarlierOpening(t *testing.T) {
	t.Run("a comparison row, after opening the latest scan", func(t *testing.T) {
		a, _, before, _ := setupCompared(t)
		a.seekRow("/r/gone")
		a.press("enter", "esc", "1")
		late := a.send(key("o"))
		a.press("4")
		a.seekRow("/r/gone")
		a.press("enter")
		a.settle(late)
		if a.open.path != before || a.open.sel.path() != "/r/gone" || a.page != browsePage {
			t.Errorf("page %d, open %s, selected %s", a.page, a.open.path, a.open.sel.path())
		}
	})
	t.Run("a comparison row, after opening the old scan", func(t *testing.T) {
		a, _, _, after := setupCompare(t)
		a.press("down")
		late := a.send(key("enter"))
		a.press("c", "up", "c")
		a.seekRow("/r/added")
		a.press("enter")
		a.settle(late)
		if a.open.path != after || a.open.sel.path() != "/r/added" || a.pending != "" {
			t.Errorf("open %s, selected %s", a.open.path, a.open.sel.path())
		}
	})
	t.Run("a report row, after a comparison row", func(t *testing.T) {
		a, dataDir := setup(t)
		add(t, dataDir, homeExport(gduFolder("gone", gduFile("x", 5, 1))))
		latest := add(t, dataDir, strings.Replace(sample(), fmt.Sprint(scanEnd), fmt.Sprint(scanEnd+60), 1)).Path
		classified(t, latest)
		a.settle(a.Init())
		a.press("4", "g", "c", "down", "c")
		a.seekRow("gone")
		late := a.send(key("enter"))
		if a.target == nil {
			t.Fatal("the old scan is not being opened")
		}
		a.press("3")
		a.seekRow("old-shop")
		a.press("enter")
		a.settle(late)
		if a.open.path != latest || a.page != browsePage || a.back != reportsPage || a.target != nil {
			t.Errorf("page %d, back %d, open %s", a.page, a.back, a.open.path)
		}
	})
	// This reads the open scan again, so it can finish.
	t.Run("not the open scan itself", func(t *testing.T) {
		a, _, _, after := setupCompared(t)
		overwrite(t, after, walked(t, t.TempDir(), scanEnd+5, nil))
		late := a.openScan(after)
		a.seekRow("/r/bigger")
		a.press("enter")
		a.settle(late)
		a.shows("Another scan has replaced the open one")
	})
}

func TestHistory_MarkFitsASmallScreen(t *testing.T) {
	a, _, _, _ := setupCompare(t)
	a.send(tea.WindowSizeMsg{Width: 30, Height: 8})
	a.press("c")
	a.shows(">*")
	a.press("down")
	a.shows(" *20")
}

func TestCompare_MarkedScanOverwritten(t *testing.T) {
	a, _, before, _ := setupCompare(t)
	a.press("down", "c", "up")
	rewrite(t, before, walked(t, t.TempDir(), scanEnd, map[string]int64{"/r/different/file": 99}))
	a.press("c")
	a.shows("Problem: ", "deleted or replaced", "Press r to compare what is there now")
}

// older makes an index look like one from before scans had IDs.
func older(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("ALTER TABLE scans DROP COLUMN scan_id; PRAGMA user_version=3")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	return path
}

// Two older scans can have the same summary and file time, but the folder's path tells them apart.
func TestCompare_LookalikeScanLeadsToNoOtherFolder(t *testing.T) {
	keep := func(_ *testing.T, path string) string { return path }
	const gone = "The scan that was compared is no longer at its path"
	for name, tc := range map[string]struct {
		version  func(*testing.T, string) string
		sameTime bool
		want     string
	}{
		"another time":                  {keep, false, gone},
		"the same time":                 {keep, true, gone},
		"older ones, another time":      {older, false, gone},
		"older ones with the same time": {older, true, "Another program has changed this scan"},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir := setup(t)
			old := tc.version(t, walked(t, dataDir, scanEnd, map[string]int64{"/r/original/file": 9}))
			walked(t, dataDir, scanEnd+60, map[string]int64{"/r/new/file": 1})
			a.settle(a.Init())
			a.press("4", "g", "c", "down", "c")
			a.seekRow("/r/original")
			st, err := os.Stat(old)
			if err != nil {
				t.Fatal(err)
			}
			rewrite(t, old, tc.version(t, walked(t, t.TempDir(), scanEnd, map[string]int64{"/r/different/file": 9})))
			if tc.sameTime {
				if err := os.Chtimes(old, time.Time{}, st.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			a.press("enter")
			a.shows(tc.want)
			if a.open.sel != nil && a.open.sel.path() == "/r/different" {
				t.Error("selected another folder")
			}
		})
	}
}

// rewrite puts another index into the same file.
func rewrite(t *testing.T, path, other string) {
	t.Helper()
	data, err := os.ReadFile(other)
	if err := errors.Join(err, os.WriteFile(path, data, 0o600)); err != nil {
		t.Fatal(err)
	}
}

func TestHistory_LabelsAScanOfADestination(t *testing.T) {
	a, data, _, after := setupCompare(t)
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddDir(index.Dir{ID: 1, Name: "/mnt/archive"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/mnt/archive"}, FinishedAt: scanEnd + 120, Destination: "nas\x1b"}); err != nil {
		t.Fatal(err)
	}
	a.press("r", "g")
	if row := a.selectedRow(); !strings.HasSuffix(row, ` (destination nas\x1b)`) || a.latest().Path != after {
		t.Errorf("selected %q, latest %s", row, a.latest().Path)
	}
	a.press("enter")
	a.shows("/mnt/archive")
	a.press("1")
	a.shows(`Selected scan (destination nas\x1b)`, "Press o to open it.")
	a.press("3")
	a.shows("Problem: ", "holds no internal files")
}
