package tui

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
)

const scanEnd = 1_700_000_000

func gduFile(name string, gib float64, days int64) string {
	size := int64(gib * (1 << 30))
	return fmt.Sprintf(`{"name":"%s","asize":%d,"dsize":%d,"mtime":%d}`, name, size, size, scanEnd-days*24*60*60)
}

func gduFolder(name string, entries ...string) string {
	return fmt.Sprintf(`[{"name":"%s"},%s]`, name, strings.Join(entries, ","))
}

func homeExport(entries ...string) string {
	return fmt.Sprintf(`[1,2,{"timestamp":%d},%s]`, scanEnd, gduFolder(os.Getenv("HOME"), entries...))
}

func project(name string, gib float64, days int64) string {
	return gduFolder(name, gduFile("go.mod", 0, days), gduFolder("node_modules", gduFile("x", gib, 1)))
}

// sample has rows in every section of a report.
func sample() string {
	return homeExport(
		gduFolder("Projects", project("active-app", 7, 3), project("old-shop", 30, 412),
			gduFolder("partial", gduFile("go.mod", 0, 500), gduFolder("node_modules", gduFile("x", 3, 1)), `[{"name":"src","read_error":true}]`)),
		gduFolder("go", gduFolder("pkg", gduFolder("mod", gduFile("x", 4, 1)))),
		gduFolder("Documents", gduFile("new", 0, 1), gduFolder("old-videos", gduFile("x", 9, 700))),
		gduFolder("Library", gduFolder("Application Support", gduFile("x", 20, 900), `[{"name":"locked","read_error":true}]`)))
}

func classified(t *testing.T, path string) {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := classify.Run(t.Context(), classify.Request{Path: path, Home: os.Getenv("HOME"), Rules: cfg.Rules, Now: clock}, nil); err != nil {
		t.Fatal(err)
	}
}

// setupReport opens a classified scan.
func setupReport(t *testing.T, export func() string) (a *app, dataDir, path string) {
	t.Helper()
	a, dataDir = setup(t)
	path = add(t, dataDir, export()).Path
	classified(t, path)
	a.settle(a.Init())
	return a, dataDir, path
}

// seek moves the cursor to the first row with want.
func (a *app) seekRow(want string) {
	a.t.Helper()
	a.press("g")
	for last := ""; ; a.press("down") {
		row := a.selectedRow()
		if strings.Contains(row, want) {
			return
		}
		if row == last {
			a.t.Fatalf("no row %q:\n%s", want, a.text())
		}
		last = row
	}
}

func TestJob_ClassifiesTheNewIndex(t *testing.T) {
	a, _ := setup(t)
	body := fmt.Sprintf("data_dir = %q\n[rules]\nstale_days = 1000\n", filepath.Join(os.Getenv("HOME"), "data"))
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	proceed := make(chan struct{})
	a.classifier = func(ctx context.Context, req classify.Request, progress func(classify.Progress)) (classify.Result, error) {
		<-proceed
		return classify.Run(ctx, req, progress)
	}
	a.plan(sample())
	cmd := a.send(key("y"))
	for a.job.progress.Phase != classifying {
		cmd = a.send(cmd())
	}
	a.shows("Classifying: ", "The new index is safe", "x stop")
	a.press("1")
	a.shows("Import classifying: ")

	// The new index can be opened already. It gets its tags once the job is done.
	a.press("r", "2")
	a.choose("Projects/")
	a.press("right")
	a.choose("old-shop/")
	a.hides("active 2")
	a.press("3")
	a.shows("This scan is being classified")
	a.hides("diskmap classify")
	close(proceed)
	a.settle(cmd)
	a.shows("Stale build output: none, idle for more than 1,000 days")
	a.press("2")
	if row := a.selectedRow(); !strings.HasSuffix(row, "old-shop/") || !strings.Contains(row, "active 2022-09-") {
		t.Errorf("selected %q", row)
	}
	a.press("6")
	a.shows("Import finished", "Classified in ", "3 projects (0 idle for more than 1000 days, 1 with unknown activity)")
}

