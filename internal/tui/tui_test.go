package tui

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

const (
	first = `[1,2,{"timestamp":1700000000},[{"name":"/first"},{"name":"top.bin","asize":1,"dsize":4096,"mtime":1690000000},
[{"name":"docs"},{"name":"b.txt","asize":10,"dsize":2048},{"name":"a.txt","asize":3,"dsize":1024,"mtime":1690000000}],
[{"name":"locked","read_error":true}]]]`
	second  = `[1,2,{"timestamp":1710000000},[{"name":"/second"},{"name":"new.bin","dsize":8192}]]`
	hostile = "bad\x1b[2J\r\n\u202egpj.\u200bexe \xff"
)

var clock = time.Unix(1700000000, 0).Add(48 * time.Hour)

// app drives a model the way Bubble Tea does, but in one goroutine.
type app struct {
	*model
	t    *testing.T
	quit bool
}

// setup returns a model whose config, home and data folder are temporary.
func setup(t *testing.T) (a *app, dataDir string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // the last use is only looked up without links on the way
	if err != nil {
		t.Fatal(err)
	}
	dataDir = filepath.Join(dir, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("DISKMAP_CONFIG", write(t, fmt.Sprintf("data_dir = %q\n", dataDir)))
	m := newModel()
	m.now = func() time.Time { return clock }
	m.lastUsed = nil
	m.checkup = func() []doctor.Finding { return []doctor.Finding{{Level: doctor.OK, Subject: "config"}} }
	a = &app{model: m, t: t}
	a.send(tea.WindowSizeMsg{Width: 400, Height: 40})
	return a, dataDir
}

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// add imports an export the way the CLI does.
func add(t *testing.T, dataDir, export string) gduimport.Result {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	res, err := gduimport.Import(t.Context(), gduimport.Request{Path: write(t, export), DataDir: dataDir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (a *app) send(msg tea.Msg) tea.Cmd {
	_, cmd := a.Update(msg)
	return cmd
}

// settle runs cmd and everything that follows from it.
func (a *app) settle(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case nil:
	case tea.QuitMsg:
		a.quit = true
	case tea.BatchMsg:
		for _, c := range msg {
			a.settle(c)
		}
	default:
		a.settle(a.send(msg))
	}
}

var special = map[string]tea.KeyPressMsg{
	"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "tab": {Code: tea.KeyTab}, "backspace": {Code: tea.KeyBackspace},
	"up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown}, "left": {Code: tea.KeyLeft}, "right": {Code: tea.KeyRight},
	"end": {Code: tea.KeyEnd}, "ctrl+c": {Code: 'c', Mod: tea.ModCtrl},
}

func key(name string) tea.KeyPressMsg {
	if k, ok := special[name]; ok {
		return k
	}
	return tea.KeyPressMsg{Code: []rune(name)[0], Text: name}
}

func (a *app) press(keys ...string) {
	for _, k := range keys {
		a.settle(a.send(key(k)))
	}
}

func (a *app) text() string { return ansi.Strip(a.View().Content) }

func (a *app) shows(wants ...string) {
	a.t.Helper()
	for _, want := range wants {
		if !strings.Contains(a.text(), want) {
			a.t.Errorf("screen lacks %q:\n%s", want, a.text())
		}
	}
}

func (a *app) hides(unwanted string) {
	a.t.Helper()
	if strings.Contains(a.text(), unwanted) {
		a.t.Errorf("screen has %q:\n%s", unwanted, a.text())
	}
}

// selectedRow returns the line with the cursor.
func (a *app) selectedRow() string {
	for line := range strings.Lines(a.text()) {
		if strings.HasPrefix(line, ">") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// choose moves the cursor in Browse to the row that ends in name.
func (a *app) choose(name string) {
	a.t.Helper()
	a.press("g")
	for range 1000 {
		if strings.HasSuffix(a.selectedRow(), name) {
			return
		}
		before, _ := a.open.rows()
		_, at := a.open.rows()
		if at == len(before)-1 {
			break
		}
		a.press("down")
	}
	a.t.Fatalf("no row %q:\n%s", name, a.text())
}

// plan enters an export and stops at the confirmation.
func (a *app) plan(export string) {
	a.t.Helper()
	a.press("6", "i")
	a.form.edit("")
	a.send(tea.PasteMsg{Content: write(a.t, export) + "\n"})
	a.press("enter")
	a.shows("Import this export?")
}

// paused is an import that reports what the test sends and then does the real work.
type paused struct {
	calls   atomic.Int64
	ctx     context.Context
	report  func(index.Progress)
	running chan struct{}
	resume  chan struct{}
}

func (a *app) pause() *paused {
	p := &paused{running: make(chan struct{}), resume: make(chan struct{})}
	a.importer = func(ctx context.Context, req gduimport.Request, report func(index.Progress)) (gduimport.Result, error) {
		if p.calls.Add(1) > 1 {
			return gduimport.Result{}, errors.New("a second import ran")
		}
		p.ctx, p.report = ctx, report
		close(p.running)
		<-p.resume
		return gduimport.Import(ctx, req, nil)
	}
	return p
}

// startPaused confirms a plan and returns the command that waits for the next event.
func (a *app) startPaused(export string) (*paused, tea.Cmd) {
	a.t.Helper()
	a.plan(export)
	p := a.pause()
	next := a.send(key("y"))
	<-p.running
	return p, next
}

func current(t *testing.T, dataDir string) string {
	t.Helper()
	to, err := os.Readlink(filepath.Join(dataDir, "current.db"))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dataDir, to)
}

func files(t *testing.T, dir string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestFirstUse_FromBrokenConfigToFileDetails(t *testing.T) {
	a, dataDir := setup(t)
	good := os.Getenv("DISKMAP_CONFIG")
	t.Setenv("DISKMAP_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	fixed := a.checkup
	a.checkup = doctor.Check // it stops at the missing config, before it looks at the system
	a.settle(a.Init())
	a.shows("Problem: ", "Press 5 for Doctor")
	a.press("5")
	a.shows("fail", "there is no config file at", "Copy config.example.toml")

	t.Setenv("DISKMAP_CONFIG", good)
	a.checkup = func() []doctor.Finding {
		if _, err := config.Load(); err != nil {
			t.Error(err)
		}
		return fixed()
	}
	a.press("r")
	a.shows("ok      config")
	a.hides("fail")
	a.press("1")
	a.shows("No scans yet.")
	if got := files(t, dataDir); len(got) != 0 {
		t.Errorf("created %q before any import", got)
	}

	a.plan(first)
	a.shows(dataDir)
	a.press("y")
	a.shows("Import finished: 3 files in 3 folders", "contents of 1 folder that gdu could not read")
	want := add(t, t.TempDir(), first) // the operation the CLI runs
	got := a.job.res
	got.Path, got.File, got.Elapsed, want.Path, want.File, want.Elapsed = "", nil, 0, "", nil, 0
	if !reflect.DeepEqual(got, want) {
		t.Errorf("imported %+v, the CLI imports %+v", got, want)
	}

	a.press("o")
	if a.page != browsePage || a.open.summary.Allocated != want.Allocated || a.open.summary.Files != want.Files {
		t.Fatalf("page %d shows %+v, want %+v", a.page, a.open.summary, want)
	}
	a.choose("docs/")
	a.press("enter")
	a.choose("a.txt")
	row := a.selectedRow()
	a.press("enter")
	a.shows("/first/docs/a.txt", "1.0 KiB", "3 B", "2023-07-2")
	a.press("esc")
	if a.selectedRow() != row {
		t.Errorf("back at %q, want %q", a.selectedRow(), row)
	}
	a.press("1")
	a.shows("(2 days ago)", "7.0 KiB", "3 files in 3 folders", "contents of 1 folder that gdu could not read")
	a.press("2")
	if a.selectedRow() != row {
		t.Errorf("Browse returned to %q, want %q", a.selectedRow(), row)
	}
}

func TestImport_BrowseMeanwhileThenStop(t *testing.T) {
	a, dataDir := setup(t)
	add(t, dataDir, first)
	a.settle(a.Init())
	before, link := files(t, dataDir), current(t, dataDir)

	p, next := a.startPaused(second)
	p.report(index.Progress{Phase: index.Reading, Files: 7})
	next = a.send(next())
	a.press("2")
	a.choose("docs/")
	a.press("right")
	p.report(index.Progress{Phase: index.Reading, Files: 1234, InputBytes: 50, InputSize: 200})
	p.report(index.Progress{Phase: index.Reading, Files: 5678, InputBytes: 50, InputSize: 200}) // must not block
	next = a.send(next())
	a.shows("a.txt", "Import reading: 5,678 files")
	a.press("6", "i")
	a.shows("50 B of 200 B (25%)")
	a.press("x")
	a.shows("Stopping safely")
	close(p.resume)
	a.settle(next)
	a.shows("Import stopped.")
	if got := files(t, dataDir); !slices.Equal(got, before) || current(t, dataDir) != link {
		t.Errorf("data_dir has %q, want %q", got, before)
	}
	a.press("2")
	a.shows("a.txt")
}

func TestImport_FailThenSucceedKeepsHistoryOpen(t *testing.T) {
	a, dataDir := setup(t)
	old := add(t, dataDir, first).Path
	a.settle(a.Init())
	a.plan(`[1,2,{},[{"name":"/r"},{"name":5}]]`)
	a.press("y")
	a.shows("Import failed: ", "near byte")
	if current(t, dataDir) != old {
		t.Error("the failed import changed current.db")
	}
	a.press("n")
	time.Sleep(2 * time.Millisecond)
	a.plan(second)
	a.press("y")
	a.shows("Import finished")
	if a.open.path != old {
		t.Error("the import replaced the open scan")
	}
	a.press("1")
	a.shows("older scan", "/first", "Press o to open it")
	a.press("r")
	if a.open.path != old {
		t.Error("refreshing replaced the open scan")
	}

	for range 2 { // both are scan 1 in their own index, so only the path tells them apart
		a.press("4", "g", "enter")
		if a.page != browsePage || a.open.path != current(t, dataDir) {
			t.Fatalf("page %d, open %s", a.page, a.open.path)
		}
		a.shows("new.bin", "(latest)")
		a.press("4", "end", "enter")
		if a.open.path != old {
			t.Fatalf("open %s, want %s", a.open.path, old)
		}
		a.shows("top.bin", "(older scan)")
	}
}

func TestImport_StartsOnce(t *testing.T) {
	a, _ := setup(t)
	calls := a.pause()
	a.press("6", "i")
	a.send(tea.PasteMsg{Content: write(t, first)})
	check := a.send(key("enter"))
	again := a.send(key("enter"))
	a.settle(check)
	if a.form.plan != nil {
		t.Error("an outdated check was accepted")
	}
	a.settle(again)
	a.press("enter", "enter")
	if a.job != nil {
		t.Fatal("started without y")
	}
	next := a.send(key("y"))
	j := a.job
	if a.send(key("y")) != nil || a.job != j {
		t.Error("a second y started another import")
	}
	<-calls.running
	close(calls.resume)
	a.settle(next)
	if n := calls.calls.Load(); n != 1 || j.err != nil {
		t.Errorf("%d imports ran, err = %v", n, j.err)
	}
}

func TestImport_EditingAfterCheckNeedsNewCheck(t *testing.T) {
	a, _ := setup(t)
	a.press("6", "i")
	a.send(tea.PasteMsg{Content: write(t, first)})
	check := a.send(key("enter"))
	a.press("2")
	a.settle(check)
	if a.form.plan != nil {
		t.Error("the check of the old path was accepted for the new one")
	}
	a.press("enter")
	a.shows("Problem: ", "no such file")
}

func TestImport_RefusesWhatCannotBeStopped(t *testing.T) {
	a, _ := setup(t)
	a.press("6", "i")
	a.send(tea.PasteMsg{Content: os.DevNull})
	a.press("enter")
	a.shows("is not a regular file")
}

func TestStop_AtTheFinalizingBoundary(t *testing.T) {
	for name, tc := range map[string]struct {
		stopFirst bool
		want      string
	}{
		"stop after finalizing began":        {false, "can't be stopped"},
		"finalizing began before the screen": {true, "came too late"},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir := setup(t)
			a.plan(first)
			// Import ignores the context once it is finalizing.
			var ctx context.Context
			proceed := make(chan struct{})
			a.importer = func(c context.Context, req gduimport.Request, report func(index.Progress)) (gduimport.Result, error) {
				ctx = c
				report(index.Progress{Phase: index.Finalizing})
				<-proceed
				return gduimport.Import(context.Background(), req, nil)
			}
			next := a.send(key("y"))
			if tc.stopFirst {
				a.press("x")
			}
			next = a.send(next())
			if !tc.stopFirst {
				a.press("x")
				if ctx.Err() != nil {
					t.Error("cancelled while finalizing")
				}
			}
			a.shows(tc.want)
			close(proceed)
			a.settle(next)
			a.shows("Import finished")
			a.hides("Import stopped")
			if tc.stopFirst {
				a.shows("came too late")
			}
			if a.job.res.Path != current(t, dataDir) {
				t.Errorf("reported %s", a.job.res.Path)
			}
		})
	}
}

func TestQuit_WaitsForTheImport(t *testing.T) {
	for _, phase := range []index.Phase{index.Reading, index.Finalizing} {
		t.Run(string(phase), func(t *testing.T) {
			a, _ := setup(t)
			p, next := a.startPaused(first)
			p.report(index.Progress{Phase: phase})
			next = a.send(next())
			a.press("ctrl+c")
			a.shows("esc  stay")
			a.press("esc")
			if a.quit || a.asking || p.ctx.Err() != nil {
				t.Fatal("esc did not leave the import alone")
			}
			a.press("q", "q", "enter")
			if a.quit || a.leaving {
				t.Fatal("quit without a choice")
			}
			a.press("x")
			a.shows("diskmap quits as soon as")
			if a.quit {
				t.Fatal("quit before the import ended")
			}
			if stopped := p.ctx.Err() != nil; stopped != (phase == index.Reading) {
				t.Errorf("cancelled = %v", stopped)
			}
			close(p.resume)
			a.settle(next)
			if !a.quit || !a.job.finished {
				t.Error("did not quit once the import ended")
			}
			want := "Import stopped."
			if phase == index.Finalizing {
				want = "Import finished"
			}
			if got := a.job.outcome()[0]; !strings.HasPrefix(got, want) {
				t.Errorf("outcome = %q, want %q", got, want)
			}
		})
	}
}

func TestRun_SignalWaitsForTheImport(t *testing.T) {
	a, dataDir := setup(t)
	a.plan(first)
	p := a.pause()
	a.send(key("y"))
	<-p.running
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-p.ctx.Done()
		time.Sleep(20 * time.Millisecond)
		close(p.resume)
	}()
	cancel()
	var out bytes.Buffer
	err := run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	if err == nil || !strings.Contains(out.String(), "Import stopped.") {
		t.Errorf("err = %v, output %q", err, out.String())
	}
	if got := files(t, dataDir); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

func TestRun_CrashIsAnError(t *testing.T) {
	a, _ := setup(t)
	a.importer = func(context.Context, gduimport.Request, func(index.Progress)) (gduimport.Result, error) {
		panic("boom")
	}
	a.plan(first)
	a.press("y")
	a.shows("Import failed: the import crashed: boom")

	a.page = pages // there is no such page, so drawing it panics
	var out bytes.Buffer
	if err := run(t.Context(), func() {}, a.model, &out, tea.WithInput(nil), tea.WithOutput(&out)); !errors.Is(err, tea.ErrProgramPanic) {
		t.Errorf("err = %v", err)
	}
}

func TestLateReplies_AreDropped(t *testing.T) {
	a, dataDir := setup(t)
	add(t, dataDir, first)
	oldList := a.Init()()
	add(t, dataDir, second)
	a.settle(a.refresh())
	a.settle(a.send(oldList))
	if len(a.scans) != 2 {
		t.Errorf("an old list replaced the new one: %d scans", len(a.scans))
	}

	slow, quick := a.openScan(a.scans[1].Path), a.openScan(a.scans[0].Path)
	a.settle(quick)
	late := slow().(openedMsg)
	a.settle(a.send(late))
	if a.open.path != a.scans[0].Path {
		t.Error("an old request replaced the open scan")
	}
	if _, err := late.reader.Children(t.Context(), 0, index.BySize, 0, 1); err == nil {
		t.Error("the unused reader is still open")
	}

	docs := a.open.root.kids[0]
	bySize, byName := a.open.load(docs, 0, pageSize), a.open.load(docs, 0, 1)
	a.settle(byName)
	a.settle(bySize)
	if docs.cancel != nil || docs.err != nil || docs.all {
		t.Errorf("an old page changed the folder: %+v", docs)
	}

	old := &job{done: make(chan struct{}), progress: index.Progress{Files: 1}}
	close(old.done)
	a.job = &job{finished: true, res: gduimport.Result{Path: "new"}}
	a.asking = true
	if a.send(progressMsg{old, index.Progress{Files: 9}}) != nil || a.send(endedMsg{old}) != nil || !a.asking {
		t.Error("an old import changed the state")
	}
	if a.send(progressMsg{a.job, index.Progress{Files: 9}}) != nil || a.job.progress.Files != 0 {
		t.Error("progress was accepted after the result")
	}
	if a.send(endedMsg{a.job}) != nil {
		t.Error("the result was handled twice")
	}
}

func TestHistory_UnreadableScanKeepsTheOpenOne(t *testing.T) {
	a, dataDir := setup(t)
	good := add(t, dataDir, first).Path
	if err := os.WriteFile(filepath.Join(dataDir, "index-20000101-000000.000.db"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.settle(a.Init())
	a.press("4", "end")
	a.shows("Can't be read", "index-20000101-000000.000.db")
	a.press("enter")
	a.shows("This scan can't be opened: ")
	if a.open.path != good || a.page != historyPage {
		t.Errorf("open %s on page %d", a.open.path, a.page)
	}
	if err := os.Rename(good, good+".gone"); err != nil {
		t.Fatal(err)
	}
	a.press("r", "1")
	a.shows("/first", "7.0 KiB")
}

func TestBrowse_PagesAndOrder(t *testing.T) {
	a, dataDir := setup(t)
	var b strings.Builder
	b.WriteString(`[1,2,{},[{"name":"/r"},[{"name":"sub"},{"name":"inner"}]`)
	const n = pageSize + 50
	for i := range n {
		fmt.Fprintf(&b, `,{"name":"f%03d","dsize":%d}`, i, 512*(i+1))
	}
	b.WriteString("]]")
	add(t, dataDir, b.String())
	a.settle(a.Init())
	a.press("2")
	root := a.open.root.kids[0]
	if len(root.kids) != pageSize || root.kids[0].Name != fmt.Sprintf("f%03d", n-1) {
		t.Fatalf("first page has %d entries from %q", len(root.kids), root.kids[0].Name)
	}
	a.press("end")
	a.shows("> ", "200 shown. Enter loads more.")
	a.press("enter")
	if len(root.kids) != n+1 || !root.all || a.open.sel != root.kids[pageSize] || a.open.note {
		t.Fatalf("%d entries, selected %q", len(root.kids), a.open.sel.Name)
	}
	seen := map[string]bool{}
	for _, k := range root.kids {
		seen[k.Name] = true
	}
	if len(seen) != n+1 {
		t.Errorf("%d different names, want %d", len(seen), n+1)
	}

	a.choose("sub/")
	a.press("right", "right")
	if a.open.sel.Name != "inner" {
		t.Fatalf("selected %q", a.open.sel.Name)
	}
	inner := a.open.sel
	a.press("s", "s")
	if root.kids[0].Name != "f000" || a.open.sel != root || !inner.parent.open {
		t.Errorf("by name: first %q, selected %q", root.kids[0].Name, a.open.sel.Name)
	}
	a.choose("inner")
	a.press("left")
	if a.open.sel.Name != "sub" {
		t.Errorf("left went to %q", a.open.sel.Name)
	}
}

func TestBrowse_ClosingAFolderCancelsItsLoad(t *testing.T) {
	a, dataDir := setup(t)
	add(t, dataDir, first)
	a.settle(a.Init())
	a.press("2")
	a.choose("docs/")
	docs := a.open.sel
	load := a.send(key("enter"))
	a.shows("Loading…")
	a.press("enter")
	msg := load().(pageMsg)
	if !errors.Is(msg.err, context.Canceled) {
		t.Errorf("err = %v, want it cancelled", msg.err)
	}
	a.settle(a.send(msg))
	if docs.err != nil || docs.cancel != nil {
		t.Errorf("folder = %+v", docs)
	}
	a.press("enter")
	a.shows("b.txt")
}

func TestScreen_FitsAndIsSafe(t *testing.T) {
	a, dataDir := setup(t)
	name := strings.Repeat("long", 60)
	add(t, dataDir, fmt.Sprintf(`[1,2,{},[{"name":"/root \u001b[2J"},{"name":"%s","dsize":4096},{"name":%q},{"name":"%s"}]]`,
		"bad\\u001b[2J\\r\\n\\u202egpj.\\u200bexe", name, "raw \xff"))
	a.settle(a.Init())
	a.findings = []doctor.Finding{{Level: doctor.Fail, Subject: hostile, Message: hostile, Fix: strings.Repeat("fix ", 50)}}
	states := map[string]func(){
		"home":    func() { a.press("1") },
		"browse":  func() { a.press("2"); a.choose("exe") },
		"details": func() { a.press("2"); a.choose("exe"); a.press("i") },
		"history": func() { a.press("4") },
		"doctor":  func() { a.press("5") },
		"form":    func() { a.press("6", "i"); a.form.edit(hostile); a.form.err = errors.New(hostile) },
		"plan":    func() { a.press("6"); a.form.plan = &plan{export: gduimport.Request{Path: hostile, DataDir: hostile}} },
		"running": func() {
			a.press("6")
			a.job = &job{plan: plan{export: gduimport.Request{Path: hostile, DataDir: hostile}}}
		},
		"choice":    func() { a.press("6"); a.form.err = errors.New(hostile) },
		"scan plan": func() { a.press("6"); a.form.plan = hostilePlan() },
		"scanning":  func() { a.press("6"); a.job = &job{plan: *hostilePlan()} },
		"scanned": func() {
			a.press("6")
			a.job = &job{plan: *hostilePlan(), finished: true, missing: map[index.Reason]int64{hostile: 1},
				res: index.Built{Warnings: 2, Unreadable: []string{hostile}, Result: index.Result{Path: hostile}}}
		},
		"coverage": func() {
			a.press("1")
			a.open.summary.Scope = &index.Scope{Exclude: []string{hostile}}
			a.open.summary.Missing[hostile], a.open.summary.Source = 1, "walk"
		},
		"asking":  func() { a.job = &job{}; a.asking = true },
		"leaving": func() { a.job = &job{}; a.leaving = true },
		"failed":  func() { a.press("6"); a.job = &job{finished: true, err: errors.New(hostile)} },
		"marked": func() {
			a.press("4")
			a.mark = &a.scans[0]
			a.scans = append(a.scans, scan{err: errors.New(hostile)})
		},
		"comparing":  func() { a.press("4"); a.compare(diff.Input{Path: hostile}, diff.Input{Path: hostile}) },
		"no result":  func() { a.press("4"); a.settle(a.compare(diff.Input{Path: hostile}, diff.Input{Path: hostile})) },
		"comparison": func() { compareHostile(a, t); a.press("g") },
		"added row":  func() { compareHostile(a, t); a.press("g", "down", "down") },
		"unknown row": func() {
			compareHostile(a, t)
			a.press("end")
			a.shows(`index: bad\x1b`, `New scan, excluded: bad\x1b[2J`, `New scan, missing: contents of 2 folders bad\x1b[2J`)
		},
		"saved plans":   func() { a.checkHostile(); a.dropCheck() },
		"plan check":    func() { a.checkHostile() },
		"checking plan": func() { a.checkHostile(); a.applying.check.lines = nil },
		"refused plan": func() {
			a.checkHostile()
			a.applying.check.lines = problem(apply.Explain(context.Background(), "", moves.Refused{hostile}))
		},
		"copy question":       func() { a.checkHostile(); a.press("c") },
		"copy starts":         func() { a.copyHostile(runProgress{}) },
		"copying":             func() { a.copyHostile(hostileProgress(apply.Copying)) },
		"copying, other page": func() { a.copyHostile(hostileProgress(apply.Copying)); a.press("6") },
		"copy stops":          func() { a.copyHostile(hostileProgress(apply.Reading)); a.run.stopping = true },
		"copy, asking":        func() { a.copyHostile(hostileProgress(apply.Copying)); a.asking = true },
		"copy, leaving":       func() { a.copyHostile(hostileProgress(apply.Started)); a.leaving = true },
		"copy ended": func() {
			a.copyHostile(runProgress{})
			left := hostileProgress(apply.Started).Entry
			lines, err := apply.Result{Notes: []string{hostile}, Before: hostileMoves(), Left: []moves.Entry{left}}.Lines(context.Background(), "/", errors.New(hostile))
			a.run.finished, a.run.lines = true, append(lines, problem(err)...)
		},
		"removal question":      func() { a.checkHostile(); a.press("D") },
		"removal question, end": func() { a.checkHostile(); a.press("D", "end") },
		"removal starts":        func() { a.removeHostile(runProgress{}) },
		"removing":              func() { a.removeHostile(hostileProgress(apply.Removing)) },
		"removing, other page":  func() { a.removeHostile(hostileProgress(apply.Reading)); a.press("6") },
		"removal stops":         func() { a.removeHostile(hostileProgress(apply.Removed)); a.run.stopping = true },
		"removal, asking":       func() { a.removeHostile(hostileProgress(apply.Removing)); a.asking = true },
		"removal, leaving":      func() { a.removeHostile(hostileProgress(apply.Started)); a.leaving = true },
		"removal ended": func() {
			a.removeHostile(runProgress{})
			all := []apply.Originals{{Move: hostileMoves()[0], Removed: transfer.Removed{Files: 1, Stayed: []string{hostile}}, Begun: true, Err: errors.New(hostile)}}
			lines, err := apply.Removal{Before: hostileMoves(), Gone: all, Left: all}.Lines(context.Background(), "/", errors.New(hostile))
			a.run.finished, a.run.lines = true, append(lines, problem(err)...)
		},
		"moving":         func() { a.moveHostile(hostileProgress(apply.Copying)) },
		"move stops":     func() { a.moveHostile(hostileProgress(apply.Reading)); a.run.stopping = true },
		"move, asking":   func() { a.moveHostile(runProgress{stage: rechecking}); a.asking = true },
		"move, leaving":  func() { a.moveHostile(runProgress{stage: deleting}); a.leaving = true },
		"move, checking": func() { a.moveHostile(runProgress{stage: rechecking}); a.press("1") },
		"move ended": func() {
			a.moveHostile(runProgress{})
			res := apply.Result{Notes: []string{hostile}, Copied: []moves.Entry{hostileProgress(apply.Started).Entry}}
			after := apply.Checked{Notes: []string{hostile}, Removable: hostileMoves()}
			lines, err := a.run.move(context.Background(), apply.Request{}, checkResult{},
				func(context.Context, apply.Request, string) (apply.Result, error) { return res, nil }, fake(after, errors.New(hostile)), nil)
			a.run.finished, a.run.lines = true, append(lines, problem(err)...)
		},
		"notice": func() { a.press("1"); a.notice = clean(strings.Repeat(hostile, 20)) },
		"help":   func() { a.press("1", "?") },
	}
	for state, enter := range states {
		t.Run(state, func(t *testing.T) {
			a.job, a.asking, a.leaving, a.help, a.form = nil, false, false, false, form{}
			a.dropComparison()
			a.mark, a.applying, a.run = nil, nil, nil
			a.page, a.open.inspect = homePage, false
			a.send(tea.WindowSizeMsg{Width: 200, Height: 60})
			enter()
			for _, size := range [][2]int{{200, 60}, {80, 24}, {40, 8}, {30, 8}, {20, 5}, {10, 3}, {1, 1}} {
				a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				lines := strings.Split(a.text(), "\n")
				if len(lines) > size[1] {
					t.Errorf("%v: %d lines", size, len(lines))
				}
				for _, line := range lines {
					if ansi.StringWidth(line) > size[0] {
						t.Errorf("%v: too wide: %q", size, line)
					}
					if strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) || strings.ContainsRune(line, '\ufffd') && state != "browse" {
						t.Errorf("%v: unsafe line %q", size, line)
					}
				}
				if (state == "browse" || strings.HasSuffix(state, " row") || state == "comparison") && size[1] >= 3 && !strings.Contains(a.text(), ">") {
					t.Errorf("%v: the selected row is not visible:\n%s", size, a.text())
				}
			}
		})
	}
}

// compareHostile shows a comparison that has unsafe names in every place.
func compareHostile(a *app, t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := func(name string) string { return "/r/" + hostile + name }
	before := walked(t, dir, scanEnd, map[string]int64{path("both/x"): 1, path("odd/"): 0})
	after := walked(t, dir, scanEnd, map[string]int64{path("both/x"): 2, path("odd/x"): 1, path("new/x"): 9, path("odd2/"): 0, path("odd3/"): 0})
	for _, path := range []string{before, after} {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`UPDATE skipped SET reason = ?; UPDATE scans SET source = ?`, hostile, hostile)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
	}
	a.press("4")
	a.settle(a.compare(diff.Input{Path: before}, diff.Input{Path: after}))
	c := a.comparison.result
	c.Old.Roots, c.OnlyNew, c.Roots[0].Path = []string{hostile}, []string{hostile}, hostile
	c.Warnings, c.New.Scope.Exclude = append(c.Warnings, hostile), []string{hostile}
}

func TestScreen_ScrollsOnASmallTerminal(t *testing.T) {
	a, dataDir := setup(t)
	path := add(t, dataDir, first).Path
	a.settle(a.Init())
	a.send(tea.WindowSizeMsg{Width: 40, Height: 6})
	a.hides(filepath.Base(path)[:10])
	a.press("end")
	last := a.text()
	a.press("down")
	if a.text() != last {
		t.Error("scrolled past the end")
	}
	a.press("up")
	if a.text() == last {
		t.Error("up did nothing right after the end")
	}
	a.send(tea.WindowSizeMsg{Width: 400, Height: 40})
	a.shows("Selected scan", filepath.Base(path))
}

// The year is checked with its dash, because the random name of the temp folder can have the digits.
func TestUnknowns_AreNotZero(t *testing.T) {
	a, dataDir := setup(t)
	res := add(t, dataDir, `[1,2,{},[{"name":"/r"},{"name":"f","dsize":512}]]`)
	makeOld(t, res.Path)
	a.settle(a.Init())
	a.shows("date unknown", "not recorded in this index")
	a.hides("1970-")
	a.hides(" 0 folders")
	a.press("4")
	a.shows("date unknown")
	a.press("2")
	a.choose(" f")
	a.shows("unknown")
	a.press("enter")
	a.shows("Modified     unknown")
	a.hides("1970-")
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"plain é 日本 👍":   "plain é 日本 👍",
		hostile:          `bad\x1b[2J\r\n\u202egpj.\u200bexe \xff`,
		"\u2066a\u2028":  `\u2066a\u2028`,
		"\x00\x7f\u009b": `\x00\x7f\u009b`,
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

// flat returns an export of n files whose order by size is the reverse of those by date and by name.
func flat(n int) string {
	var b strings.Builder
	b.WriteString(`[1,2,{},[{"name":"/r"}`)
	for i := range n {
		fmt.Fprintf(&b, `,{"name":"f%05d","dsize":%d,"mtime":%d}`, i, 512*(i+1), i+1)
	}
	return b.String() + "]]"
}

func TestImport_LateOpenKeepsTheNextJob(t *testing.T) {
	a, dataDir := setup(t)
	add(t, dataDir, first) // with a scan open already, the new one opens only on request
	a.settle(a.Init())
	time.Sleep(2 * time.Millisecond)
	a.plan(second)
	a.press("y")
	opening := a.send(key("o"))
	a.press("n")
	p, _ := a.startPaused(first)
	running := a.job
	a.press("q")
	a.settle(opening)
	if a.job != running || a.page != newPage {
		t.Error("the running import was dropped")
	}
	a.shows("The import is still running.")
	close(p.resume)
	<-running.done
}

func TestBrowse_SortThenCollapseMixesNoOrders(t *testing.T) {
	const n = pageSize + 50
	a, dataDir := setup(t)
	add(t, dataDir, flat(n))
	a.settle(a.Init())
	a.press("2", "g")
	reload := a.send(key("s"))
	a.press("left")
	a.settle(reload)
	a.press("enter", "end", "enter")
	names := map[string]bool{}
	for _, k := range a.open.root.kids[0].kids {
		names[k.Name] = true
	}
	if len(names) != n {
		t.Errorf("%d different files are listed, want %d", len(names), n)
	}
}

func TestBrowse_FailedSortLoadsAgain(t *testing.T) {
	for _, n := range []int{20, pageSize + 50} {
		a, dataDir := setup(t)
		add(t, dataDir, flat(n))
		a.settle(a.Init())
		a.press("2", "g", "down")
		good := a.open.reader
		broken, err := index.Open(a.open.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = broken.Close()
		a.open.reader = broken
		a.press("s")
		a.shows("Can't read this folder.")
		a.open.reader = good
		a.press("g", "enter", "end", "enter")
		names := map[string]bool{}
		for _, k := range a.open.root.kids[0].kids {
			names[k.Name] = true
		}
		if len(names) != n {
			t.Errorf("%d different files are listed, want %d", len(names), n)
		}
	}
}

// dated has the same order by size and by name, and another one by date.
func dated() string {
	return homeExport(
		gduFolder("a-docs", gduFile("new.txt", 1, 5), gduFile("old.txt", 0.5, 800), gduFile("tie-large", 0.4, 90), gduFile("tie-small", 0.3, 90)),
		gduFile("b-video.mov", 1, 400),
		`{"name":"c-undated","dsize":4096}`,
		gduFolder("d-empty", `{"name":"undated"}`))
}

// kidNames returns what a folder shows, in order.
func kidNames(n *node) (names []string) {
	for _, k := range n.kids {
		names = append(names, k.Name)
	}
	return names
}

func TestBrowse_SortsByDate(t *testing.T) {
	a, _, _ := setupReport(t, dated)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 14})
	a.press("2")
	top := a.open.root.kids[0]
	want := func(order string, names ...string) {
		t.Helper()
		if got := kidNames(top); !slices.Equal(got, names) {
			t.Errorf("by %s: %q, want %q", order, got, names)
		}
		a.shows("s sort (by "+order+")", "q quit")
		if a.open.sel != top || a.open.note {
			t.Errorf("by %s: the cursor is at %q", order, a.selectedRow())
		}
	}
	want("size", "a-docs", "b-video.mov", "c-undated", "d-empty")
	t.Logf("by size:\n%s", a.text())

	a.press("end", "s")
	want("date", "b-video.mov", "a-docs", "c-undated", "d-empty")
	t.Logf("by date:\n%s", a.text())
	a.choose("a-docs/")
	a.shows(date(time.Unix(scanEnd-5*24*60*60, 0)) + "    + a-docs/") // of its newest file
	a.press("enter")
	if got, want := kidNames(a.open.sel), []string{"old.txt", "tie-large", "tie-small", "new.txt"}; !slices.Equal(got, want) {
		t.Errorf("in a folder: %q, want %q", got, want)
	}
	a.press("left", "1", "2")
	a.shows("s sort (by date)")
	a.choose("c-undated")
	if !strings.Contains(a.selectedRow(), "unknown") {
		t.Errorf("no word about the unknown date: %q", a.selectedRow())
	}

	a.press("s")
	want("name", "a-docs", "b-video.mov", "c-undated", "d-empty")
	a.press("s")
	want("size", "a-docs", "b-video.mov", "c-undated", "d-empty")
}

func TestBrowse_SortGoesToTheTopOfSeveralRoots(t *testing.T) {
	a, dataDir := setup(t)
	w, err := index.Create(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"/large", "/old"} {
		id := int64(i + 1)
		err = errors.Join(err, w.AddDir(index.Dir{ID: id, Name: name}),
			w.AddFile(index.File{Dir: id, Name: "f", Allocated: 4096 / id, Mtime: scanEnd / id}))
	}
	_, finish := w.Finish(index.Scan{Source: "walk", Roots: []string{"/large", "/old"}, FinishedAt: scanEnd, Scope: &index.Scope{}})
	if err := errors.Join(err, finish); err != nil {
		t.Fatal(err)
	}
	a.settle(a.Init())
	a.press("2", "end")
	for _, want := range []string{"/old", "/large"} {
		if a.press("s"); a.open.sel.Name != want || a.open.sel != a.open.root.kids[0] {
			t.Errorf("by %s: selected %q, want %q", orderNames[a.open.by], a.open.sel.Name, want)
		}
	}

	// Once the user has gone on, the reply leaves the cursor where it is.
	for _, next := range []string{"i", "e", "right"} {
		for a.open.by != index.BySize {
			a.press("s")
		}
		reload := a.send(key("s"))
		a.press(next)
		a.settle(reload)
		if a.open.root.kids[0].Name != "/old" || a.open.sel.Name != "/large" {
			t.Errorf("%s: selected %q above %q", next, a.open.sel.Name, a.open.root.kids[0].Name)
		}
		switch next {
		case "i":
			a.shows("Path         /large")
			a.press("esc")
		case "e":
			a.shows("Would free about")
		}
	}
}

func TestBrowse_DatesFitTheScreen(t *testing.T) {
	a, _, _ := setupReport(t, dated)
	a.press("2", "s")
	for _, width := range []int{40, 80} {
		a.send(tea.WindowSizeMsg{Width: width, Height: 14})
		a.shows(date(time.Unix(scanEnd-400*24*60*60, 0))+"      b-video", "unknown         c-undated")
	}
}

func TestBrowse_SortIsInTheHelp(t *testing.T) {
	a, _ := setup(t)
	a.send(tea.WindowSizeMsg{Width: 200, Height: 100})
	a.press("2", "?")
	a.shows("s                    sort by size, by date with the longest unchanged first, or by name",
		"A scan doesn't record when a file was last opened.")
}

func TestBrowse_NothingMoreKeepsTheCursor(t *testing.T) {
	a, dataDir := setup(t)
	add(t, dataDir, flat(pageSize))
	a.settle(a.Init())
	a.press("2", "end", "enter")
	if !strings.HasSuffix(a.selectedRow(), "f00000") {
		t.Errorf("selected %q, want the last file", a.selectedRow())
	}
}

// makeOld turns an index into one of version 1, which doesn't record what is missing.
func makeOld(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`DROP TABLE skipped; ALTER TABLE scans DROP COLUMN exclude;
		ALTER TABLE scans DROP COLUMN one_filesystem; PRAGMA user_version=1`); err != nil {
		t.Fatal(err)
	}
}

func TestBrowse_UnreadableFolderIsNotCalledEmpty(t *testing.T) {
	for name, tc := range map[string]struct {
		old       bool
		row, want string
	}{
		"current index": {false, "locked/ (could not be read)", "Contents missing or incomplete: could not be read"},
		"older index":   {true, "locked/", "Nothing recorded here: empty, or not readable during the scan"},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir := setup(t)
			res := add(t, dataDir, first)
			if tc.old {
				makeOld(t, res.Path)
			}
			a.settle(a.Init())
			a.press("2")
			a.choose(tc.row)
			a.press("right")
			a.shows(tc.want)
		})
	}
}

// A folder that was read in part has children and still needs the note.
func TestNoteText_SaysWhatIsMissing(t *testing.T) {
	recorded := index.Summary{Scope: &index.Scope{}, Missing: map[index.Reason]int64{}}
	top := &node{}
	for _, tc := range []struct {
		n    node
		s    index.Summary
		want string
	}{
		{node{parent: top, all: true}, recorded, "This folder is empty."},
		{node{parent: top, all: true}, index.Summary{Scope: &index.Scope{Exclude: []string{"/x"}}}, "empty, or holds only excluded files"},
		{node{parent: top, all: true}, index.Summary{Missing: map[index.Reason]int64{}}, "empty, or left out by gdu"},
		{node{parent: top, all: true, kids: []*node{{}}, Entry: index.Entry{Missing: index.Unreadable}}, recorded, "could not be read"},
		{node{parent: top, all: true, Entry: index.Entry{Missing: index.Excluded}}, recorded, "excluded from the scan"},
		{node{parent: top, all: true, kids: []*node{{}}, Entry: index.Entry{Missing: index.ExcludedFiles}}, recorded, "partly excluded"},
	} {
		if got := noteText(&tc.n, tc.s); !strings.Contains(got, tc.want) {
			t.Errorf("note %q, want %q", got, tc.want)
		}
	}
}
