package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
)

// setupFiles opens a scan with an old folder, and with old files next to new ones, and shows its
// report. Spotlight has a use of Music/d 120 days ago.
func setupFiles(t *testing.T, rules string) (a *app, path string) {
	t.Helper()
	a, _, _ = setupPlan(t, "Documents/old")
	a.lastUsed = usedLately
	planConfig(t, rules)
	home := os.Getenv("HOME")
	for name, days := range map[string]int{"Documents/a": 100, "Documents/b": 190, "Documents/c": 400, "Music/d": 500} {
		sparse(t, filepath.Join(home, name), 200<<20, days)
	}
	path = scanned(t, home)
	a.settle(a.openScan(path))
	a.press("3")
	return a, path
}

func usedLately(ctx context.Context, paths []string) ([]time.Time, error) {
	dates, err := longAgo(ctx, paths)
	for i, path := range paths {
		if filepath.Base(path) == "d" {
			dates[i] = time.Now().AddDate(0, 0, -120)
		}
	}
	return dates, err
}

func TestFiles_SaysTheSameAsTheCommand(t *testing.T) {
	names := map[int64]string{90: "abcd", 180: "bc", 200: "c", 365: "c"}
	for rules, ages := range map[string][]int64{
		"":                     {365, 90, 180, 365},
		"nas_after_days = 180": {180, 365, 90, 180},
		"nas_after_days = 200": {200, 365, 90, 180, 200},
	} {
		t.Run(rules, func(t *testing.T) {
			a, path := setupFiles(t, rules)
			a.send(tea.WindowSizeMsg{Width: 600, Height: 60})
			before := a.text()
			for i, days := range ages {
				a.press(map[bool]string{true: "f", false: "d"}[i == 0])
				cfg, err := config.Load()
				if err != nil {
					t.Fatal(err)
				}
				want, err := report.Open(t.Context(), report.Request{Path: path, Home: os.Getenv("HOME"), Rules: cfg.Rules, LastUsed: usedLately,
					Files: &report.FileSearch{Days: days, Destinations: cfg.Destinations}})
				if err != nil {
					t.Fatal(err)
				}
				rows, err := want.Page(t.Context(), report.LargeFiles, 0, firstRows)
				title, above, below := want.Text(report.LargeFiles)
				if err := errors.Join(err, want.Close()); err != nil {
					t.Fatal(err)
				}
				lines := append([]string{want.About(), report.FilesNote, title}, above...)
				got := ""
				for _, row := range rows {
					lines = append(lines, row.Age()+"  ", row.Place(os.Getenv("HOME")))
					got += filepath.Base(row.Path)
				}
				if got != names[days] {
					t.Fatalf("%d days: the command has %q", days, got)
				}
				screen := a.text()
				for _, line := range append(lines, below...) {
					_, rest, ok := strings.Cut(screen, line)
					if !ok {
						t.Fatalf("%d days: %q is missing or in the wrong place:\n%s", days, line, a.text())
					}
					screen = rest
				}
				if n := strings.Count(a.text(), " days old"); n != len(rows) {
					t.Errorf("%d days: %d rows, want %d", days, n, len(rows))
				}
				for _, row := range rows {
					a.seekRow(row.Place(os.Getenv("HOME")))
					a.shows(row.Explanation)
				}
			}
			a.hides("may be unused")
			a.press("esc")
			if a.text() != before {
				t.Errorf("the report changed:\n%s", a.text())
			}
		})
	}
}

func TestFiles_KeepsThePlaceInTheReport(t *testing.T) {
	a, _ := setupFiles(t, "")
	a.seekRow("Documents/old")
	row, before := a.selectedRow(), a.report
	for _, back := range []string{"f", "esc"} {
		a.shows("f large files")
		a.press("f")
		a.shows("Large old files: ", "esc report")
		a.press(back)
		if a.files != nil || a.page != reportsPage || a.selectedRow() != row || a.report != before {
			t.Errorf("%s: page %d, selected %q, want %q", back, a.page, a.selectedRow(), row)
		}
	}
	a.press("f", "d", "esc", "1", "3", "f")
	a.shows("not modified for more than 90 days. Check")
}

func TestFiles_EnterShowsTheFileInBrowse(t *testing.T) {
	a, _ := setupFiles(t, "")
	a.press("f", "d")
	list := a.files
	for _, file := range []string{"~/Documents/b", "~/Music/d"} {
		a.seekRow(file)
		row := a.selectedRow()
		a.press("enter")
		if a.page != browsePage || a.open.sel.path() != os.Getenv("HOME")+file[1:] || a.open.note || a.notice != "" {
			t.Fatalf("page %d, selected %s, notice %q", a.page, a.open.sel.path(), a.notice)
		}
		a.shows("esc large files")
		a.press("enter")
		if !a.open.inspect {
			t.Error("a second Enter doesn't show the details")
		}
		a.press("esc", "esc")
		if a.page != reportsPage || a.files != list || a.selectedRow() != row {
			t.Errorf("back on page %d at %q, want %q", a.page, a.selectedRow(), row)
		}
		a.press("tab", "3")
		if a.selectedRow() != row {
			t.Errorf("another page and back: at %q, want %q", a.selectedRow(), row)
		}
		a.press("p")
		a.shows("Documents/old", "s save")
		a.press("esc")
		if a.files != list || a.selectedRow() != row {
			t.Errorf("back from the plan at %q, want %q", a.selectedRow(), row)
		}
	}
}