func TestJob_UnclassifiedIndexStays(t *testing.T) {
	failed := func(context.Context, classify.Request, func(classify.Progress)) (classify.Result, error) {
		return classify.Result{}, errors.New(hostile)
	}
	// Run stops in the middle of the real work.
	waits := func(ctx context.Context, req classify.Request, _ func(classify.Progress)) (classify.Result, error) {
		<-ctx.Done()
		return classify.Run(ctx, req, nil)
	}
	for name, tc := range map[string]struct {
		run        func(context.Context, classify.Request, func(classify.Progress)) (classify.Result, error)
		keys       []string
		want, says string
		quit       bool
	}{
		"failed": {failed, nil, errText(errors.New(hostile)), "", false},
		"crashed": {func(context.Context, classify.Request, func(classify.Progress)) (classify.Result, error) {
			panic("boom")
		}, nil, "the classification crashed: boom", "", false},
		"stopped": {waits, []string{"x"}, "stopped: ", "Stopping safely", false},
		"quit":    {waits, []string{"q", "x"}, "stopped: ", "Stopping the classification safely.", true},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir := setup(t)
			a.classifier = tc.run
			a.plan(sample())
			cmd := a.send(key("y"))
			if tc.keys != nil {
				for a.job.progress.Phase != classifying {
					cmd = a.send(cmd())
				}
				a.press(tc.keys...)
				a.shows(tc.says)
			}
			a.settle(cmd)
			path := current(t, dataDir)
			out := strings.Join(a.job.outcome(), "\n")
			for _, want := range []string{"Import finished: ", "available, but not classified: " + tc.want, "run: diskmap classify '" + path + "'"} {
				if !strings.Contains(out, want) {
					t.Errorf("outcome lacks %q:\n%s", want, out)
				}
			}
			if a.quit != tc.quit || strings.Contains(out, "too late") {
				t.Errorf("quit = %v, outcome:\n%s", a.quit, out)
			}
			if got := files(t, dataDir); !slices.Equal(got, []string{"current.db", filepath.Base(path)}) {
				t.Errorf("data_dir has %q", got)
			}
			if tc.quit {
				return
			}
			a.press("1")
			a.shows("finished, but not classified")
			a.press("6", "o")
			a.shows("Documents/")
		})
	}
}

func TestJob_QuitWhileFinalizingSkipsTheClassification(t *testing.T) {
	a, _ := setup(t)
	a.classifier = func(ctx context.Context, _ classify.Request, _ func(classify.Progress)) (classify.Result, error) {
		<-ctx.Done()
		return classify.Result{}, ctx.Err()
	}
	p, next := a.startPaused(first)
	p.report(index.Progress{Phase: index.Finalizing})
	next = a.send(next())
	a.press("q", "x")
	close(p.resume)
	a.settle(next)
	if out := strings.Join(a.job.outcome(), "\n"); !a.quit || !strings.Contains(out, "not classified: stopped") {
		t.Errorf("quit = %v, outcome:\n%s", a.quit, out)
	}
}

func TestReports_ShowsEverySection(t *testing.T) {
	a, _, path := setupReport(t, sample)
	a.send(tea.WindowSizeMsg{Width: 200, Height: 60})
	a.press("3")
	a.shows("Scanned 2023-11-1", "Stale build output: 1 project, 30 GiB, idle for more than 90 days\n", "Removing all of it would free about 30 GiB.\n", "Clones, snapshots and later changes can make that less.\n",
		"30 GiB  412 days idle   ~/Projects/old-shop\n", "Active projects, not listed: 1 project, 7.0 GiB",
		"Unknown activity, so not called stale: 1 project, 3.0 GiB. Reason: some contents are missing.",
		"Build output with unknown activity or owner", "3.0 GiB  ~/Projects/partial",
		"Tool caches: 1 folder, 4.0 GiB", "Removing all of it would free about 4.0 GiB.\n", "User data that may be unused: 1 folder, 9.0 GiB", "Removing all of it would free about 9.0 GiB.\n",
		"Last use unknown: 1 folder", "9.0 GiB  700 days old    ~/Documents/old-videos",
		"Review by hand: 1 folder, 20 GiB", "≥ 20 GiB  ~/Library/Application Support", "not a promise")
	a.hides("different now")
	a.hides("Command: ")
	for row, evidence := range map[string][]string{
		"old-shop":            {"Holds node_modules. Last activity 2022-09-"},
		"partial":             {"Activity unknown: some contents are missing."},
		"go/pkg/mod":          {"In use, don't clear wholesale.", "Command: go clean -modcache", "may not be the listed"},
		"old-videos":          {"Last use unknown: this system has no Spotlight."},
		"Application Support": {"Review it by hand. Contents are missing, so the size is a minimum."},
	} {
		a.seekRow(row)
		a.shows(evidence...)
	}

	body := fmt.Sprintf("data_dir = %q\n[rules]\nstale_days = 1000\n", filepath.Dir(path))
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.send(tea.WindowSizeMsg{Width: 400, Height: 60})
	a.shows("rules] in the config are different now", "diskmap classify '"+path+"'", "idle for more than 90 days")
}

func TestReports_EstimatesWhatIsStillListed(t *testing.T) {
	a, _, _ := setupReport(t, func() string { return homeExport(gduFile("new", 0, 1), big(t, "old"), big(t, "recent")) })
	a.lastUsed = func(_ context.Context, paths []string) (dates []time.Time, _ error) {
		for _, path := range paths {
			days := 700
			if strings.Contains(path, "/recent/") {
				days = 1
			}
			dates = append(dates, time.Unix(scanEnd, 0).AddDate(0, 0, -days))
		}
		return dates, nil
	}
	a.press("3")
	a.shows("may be unused: 1 folder, 2.0 GiB\n", "Removing all of it would free about 2.0 GiB.\n")
}

func TestReports_FailedEstimate(t *testing.T) {
	a, _, path := setupReport(t, func() string {
		return homeExport(gduFolder("app", gduFile("go.mod", 0, 100), gduFolder("node_modules", gduFile("broken", 0.01, 1))))
	})
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Only the estimate reads the allocation of such a small file.
	_, err = db.Exec(`ALTER TABLE files RENAME TO stored; CREATE VIEW files AS SELECT rowid, dir_id, name, size,
		IIF(name = 'broken', abs(-9223372036854775807 - dir_id / dir_id), allocated) AS allocated, mtime, dev, ino, nlink FROM stored`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	a.send(tea.WindowSizeMsg{Width: 200, Height: 60})
	a.press("3")
	a.shows("Stale build output: 1 project", "Can't read more rows. Enter tries again. ", "estimate reclaimable space", "Tool caches: none")
	a.hides("would free about")
}

func TestReports_LoadsMoreRows(t *testing.T) {
	a, _, _ := setupReport(t, func() string {
		var all []string
		for i := range firstRows + pageSize + 5 {
			all = append(all, project(fmt.Sprintf("app-%03d", i), float64(i+1)/8, 100))
		}
		return homeExport(all...)
	})
	a.press("3")
	stale := func() int { return len(a.report.sections[report.Stale].rows) }
	if stale() != firstRows {
		t.Fatalf("%d rows", stale())
	}
	a.seekRow("and 205 more, ")
	a.press("enter")
	if stale() != firstRows+pageSize || !strings.Contains(a.selectedRow(), "app-204") {
		t.Errorf("%d rows, selected %q", stale(), a.selectedRow())
	}
	a.seekRow("and 5 more, ")
	a.press("enter", "g")
	if stale() != firstRows+pageSize+5 || a.report.sections[report.Stale].more != "" {
		t.Errorf("%d rows", stale())
	}
}

// big makes a file that Spotlight would be asked about, because it is as the index has it.
func big(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(os.Getenv("HOME"), name, "x")
	at := time.Unix(scanEnd-800*24*60*60, 0)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600),
		os.Truncate(path, 2<<30), os.Chtimes(path, at, at)); err != nil {
		t.Fatal(err)
	}
	return gduFolder(name, gduFile("x", 2, 800))
}