// manyNewer has an old file that is on the second page of its folder, by size and by name.
func manyNewer() string {
	all := []string{gduFile("z-old.mov", 2, 500), gduFolder("z-old", gduFile("z-old.mov", 1, 1))}
	for i := range pageSize + 20 {
		all = append(all, gduFile(fmt.Sprintf("a-new-%04d", i), 3, 1))
	}
	return homeExport(gduFolder("Downloads", all...))
}

func TestFiles_EnterFindsAFileFarDown(t *testing.T) {
	a, _, path := setupReport(t, manyNewer)
	want := os.Getenv("HOME") + "/Downloads/z-old.mov"
	for _, order := range []index.Order{index.BySize, index.ByName} {
		for a.press("2"); a.open.by != order; {
			a.press("s")
		}
		a.press("3")
		if a.files == nil {
			a.press("f")
		}
		a.seekRow("~/Downloads/z-old.mov")
		row := a.selectedRow()
		a.press("enter")
		if sel := a.open.sel; sel.path() != want || sel.Dir != 0 || a.open.goal != nil || a.notice != "" || !strings.Contains(a.selectedRow(), "z-old.mov") {
			t.Fatalf("order %v: selected %q, notice %q", order, sel.path(), a.notice)
		}
		a.press("enter")
		if !a.open.inspect {
			t.Errorf("order %v: a second Enter doesn't show the details", order)
		}
		a.press("esc", "esc")
		if a.page != reportsPage || a.selectedRow() != row {
			t.Errorf("order %v: back on page %d at %q, want %q", order, a.page, a.selectedRow(), row)
		}
	}

	a.press("2", "s", "s") // reloads Downloads, which is still open
	a.press("3")
	find := a.send(key("enter"))
	classified(t, path)
	a.settle(a.openScan(path)) // closes the reader that is asked for the file
	a.settle(find)
	if a.open.sel.path() != want || a.notice != "" {
		t.Errorf("after a swap: selected %q, notice %q", a.open.sel.path(), a.notice)
	}
}

func TestFiles_AnyKeyStopsLookingForTheFile(t *testing.T) {
	a, _, _ := setupReport(t, manyNewer)
	a.press("3", "f")
	a.seekRow("~/Downloads/z-old.mov")
	find := a.send(key("enter"))
	a.shows("Looking for the row")
	a.press("down")
	a.settle(find)
	if a.open.goal != nil || a.open.sel.Name == "z-old.mov" {
		t.Errorf("still went to %q", a.open.sel.path())
	}
}

func TestFind_FileThatIsNotThere(t *testing.T) {
	a, _, _ := setupReport(t, manyNewer)
	a.press("3", "f")
	a.seekRow("~/Downloads/z-old.mov")
	dir := a.files.sections[report.LargeFiles].rows[0].Dir
	a.press("2")
	a.settle(a.open.find(goal{dir: dir, path: os.Getenv("HOME") + "/Downloads", file: "z-old"}))
	if a.open.goal != nil || a.open.sel.Name != "Downloads" || !strings.Contains(a.notice, "not in the list of its folder") {
		t.Errorf("selected %q, notice %q", a.open.sel.path(), a.notice)
	}
}

func TestFiles_LoadsMoreRows(t *testing.T) {
	a, _, _ := setupReport(t, func() string {
		all := []string{gduFile("new", 0, 1)}
		for i := range firstRows + 3 {
			all = append(all, gduFile(fmt.Sprintf("video-%02d", i), float64(i+1), 500))
		}
		return homeExport(gduFolder("Movies", all...))
	})
	a.press("3", "f")
	a.seekRow("and 3 more, 6.0 GiB, not checked for a recent use. Enter loads more.")
	a.press("enter")
	if rows := len(a.files.sections[report.LargeFiles].rows); rows != firstRows+3 || !strings.Contains(a.selectedRow(), "~/Movies/video-02") {
		t.Errorf("%d rows, selected %q", rows, a.selectedRow())
	}
	a.hides(" more, ")
}