func isClosed(t *testing.T, r *report.Report) bool {
	t.Helper()
	_, err := r.Page(t.Context(), report.Unused, 0, 1)
	return err != nil && strings.Contains(err.Error(), "closed")
}

func TestReports_SwitchingScansDropsTheLateReply(t *testing.T) {
	a, dataDir, path := setupReport(t, func() string { return homeExport(big(t, "videos")) })
	other := add(t, dataDir, sample()).Path
	classified(t, other)
	a.settle(a.refresh())
	var running, overlaps atomic.Int64
	started := make(chan struct{}, 9)
	a.lastUsed = func(ctx context.Context, _ []string) ([]time.Time, error) {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer running.Add(-1)
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	cmd := a.send(key("3"))
	for a.report.sections[report.Unused] == nil {
		cmd = a.send(cmd())
	}
	late := make(chan tea.Msg, 2)
	go func() { late <- cmd() }()
	<-started
	a.shows("checking when large files were last used", "Tool caches: none")
	old := a.report
	second := old.load(report.Stale, 1) // has to wait for its turn
	go func() { late <- second() }()

	a.press("4", "g")
	a.shows("latest")
	a.press("enter", "3")
	if a.open.path != other || a.report == old {
		t.Fatalf("open %s", a.open.path)
	}
	a.shows("old-shop")
	before := a.text()
	a.settle(a.send(<-late))
	a.settle(a.send(<-late))
	if a.text() != before || a.report.path != other {
		t.Errorf("a late reply changed the screen:\n%s", a.text())
	}
	a.closing.Wait()
	if !isClosed(t, old.report) || overlaps.Load() != 0 {
		t.Errorf("the report of %s is still open, or %d calls overlapped", path, overlaps.Load())
	}
	a.dropReport()
	a.closing.Wait()
}

func TestRun_QuitWhileAReportLoadsClosesIt(t *testing.T) {
	a, _, _ := setupReport(t, func() string { return homeExport(big(t, "videos")) })
	started := make(chan struct{})
	a.lastUsed = func(ctx context.Context, _ []string) ([]time.Time, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	in, keys := io.Pipe()
	defer func() { _ = keys.Close() }()
	var v *reports
	go func() {
		_, _ = keys.Write([]byte("3"))
		<-started
		_, _ = keys.Write([]byte("q"))
	}()
	a.checkup = nil
	seen := tea.WithFilter(func(m tea.Model, msg tea.Msg) tea.Msg {
		if r := m.(*model).report; r != nil {
			v = r
		}
		return msg
	})
	done := make(chan error, 1)
	go func() {
		done <- run(t.Context(), func() {}, a.model, io.Discard, tea.WithInput(in), tea.WithOutput(&bytes.Buffer{}), seen)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second): // less than the limit on lookups
		t.Fatal("still running")
	}
	if v == nil || a.report != nil || !isClosed(t, v.report) {
		t.Error("the report is still open")
	}
	// A command that only starts now must not open it again.
	if msg := v.load(report.Stale, 1)().(reportMsg); !errors.Is(msg.err, context.Canceled) {
		t.Errorf("err = %v", msg.err)
	}
}

func TestReports_EnterShowsTheFolderInBrowse(t *testing.T) {
	a, _, _ := setupReport(t, func() string {
		var many []string
		for i := range index.MaxPage + pageSize {
			many = append(many, fmt.Sprintf(`{"name":"f%05d","dsize":%d}`, i, 40<<30))
		}
		return homeExport(gduFolder("Projects", append(many, project("old-shop", 30, 412), project("older", 20, 500))...),
			gduFolder("Documents", gduFile("x", 3, 700), gduFolder("app", gduFile("go.mod", 0, 1))))
	})
	a.press("3")
	a.seekRow("~/Projects/older")
	row := a.selectedRow()
	a.press("enter")
	if a.page != browsePage || a.open.sel.path() != os.Getenv("HOME")+"/Projects/older" || !a.open.sel.parent.open || a.open.goal != nil {
		t.Fatalf("page %d, selected %s", a.page, a.open.sel.path())
	}
	if got := a.selectedRow(); !strings.HasSuffix(got, "+ older/") {
		t.Errorf("selected %q", got)
	}
	a.press("esc")
	if a.page != reportsPage || a.selectedRow() != row {
		t.Errorf("back on page %d at %q, want %q", a.page, a.selectedRow(), row)
	}
	a.press("enter", "3")
	if a.selectedRow() != row {
		t.Errorf("back at %q, want %q", a.selectedRow(), row)
	}

	a.seekRow("(only the files directly in it)")
	a.press("enter")
	if a.open.sel.path() != os.Getenv("HOME")+"/Documents" || !a.open.sel.open {
		t.Errorf("selected %s", a.open.sel.path())
	}
	a.press("1", "2", "esc")
	if a.page != homePage {
		t.Errorf("esc went to page %d", a.page)
	}
}

func TestReports_AnotherKeyStopsTheSearch(t *testing.T) {
	a, _, _ := setupReport(t, sample)
	a.press("3")
	a.seekRow("old-shop")
	find := a.send(key("enter"))
	a.shows("Looking for the row")
	a.press("g")
	sel := a.open.sel
	a.settle(find)
	if a.open.sel != sel {
		t.Errorf("the cursor moved to %s", a.open.sel.path())
	}
}

func TestReports_UnclassifiedScan(t *testing.T) {
	a, dataDir := setup(t)
	path := add(t, dataDir, sample()).Path
	a.settle(a.Init())
	a.press("3")
	a.shows("not classified yet", "diskmap classify '"+path+"'")
	a.press("2")
	a.choose("Projects/")
	a.press("right")
	a.choose("old-shop/")
	a.shows("2 files", "old-shop/")
	a.hides("active 2")
	a.hides("tool cache")

	classified(t, path) // as the CLI does
	a.press("3", "r")
	a.shows("Stale build output: 1 project")
	a.press("2")
	if row := a.selectedRow(); !strings.Contains(row, "active 2022-09-") {
		t.Errorf("selected %q", row)
	}
}

func TestBrowse_TagsAndActivity(t *testing.T) {
	a, _, _ := setupReport(t, sample)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.press("2")
	a.choose("Projects/")
	a.press("right")
	for _, tc := range [][2]string{{"old-shop/", "active 2022-09-"}, {"partial/", "active unknown"}} {
		a.choose(tc[0])
		if got := a.selectedRow(); !strings.Contains(got, tc[1]) {
			t.Errorf("%q lacks %q", got, tc[1])
		}
	}
	a.press("i")
	a.shows("Project      go", "Last active  unknown: some contents are missing")
	a.press("esc", "right")
	a.choose("node_modules/")
	a.shows("build output")
	a.press("i")
	a.shows("Tag          build output, rule node_modules", "Contents     1 file")
	a.press("esc")
	a.send(tea.WindowSizeMsg{Width: 100, Height: 24})
	a.shows("1 file  build output")
	a.send(tea.WindowSizeMsg{Width: 60, Height: 24})
	a.hides("build output")
	a.shows("3.0 GiB        + node_modules/")
}

func TestReports_FitsAndIsSafe(t *testing.T) {
	const evil = `bad\u001b[2J\r\n\u202egpj`
	a, dataDir := setup(t)
	path := add(t, dataDir, homeExport(project(evil, 3, 400), project(strings.Repeat("long", 60), 2, 400), project("undated", 2, 400),
		gduFolder("Documents "+evil, gduFile("x", 9, 700)))).Path
	classified(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE dir_tags SET rule = char(27) || '[2J' || char(10) WHERE kind = 'build';
		UPDATE projects SET kind = char(27) || 'x';
		UPDATE projects SET last_activity = NULL, unknown = char(27) || '[3J' WHERE dir_id = (SELECT id FROM dirs WHERE name = 'undated')`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	a.settle(a.Init())
	check := func(want ...string) {
		t.Helper()
		a.send(tea.WindowSizeMsg{Width: 300, Height: 60})
		a.shows(want...)
		for _, size := range [][2]int{{300, 60}, {80, 24}, {60, 12}, {40, 8}, {20, 5}, {10, 3}, {1, 1}} {
			a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			lines := strings.Split(a.text(), "\n")
			if len(lines) > size[1] {
				t.Errorf("%v: %d lines", size, len(lines))
			}
			for _, line := range lines {
				if ansi.StringWidth(line) > size[0] || strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) {
					t.Errorf("%v: bad line %q", size, line)
				}
			}
			if a.page == reportsPage && size[1] >= 3 && !strings.Contains(a.text(), ">") {
				t.Errorf("%v: the selected row is not visible:\n%s", size, a.text())
			}
		}
	}
	a.press("3")
	for range 12 {
		check(`\x1b[3J`, `~/bad\x1b[2J\r\n\u202egpj`)
		a.send(tea.WindowSizeMsg{Width: 300, Height: 60}) // where down leads to the next row
		a.press("down")
	}
	a.send(tea.WindowSizeMsg{Width: 300, Height: 60})
	a.seekRow(`~/bad\x1b[2J`)
	a.shows(`Holds \x1b[2J\n.`)
	a.press("2")
	check(`bad\x1b[2J\r\n\u202egpj/`)
	a.send(tea.WindowSizeMsg{Width: 300, Height: 60})
	a.choose("undated/")
	a.press("i")
	check(`\x1bx`, `unknown: \x1b[3J`)
	a.send(tea.WindowSizeMsg{Width: 300, Height: 60})
	a.press("esc", "right")
	a.choose("node_modules/")
	a.press("i")
	check(`rule \x1b[2J\n`)
}

func TestRun_WaitsUntilTheReportIsClosed(t *testing.T) {
	a, _, _ := setupReport(t, sample)
	a.press("3")
	v := a.report
	v.mu.Lock() // as a command does while it reads
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	select {
	case <-done:
		t.Error("ended while the report was in use")
	case <-time.After(100 * time.Millisecond):
	}
	v.mu.Unlock()
	if !t.Failed() {
		<-done
	}
}

func TestSwap_KeepsAFolderFarDownSelected(t *testing.T) {
	a, _, path := setupReport(t, func() string {
		var many []string
		for i := range 2 * index.MaxPage {
			many = append(many, fmt.Sprintf(`{"name":"f%05d","dsize":%d}`, i, 40<<30))
		}
		return homeExport(gduFolder("Projects", append(many, project("old-shop", 30, 412))...))
	})
	a.press("3")
	a.seekRow("old-shop")
	a.press("enter")
	before := a.selectedRow()
	classified(t, path)
	reader := a.open.reader
	a.press("r")
	if got := a.selectedRow(); got != before || !strings.Contains(got, "old-shop/") || a.open.reader == reader {
		t.Errorf("selected %q, want %q", got, before)
	}
}

func TestFind_AsksAgainAfterASwap(t *testing.T) {
	a, _, path := setupReport(t, sample)
	a.press("3")
	a.seekRow("old-shop")
	row := a.report.sections[a.report.at.section].rows[a.report.at.row]
	find := a.open.find(goal{dir: row.Dir, path: row.Path})
	classified(t, path)
	a.settle(a.openScan(path)) // closes the reader that find is about to ask
	a.settle(find)
	if a.open.sel.Name != "old-shop" || a.notice != "" {
		t.Errorf("selected %q, notice %q", a.open.sel.Name, a.notice)
	}
}

func TestReports_EveryLineCanBeReached(t *testing.T) {
	a, _, _ := setupReport(t, sample)
	for _, size := range [][2]int{{80, 24}, {80, 12}, {40, 16}} {
		a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		a.press("3", "g")
		seen := a.text()
		for range 30 {
			a.press("down")
			seen += a.text()
		}
		body, _, _ := a.reports()
		for _, line := range body {
			if line := strings.TrimLeft(ansi.Truncate(ansi.Strip(line), size[0], "…"), "> "); !strings.Contains(seen, line) {
				t.Errorf("%v: %q never shows", size, line)
			}
		}
	}
}

// overwrite puts a copy of another index at path, as a file of its own.
func overwrite(t *testing.T, path, other string) {
	t.Helper()
	data, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(copied, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(copied, path); err != nil {
		t.Fatal(err)
	}
}

// replaceBy puts something else at the path of an index.
var replaceBy = map[string]func(t *testing.T, path, other string){
	"another index": func(t *testing.T, path, other string) { overwrite(t, path, other) },
	"a link to an older index": func(t *testing.T, path, other string) {
		link := filepath.Join(t.TempDir(), "link")
		if err := errors.Join(os.Symlink(other, link), os.Rename(link, path)); err != nil {
			t.Fatal(err)
		}
	},
	"a link to nothing": func(t *testing.T, path, other string) {
		if err := errors.Join(os.Remove(path), os.Symlink(other+".gone", path)); err != nil {
			t.Fatal(err)
		}
	},
	"nothing": func(t *testing.T, path, _ string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	},
}

func TestJob_LeavesWhatReplacedItsIndexAlone(t *testing.T) {
	for name, replace := range replaceBy {
		for _, fails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, other failure %v", name, fails), func(t *testing.T) {
				a, dataDir := setup(t)
				other := add(t, dataDir, sample()).Path
				classified(t, other)
				before, err := os.ReadFile(other)
				if err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf("data_dir = %q\n[rules]\nstale_days = 1000\n", dataDir)
				if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				var path string
				a.classifier = func(ctx context.Context, req classify.Request, progress func(classify.Progress)) (classify.Result, error) {
					path = req.Path
					replace(t, path, other)
					if fails {
						return classify.Result{}, errors.New("no space left")
					}
					return classify.Run(ctx, req, progress)
				}
				a.plan(homeExport(gduFile("x", 1, 1)))
				a.settle(a.send(key("y")))
				if after, err := os.ReadFile(other); err != nil || !slices.Equal(after, before) {
					t.Errorf("the older index changed, err = %v", err)
				}
				if name == "another index" {
					if after, err := os.ReadFile(path); err != nil || !slices.Equal(after, before) {
						t.Errorf("the other index changed, err = %v", err)
					}
				}
				a.shows("Import finished: 1 file", "Not classified: the index was deleted or replaced", "4 lists the scans")
				a.hides("diskmap classify")
				a.hides("o open it")
				opening := a.opening
				a.press("o")
				if a.opening != opening {
					t.Error("o opened what replaced the new index")
				}
			})
		}
	}
}

func TestReports_AnotherScanAtTheSamePath(t *testing.T) {
	for name, tc := range map[string]struct {
		page string // where the user is when the file is replaced
		keys []string
	}{
		"opening the report": {"2", []string{"3"}},
		"refreshing it":      {"3", []string{"r"}},
		"refreshing Browse":  {"2", []string{"r", "3"}},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir, path := setupReport(t, func() string { return homeExport(project("old-shop", 30, 412)) })
			later := strings.Replace(homeExport(project("other-scan", 20, 500)), fmt.Sprint(scanEnd), fmt.Sprint(scanEnd+86400), 1)
			other := add(t, dataDir, later).Path
			classified(t, other)
			a.press(tc.page)
			if tc.page == "2" {
				a.choose("old-shop/")
			}
			overwrite(t, path, other)
			a.press(tc.keys...)
			a.shows("~/other-scan", "Scan: "+time.Unix(scanEnd+86400, 0).Format("2006-01-02 15:04"))
			a.hides("old-shop")
			a.seekRow("~/other-scan")
			a.press("enter")
			if got := a.open.sel.path(); got != os.Getenv("HOME")+"/other-scan" || a.open.summary.FinishedAt.Unix() != scanEnd+86400 {
				t.Errorf("selected %s of the scan from %s", got, a.open.summary.FinishedAt)
			}
			a.hides("old-shop")
		})
	}
}

// Reports follow a classification from another terminal, and Browse keeps its place.
func TestReports_SameScanClassifiedAgain(t *testing.T) {
	a, _, path := setupReport(t, sample)
	a.press("2")
	a.choose("Projects/")
	a.press("right")
	a.choose("old-shop/")
	reader := a.open.reader
	classified(t, path)
	a.press("3")
	a.shows("~/Projects/old-shop")
	if a.open.reader == reader || a.report.file != a.open.reader.File() || a.notice != "" {
		t.Errorf("Browse and Reports have different files, notice %q", a.notice)
	}
	a.press("2")
	if row := a.selectedRow(); !strings.HasSuffix(row, "old-shop/") {
		t.Errorf("selected %q", row)
	}
}

func TestReports_Protected(t *testing.T) {
	a, dataDir, _ := setupReport(t, sample)
	protect := func(paths string) {
		t.Helper()
		body := fmt.Sprintf("data_dir = %q\n[protect]\npaths = [%s]\n", dataDir, paths)
		if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	protect(`"~/go", "~/projects/old-shop/node_modules/x", "~/Documents/old"`)
	a.send(tea.WindowSizeMsg{Width: 200, Height: 60})
	a.press("3")
	a.shows("Stale build output: 1 project, 30 GiB total, 30 GiB protected, 0 B eligible for cleanup, idle for more than 90 days",
		"30 GiB  412 days idle   protected  ~/Projects/old-shop\n", "Tool caches: 1 folder, 4.0 GiB total, 4.0 GiB protected, 0 B eligible for cleanup",
		"4.0 GiB  protected  ~/go/pkg/mod\n", "User data that may be unused: 1 folder, 9.0 GiB\n", "9.0 GiB  700 days old    ~/Documents/old-videos")
	a.seekRow("go/pkg/mod")
	a.shows("The config protects ~/go.")
	a.hides("Command: ")
	protect("")
	a.press("r")
	a.hides("protected")
	a.seekRow("go/pkg/mod")
	a.shows("Command: go clean -modcache")
	protect(`"~/.go/pkg/mod/keep"`) // which the scan didn't see
	a.press("r")
	a.seekRow("go/pkg/mod")
	a.shows("Tool caches: 1 folder, 4.0 GiB\n", "No cleanup command, because it could also clean ~/.go/pkg/mod/keep, which the config protects.")
	a.hides("Command: ")
	a.hides("protected  ")
}

func TestReports_ProtectedCantBeChecked(t *testing.T) {
	a, dataDir, _ := setupReport(t, sample)
	home := os.Getenv("HOME")
	loop := filepath.Join(home, "Documents")
	body := fmt.Sprintf("data_dir = %q\n[protect]\npaths = [\"~/go/pkg\", \"~/Documents/old-videos\"]\n", dataDir)
	if err := errors.Join(os.Mkdir(filepath.Join(home, "go"), 0), os.Symlink(loop, loop), os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600)); err != nil {
		t.Fatal(err)
	}
	a.send(tea.WindowSizeMsg{Width: 400, Height: 60})
	a.press("3")
	problems := []string{home + "/go/pkg, which the config protects, can't be checked (permission denied). Rows are marked by its name only.",
		loop + "/old-videos, which the config protects, can't be checked (too many levels of symbolic links). Rows are marked by its name only."}
	a.shows(append(problems, "protected  ~/go/pkg/mod", "protected  ~/Documents/old-videos")...)
	a.press("f")
	a.shows(append(problems, "Large old files: ")...)
}