func TestFiles_CursorStaysVisibleWhileMoreRowsLoad(t *testing.T) {
	a, _, _ := setupReport(t, func() string {
		all := []string{gduFile("new", 0, 1), gduFile("future", 2, -9), gduFile("small", 0.5, 700)}
		for i := range firstRows + 20 {
			all = append(all, gduFile(fmt.Sprintf("video-%02d", i), float64(i+1), 500))
		}
		return homeExport(gduFolder("Movies", all...))
	})
	a.press("3")
	for _, width := range []int{30, 40, 80} {
		for height := 8; height <= 14; height++ {
			a.send(tea.WindowSizeMsg{Width: 400, Height: 60})
			a.press("f")
			a.seekRow("Enter loads more")
			a.send(tea.WindowSizeMsg{Width: width, Height: height})
			more := a.send(key("enter"))
			for range 12 {
				a.press("down")
			}
			a.settle(more)
			if a.selectedRow() == "" {
				t.Errorf("%dx%d: no cursor:\n%s", width, height, a.text())
			}
			a.press("f")
		}
	}
}

func TestFiles_RootWithASlashAtTheEnd(t *testing.T) {
	a, dataDir := setup(t)
	export := fmt.Sprintf(`[1,2,{"timestamp":%d},[{"name":%q},%s,%s]]`, scanEnd, os.Getenv("HOME")+"/Documents/", gduFile("old", 3, 700), gduFile("new", 0, 1))
	classified(t, add(t, dataDir, export).Path)
	a.settle(a.Init())
	a.press("3", "f")
	a.seekRow("~/Documents/old")
	a.press("enter")
	if a.page != browsePage || a.notice != "" {
		t.Errorf("page %d, notice %q", a.page, a.notice)
	}
}

func TestFiles_LateRepliesAreIgnored(t *testing.T) {
	for name, leave := range map[string]func(a *app, other string){
		"d":            func(a *app, _ string) { a.press("d") },
		"f":            func(a *app, _ string) { a.press("f") },
		"esc":          func(a *app, _ string) { a.press("esc") },
		"r":            func(a *app, _ string) { a.press("r") },
		"another scan": func(a *app, other string) { a.settle(a.openScan(other)); a.press("3", "f") },
	} {
		for _, finished := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, finished %v", name, finished), func(t *testing.T) {
				a, _ := setupFiles(t, "")
				other := scanned(t, os.Getenv("HOME"))
				var started <-chan struct{}
				if !finished {
					a.lastUsed, started = waits()
				}
				reply := inBackground(a.send(key("f")))
				a.shows("more than 365 days: reading the scan and checking when they were last used", "esc report  d next age")
				var late tea.Msg
				if finished {
					late = receive(t, reply)
				} else {
					receive(t, started)
				}
				old := a.files
				a.lastUsed = usedLately
				leave(a, other)
				if name == "d" {
					a.shows("not modified for more than 90 days. Check", "Documents/a")
				}
				before := a.text()
				if !finished {
					late = receive(t, reply)
					if msg := late.(reportMsg); !errors.Is(msg.err, context.Canceled) {
						t.Errorf("err = %v", msg.err)
					}
				}
				a.settle(a.send(late))
				if a.text() != before || a.files == old {
					t.Errorf("a late reply changed the screen:\n%s", a.text())
				}
				if a.send(reportMsg{reports: old, section: section{err: index.ErrReplaced}}) != nil {
					t.Error("a late error makes the viewer look for another scan")
				}
				a.closing.Wait()
				if !isClosed(t, old.report) {
					t.Error("the earlier list is still open")
				}
			})
		}
	}
}

func TestFiles_ReplacedIndex(t *testing.T) {
	for name, replace := range replaceBy {
		t.Run(name, func(t *testing.T) {
			a, path := setupFiles(t, "")
			sparse(t, os.Getenv("HOME")+"/Documents/later", 200<<20, 900)
			replace(t, path, scanned(t, os.Getenv("HOME")))
			a.press("f")
			if name == "another index" {
				a.shows("Another scan has replaced the open one", "Stale build output")
				if a.files != nil {
					t.Error("still shows the list")
				}
				a.press("f")
				a.shows("~/Documents/later")
				return
			}
			a.shows("Problem: ", "deleted or replaced", "esc report")
			a.press("d", "esc")
			a.shows("~/Documents/old")
		})
	}
}

func TestFiles_SameScanClassifiedAgain(t *testing.T) {
	a, path := setupFiles(t, "")
	a.press("f", "d")
	old := a.files
	planConfig(t, "nas_after_days = 400")
	a.press("r")
	a.shows("[rules] in the config are different now")
	classifiedNow(t, path)
	a.press("r")
	a.shows("not modified for more than 90 days. Check", "~/Documents/a")
	a.hides("different now")
	if a.files == nil || a.files == old || a.files.file != a.open.reader.File() || a.report.file != a.files.file {
		t.Error("the list, the report and Browse have different files")
	}
	a.press("d", "d", "d")
	a.shows("not modified for more than 400 days. Check")
}

func TestFiles_NeedsAClassifiedScan(t *testing.T) {
	a, dataDir := setup(t)
	a.settle(a.Init())
	a.press("3", "f", "d")
	a.shows("No scan is open.")
	path := add(t, dataDir, sample()).Path
	a.press("r", "f")
	a.shows("not classified yet", "diskmap classify '"+path+"'")
	loading := a.loadReport()
	a.press("f") // before the report knows
	a.shows("not classified yet", "esc report")
	a.settle(loading)
	a.press("d")
	a.shows("not classified yet")
	classified(t, path)
	a.press("r")
	a.shows("Large old files: ")
}

func TestFiles_ProblemWithTheConfig(t *testing.T) {
	a, _ := setupFiles(t, "")
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte("nonsense"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.press("f")
	a.shows("Problem: ", "esc report")
	planConfig(t, "")
	a.press("r")
	a.shows("Large old files: ")
}

func TestFiles_FitsAndIsSafe(t *testing.T) {
	a, dataDir := setup(t)
	entries := []string{gduFile(`bad\u001b[2J\r\n\u202egpj`, 9, 700), gduFile(strings.Repeat("long", 60), 8, 600), gduFile("new", 0, 1), gduFile("future", 2, -9),
		gduFile("small", 0.5, 700), gduFolder("old", gduFile("x", 3, 700)), gduFolder("P.app", gduFile("x", 3, 700), gduFile("new", 0, 1))}
	for i := range firstRows {
		entries = append(entries, gduFile(fmt.Sprint("video-", i), 2, 500))
	}
	classified(t, add(t, dataDir, homeExport(gduFolder("Documents", entries...))).Path)
	a.settle(a.Init())
	a.press("3", "f")
	a.shows(`~/Documents/bad\x1b[2J\r\n\u202egpj`, "Not judged, ", "only 100 MB to ", "in a repository", "Not looked into, ")
	for _, size := range [][2]int{{200, 60}, {80, 24}, {80, 12}, {40, 16}, {30, 10}, {20, 5}, {10, 3}, {1, 1}} {
		a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		a.press("g")
		seen := ""
		for range 150 {
			text := a.text()
			seen += text + "\n"
			lines := strings.Split(text, "\n")
			if len(lines) > size[1] {
				t.Fatalf("%v: %d lines", size, len(lines))
			}
			for _, line := range lines {
				if ansi.StringWidth(line) > size[0] || strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) {
					t.Fatalf("%v: bad line %q", size, line)
				}
			}
			if size[1] >= 5 && a.files.skip == 0 && !strings.Contains(text, ">") {
				t.Fatalf("%v: the selected row is not visible:\n%s", size, text)
			}
			a.press("down")
		}
		if size[0] == 80 && !strings.HasSuffix(strings.TrimSpace(a.text()), "q quit") {
			t.Errorf("%v: the hints are cut off:\n%s", size, a.text())
		}
		if size[1] < 10 {
			continue
		}
		body, _, _ := a.reports()
		for _, line := range body {
			if line := strings.TrimLeft(ansi.Truncate(ansi.Strip(line), size[0], "…"), "> "); !strings.Contains(seen, line) {
				t.Errorf("%v: %q never shows", size, line)
			}
		}
	}
	a.send(tea.WindowSizeMsg{Width: 80, Height: 100})
	a.press("?")
	a.shows("Large files\n", "go to the next age")
}

func TestRun_QuitStopsTheListOfFiles(t *testing.T) {
	a, _ := setupFiles(t, "")
	var started <-chan struct{}
	a.lastUsed, started = waits()
	load := a.send(key("f"))
	reply, v := inBackground(load), a.files
	receive(t, started)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	if err := receive(t, done); err == nil {
		t.Error("no error after a signal")
	}
	if a.files != nil || !isClosed(t, v.report) {
		t.Error("the list is still open")
	}
	if msg := receive(t, reply).(reportMsg); !errors.Is(msg.err, context.Canceled) {
		t.Errorf("err = %v", msg.err)
	}
	// A command that only starts now must not open it again.
	if msg := load().(reportMsg); !errors.Is(msg.err, context.Canceled) || len(started) != 0 {
		t.Errorf("err = %v", msg.err)
	}
}

func TestFiles_Protected(t *testing.T) {
	a, _ := setupFiles(t, "[protect]\npaths = [\"~/Documents/c\"]")
	a.send(tea.WindowSizeMsg{Width: 600, Height: 60})
	a.press("f")
	a.shows("Large old files: 1 file, ", " protected, 0 B eligible for cleanup", "400 days old    protected  ~/Documents/c")
	a.seekRow("Documents/c")
	a.shows("The config protects ~/Documents/c.")
	a.hides("Archive route: nas")
}
