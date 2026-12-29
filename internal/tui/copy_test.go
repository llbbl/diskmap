package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/walk"
)

// pausedCopy is a copy that ends as the test says.
type pausedCopy struct {
	calls   int
	ctx     context.Context
	req     apply.Request
	code    string
	running chan struct{}
	resume  chan struct{}
	res     apply.Result
	err     error
}

// setupCopy shows the check of a plan that can be copied, and returns its approval code.
func setupCopy(t *testing.T) (a *app, p *pausedCopy, path, code string) {
	t.Helper()
	a, dir := setupApply(t, "a.json")
	res, volume := everything(os.Getenv("HOME"))
	a.checker, a.volume, a.lastUsed = fake(res, nil), volume, longAgo
	p = &pausedCopy{running: make(chan struct{}, 9), resume: make(chan struct{})}
	a.copier = func(ctx context.Context, req apply.Request, code string) (apply.Result, error) {
		if p.calls++; p.calls > 1 {
			return p.res, errors.New("another copy ran")
		}
		p.ctx, p.req, p.code = ctx, req, code
		p.running <- struct{}{}
		<-p.resume
		return p.res, p.err
	}
	a.press("enter")
	a.send(tea.WindowSizeMsg{Width: 400, Height: 60})
	path = dir + "/a.json"
	return a, p, path, codeOf(t, path)
}

func codeOf(t *testing.T, path string) string {
	t.Helper()
	file, err := moves.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return file.Code
}

func (a *app) typeText(text string) { a.press(strings.Split(text, "")...) }

// startCopying types the code and returns the command that waits for the next event.
func (a *app) startCopying(p *pausedCopy, code string) tea.Cmd {
	a.t.Helper()
	a.press("c")
	a.typeText(code)
	next := a.send(key("enter"))
	receive(a.t, p.running)
	return next
}

func entry(name string) moves.Entry {
	return moves.Entry{ID: name, Source: os.Getenv("HOME") + "/Documents/" + name, Destination: "/mnt/archive/" + name, Kind: moves.Folder, Logical: 4 << 20}
}

// partly is a run that copied one entry and failed at the next one.
func partly() (apply.Result, error) {
	return apply.Result{Notes: []string{"a staged copy stays"}, Copied: []moves.Entry{entry("tapes")}, Left: []moves.Entry{entry("photos"), entry("films")},
		Before: []record.Move{{Source: "/home/me/old", Destination: "/mnt/archive/old", Kind: moves.Folder, State: record.Verified}}}, errors.New("the drive is full")
}

func TestCopy_OnlyTheExactCodeStarts(t *testing.T) {
	a, p, path, code := setupCopy(t)
	upper := strings.ToUpper(code)
	if upper == code {
		t.Fatalf("%s has no letter", code)
	}
	removal := "0123456789ab"
	close(p.resume) // a copy that shouldn't start ends at once
	for _, typed := range []string{"123456789012", code[:11], code[1:], code + "0", " " + code, code + " ", upper, removal, "q?1r"} {
		a.press("c")
		a.typeText(typed)
		a.shows("> " + typed + "_")
		a.press("enter")
		a.shows("Problem: that isn't the approval code, so nothing was copied.", "> "+typed+"_")
		a.press("backspace")
		a.hides("Problem: ")
		a.press("esc")
		a.shows("Press c to copy")
	}
	a.press("c", "enter")
	a.shows("> _")
	a.hides("Problem: ")
	a.press("esc")

	if err := os.WriteFile(path, []byte(`{"format": 2, "entries": [{"id": "3"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.press("r", "c")
	a.shows(codeOf(t, path))
	a.typeText(code)
	a.press("enter")
	a.shows("Problem: that isn't the approval code")
	if a.copying != nil || p.calls != 0 {
		t.Errorf("%d copies started", p.calls)
	}
}

func TestCopy_StartsOneRunLikeTheCommand(t *testing.T) {
	a, p, path, code := setupCopy(t)
	next := a.startCopying(p, code)
	for _, k := range []string{"enter", "c", "enter", "y"} {
		if a.send(key(k)) != nil {
			t.Errorf("%q did something during the copy", k)
		}
	}
	want, err := apply.NewRequest(t.Context(), path, longAgo, a.volume) // as cmd/diskmap does
	if err != nil {
		t.Fatal(err)
	}
	got := p.req
	if got.Progress == nil || p.code != code {
		t.Errorf("no progress, or code %q", p.code)
	}
	for _, f := range [][2]any{{got.LastUsed, want.LastUsed}, {got.Volume, want.Volume}} {
		if reflect.ValueOf(f[0]).Pointer() != reflect.ValueOf(f[1]).Pointer() {
			t.Error("another lookup")
		}
	}
	got.Progress, got.LastUsed, got.Volume, want.LastUsed, want.Volume = nil, nil, nil, nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("request %+v, want %+v", got, want)
	}
	close(p.resume)
	a.settle(next)
	if p.calls != 1 {
		t.Errorf("%d copies", p.calls)
	}
}

// The checks before a copy belong to apply.Run, so a file that changed after the one on the screen must reach it.
func TestCopy_FileChangedAfterTheCheck(t *testing.T) {
	a, _, path, code := setupCopy(t)
	a.copier = apply.Run
	if err := os.WriteFile(path, []byte(`{"format": 2, "entries": [{"id": "3"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, os.Getenv("HOME"))
	a.press("c")
	a.typeText(code)
	a.press("enter")
	a.shows("Problem: nothing was copied: the code doesn't approve this file as it is now")
	if after := snapshot(t, os.Getenv("HOME")); !reflect.DeepEqual(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestCopy_NoOtherKeyStarts(t *testing.T) {
	a, p, _, code := setupCopy(t)
	close(p.resume)
	keys := []string{"enter", "y", " ", "d", "f", "p", "s", "x", "o", "i", "n", "esc", "right", "a", "ctrl+u"}
	a.typeText(code)
	a.press("enter", "y")
	for _, page := range []string{"1", "2", "3", "4", "5", "6"} {
		for _, k := range keys {
			a.press("esc", page)
			a.press(k)
			a.typeText(code)
			a.press("enter")
		}
	}
	a.press("esc", "esc", "3", "a", "enter", "c")
	a.shows("To start, type the approval code: " + code)
	a.settle(a.send(tea.PasteMsg{Content: code}))
	a.shows("> _")
	a.press("enter")
	a.typeText("12")
	if a.page != reportsPage {
		t.Errorf("a digit led to page %d", a.page)
	}
	a.press("tab", "3")
	a.shows("Press c to copy") // the field is gone with what was typed
	a.press("c")
	a.shows("> _")
	if a.copying != nil || p.calls != 0 {
		t.Errorf("%d copies", p.calls)
	}
}

func TestCopy_NeedsACode(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	res, volume := everything(os.Getenv("HOME"))
	a.checker, a.volume = fake(res, errors.New("no")), volume
	a.press("enter", "c")
	if a.applying.check.field != nil {
		t.Error("a refused plan can be copied")
	}
}

func TestCopy_Progress(t *testing.T) {
	a, p, _, code := setupCopy(t)
	next := a.startCopying(p, code)
	a.shows("Checking the plan, the folders and earlier copies…", "esc stop safely")
	for _, phase := range []apply.Phase{apply.Started, apply.Copying, apply.Reading, apply.Copied} {
		p.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: phase}) // none may block, and all but one get lost
	}
	p.req.Progress(apply.Progress{Entry: entry("photos"), Phase: apply.Started})
	next = a.send(next())
	a.shows("Checking it once more", "so far: 1 folder.")
	last := apply.Progress{Entry: entry("photos"), Phase: apply.Reading, Bytes: 1 << 20}
	p.req.Progress(last)
	next = a.send(next())
	a.showsLines(append(last.Copying(os.Getenv("HOME")), apply.Line{Indent: 2, Text: last.Read()}))
	a.shows("Copying ~/Documents/photos, 4.0 MiB", "1.0 MiB of 4.0 MiB read back")
	a.press("1")
	a.shows("Copy: 1.0 MiB of 4.0 MiB read back. 3 shows details.")
	if p.ctx.Err() != nil {
		t.Error("another page stopped the copy")
	}
	close(p.resume)
	a.settle(next)
	a.shows("Copy ended. 3 shows the result.")
	a.press("3")
	a.shows("Everything in this plan was copied before.")
}

func TestCopy_EscStops(t *testing.T) {
	a, p, _, code := setupCopy(t)
	next := a.startCopying(p, code)
	a.press("?", "esc", "1", "esc", "3")
	if p.ctx.Err() != nil {
		t.Error("stopped by esc on another page")
	}
	a.press("esc")
	a.shows("Stopping safely")
	if p.ctx.Err() == nil || !a.copies() {
		t.Error("the stop did not reach the copy, or did not wait for it")
	}
	a.press("esc", "1", "3")
	a.shows("Stopping safely")
	p.res, p.err = apply.Result{Left: []moves.Entry{entry("tapes")}}, context.Canceled
	close(p.resume)
	a.settle(next)
	a.shows("Nothing was copied.", "Not copied:", apply.Untouched, "Problem: stopped before everything was copied")
	a.press("esc")
	a.shows("Press c to copy")
}

func TestCopy_QuitAsksStopsAndWaits(t *testing.T) {
	for i, quit := range []string{"q", "ctrl+c", "q", "ctrl+c"} {
		page := []string{"1", "2", "3", "6"}[i]
		a, p, _, code := setupCopy(t)
		if i == 0 {
			a.job = &job{finished: true, err: errors.New("an old scan")}
		}
		next := a.startCopying(p, code)
		a.press(page, quit)
		a.shows("The copy is still running.", "x stop and quit  esc stay")
		a.press("esc", quit, quit, "enter", "y")
		if a.quit || a.leaving || a.copying.stopping || p.ctx.Err() != nil {
			t.Fatalf("page %s: stopped without a choice", page)
		}
		a.press("x")
		a.shows("Stopping safely", "diskmap quits as soon as", "Ctrl-C closes the viewer")
		if a.quit || p.ctx.Err() == nil {
			t.Fatalf("page %s: quit = %v, err = %v", page, a.quit, p.ctx.Err())
		}
		p.res, p.err = partly()
		close(p.resume)
		a.settle(next)
		if !a.quit {
			t.Fatal("did not quit after the copy")
		}
		a.shows("diskmap quits now.") // the screen can be drawn once more before the program ends
		var out bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
		if !strings.HasPrefix(out.String(), "Warning: a staged copy stays\n") || !strings.HasSuffix(out.String(), "the drive is full\n") || strings.Contains(out.String(), "old scan") || strings.Count(out.String(), "the drive is full") != 1 {
			t.Errorf("printed\n%s", out.String())
		}
	}

	a, p, _, code := setupCopy(t)
	next := a.startCopying(p, code)
	a.press("q", "x", "esc")
	close(p.resume)
	a.settle(next)
	if a.quit {
		t.Error("quit after esc")
	}

	a, p, _, code = setupCopy(t)
	next = a.startCopying(p, code)
	a.press("q")
	close(p.resume)
	a.settle(next)
	if a.quit || a.asking {
		t.Error("still asks after the copy")
	}
}

// Only a run of the program shows that the terminal is free while the copy ends, so that a signal can end diskmap.
func TestCopy_SecondCtrlCClosesTheViewer(t *testing.T) {
	a, p, _, code := setupCopy(t)
	a.startCopying(p, code)
	p.res, p.err = partly()
	a.press("q", "x")
	var out, screen bytes.Buffer
	closed, ended := make(chan bool, 1), make(chan error, 1)
	go func() {
		ended <- run(t.Context(), func() { closed <- strings.Contains(screen.String(), "\x1b[?1049l") }, a.model, &out,
			tea.WithInput(strings.NewReader("\x03")), tea.WithOutput(&screen))
	}()
	if !receive(t, closed) {
		t.Error("the terminal wasn't given back")
	}
	select {
	case <-ended:
		t.Fatal("did not wait for the copy")
	case <-time.After(50 * time.Millisecond):
	}
	close(p.resume)
	if err := receive(t, ended); err != nil || !strings.HasPrefix(out.String(), "Waiting for the copy to end safely.\nWarning: a staged copy stays\n") {
		t.Errorf("%v, printed\n%s", err, out.String())
	}
}

func TestCopy_QuitElsewherePrintsAResultThatWasNotLeft(t *testing.T) {
	for _, page := range []string{"1", "3"} {
		a, p, _, code := setupCopy(t)
		next := a.startCopying(p, code)
		p.res, p.err = partly()
		close(p.resume)
		a.press("1")
		a.settle(next)
		a.shows("Copy ended with a problem. 3 shows the result.")
		a.press(page, "q")
		if !a.quit {
			t.Fatal("did not quit")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var out bytes.Buffer
		_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
		if n := strings.Count(out.String(), "Problem: the drive is full\n"); n != 1 && page == "1" || n != 0 && page == "3" {
			t.Errorf("page %s: printed\n%s", page, out.String())
		}
	}
}

func TestCopy_ResultWithoutRemovals(t *testing.T) {
	const none = "No removal code to show. Press esc for the new check of the plan."
	for name, change := range map[string]func(a *app, path string) error{
		"plan gone": func(_ *app, path string) error { return os.Remove(path) },
		"check failed": func(a *app, _ string) error {
			a.checker = fake(apply.Checked{}, errors.New("no config"))
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, p, path, code := setupCopy(t)
			next := a.startCopying(p, code)
			if err := change(a, path); err != nil {
				t.Fatal(err)
			}
			p.res, p.err = partly()
			close(p.resume)
			a.settle(next)
			a.shows("Copied and checked 1 folder", "Not copied:", "Problem: the drive is full", none)
			a.press("esc")
			a.shows("Problem: ")
			a.hides(none)
		})
	}
}

func TestCopy_ResultAfterTheCheckWasLeft(t *testing.T) {
	a, p, _, code := setupCopy(t)
	next := a.startCopying(p, code)
	p.res = apply.Result{Copied: []moves.Entry{entry("tapes")}}
	close(p.resume)
	check := a.send(next())
	a.press("1")
	a.shows("Copy ended. 3 shows the result.")
	a.press("3")
	a.shows("Copied and checked 1 folder", "Press r to check the plan again.")
	a.settle(check)
	a.shows("Press r to check the plan again.")
	a.press("r")
	a.shows("Press c to copy")
}

func TestCopy_SignalWaits(t *testing.T) {
	a, p, _, code := setupCopy(t)
	a.startCopying(p, code)
	p.res, p.err = partly()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	ended := make(chan error, 1)
	go func() {
		ended <- run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	receive(t, p.ctx.Done())
	select {
	case <-ended:
		t.Fatal("did not wait for the copy")
	case <-time.After(50 * time.Millisecond):
	}
	close(p.resume)
	if err := receive(t, ended); err == nil {
		t.Error("no error after a signal")
	}
	if !strings.HasPrefix(out.String(), "Waiting for the copy to end safely.\nWarning: a staged copy stays\n") || !strings.Contains(out.String(), "\nNot copied:\n  ~/Documents/photos\n") {
		t.Errorf("printed\n%s", out.String())
	}
}

func TestCopy_IsTheOnlyJob(t *testing.T) {
	a, p, path, code := setupCopy(t)
	checks, others := 0, 0
	a.checker = func(context.Context, apply.Request) (apply.Checked, error) { checks++; return apply.Checked{}, nil }
	a.scanner = func(context.Context, walk.Request, func(index.Progress)) (index.Built, error) {
		others++
		return index.Built{}, errors.New("scanned")
	}
	a.importer = func(context.Context, gduimport.Request, func(index.Progress)) (gduimport.Result, error) {
		others++
		return gduimport.Result{}, errors.New("imported")
	}
	configure(t, filepath.Dir(filepath.Dir(path)), fmt.Sprintf("roots = [%q]", newRoot(t))) // or else no scan could start anyway
	next := a.startCopying(p, code)
	running, export := a.copying, write(t, first)
	for _, before := range []form{{}, {importing: true, path: export}, {plan: hostilePlan()}} {
		a.form = before
		for _, page := range []string{"1", "2", "3", "4", "5", "6"} {
			for _, k := range []string{"r", "a", "enter", "y", "c", "s", "y", "i", "enter", "y", "n", "o", "p", "f"} {
				a.page = 0
				a.press(page, k)
			}
		}
	}
	a.form, a.page = form{importing: true, path: export}, newPage
	a.press("enter")
	if a.form.plan != nil {
		t.Error("an import was checked during the copy")
	}
	a.shows("A scan or an import can start once it has ended.")
	if a.copying != running || a.job != nil || p.calls != 1 || checks+others != 0 {
		t.Errorf("%d copies, %d checks, %d other jobs, job %v", p.calls, checks, others, a.job)
	}
	close(p.resume)
	a.settle(next)
	if checks != 1 {
		t.Errorf("%d checks after the copy", checks)
	}
}

func TestCopy_NotDuringAScan(t *testing.T) {
	a, _, _, _ := setupCopy(t)
	a.job = &job{}
	a.press("c")
	a.shows("The import is still running. A copy can start once it has ended.")
	if a.applying.check.field != nil {
		t.Error("the field is open")
	}
}

func TestCopy_ResultSaysTheSameAsTheCommand(t *testing.T) {
	a, p, _, code := setupCopy(t)
	home := os.Getenv("HOME")
	next := a.startCopying(p, code)
	p.res, p.err = partly()
	close(p.resume)
	check := a.send(next())
	a.shows("Copied and checked 1 folder", "Problem: the drive is full", "Checking what a removal of originals covers…")
	a.settle(check)
	lines, err := p.res.Lines(t.Context(), home, p.err)
	checked, volume := everything(home)
	a.send(tea.WindowSizeMsg{Width: 400, Height: 100})
	a.showsLines(slices.Concat(lines, []apply.Line{{Text: "Problem: " + err.Error()}}, checked.Removals(home, volume)))
	a.shows("Copied and checked 1 folder with 4.0 MiB.", "Not copied:\n  ~/Documents/photos\n  ~/Documents/films\n"+apply.Untouched+"\nProblem: the drive is full\n",
		"Removal code: 0123456789ab", "The viewer never removes originals.")
	a.hides("pproval code")

	a.press("r")
	a.shows("Press c to copy")
	a.hides("Not copied:")
}

func TestCopy_LateRepliesAreIgnored(t *testing.T) {
	a, p, _, code := setupCopy(t)
	a.startCopying(p, code)
	old := a.copying
	close(p.resume)
	receive(t, old.done)
	a.settle(a.send(copyEndedMsg{old}))
	for _, left := range []bool{false, true} {
		if left {
			a.press("esc")
		}
		before := a.text()
		for _, late := range []tea.Msg{copyEndedMsg{old}, copyProgressMsg{old, hostileProgress(apply.Copying)}} {
			if a.send(late) != nil || a.text() != before {
				t.Errorf("left the result: %v, a late reply did something:\n%s", left, a.text())
			}
		}
	}
	a.copying, p.calls, p.resume = nil, 0, make(chan struct{})
	next := a.startCopying(p, code)
	if a.send(copyEndedMsg{old}) != nil || !a.copies() {
		t.Error("an old copy ended the new one")
	}
	close(p.resume)
	a.settle(next)
}

func TestCopy_CrashIsAnError(t *testing.T) {
	a, _, _, code := setupCopy(t)
	a.copier = func(context.Context, apply.Request, string) (apply.Result, error) { panic("boom") }
	a.press("c")
	a.typeText(code)
	a.press("enter")
	a.shows("Problem: the copy crashed: boom.")
}

func TestCopy_KeepsThePlaceOnOtherPages(t *testing.T) {
	a, p, _, code := setupCopy(t)
	next := a.startCopying(p, code)
	a.press("?")
	a.send(tea.WindowSizeMsg{Width: 80, Height: 10})
	a.press("down", "down")
	before := a.scroll
	close(p.resume)
	a.settle(next)
	if before == 0 || a.scroll != before {
		t.Errorf("scrolled from %d to %d", before, a.scroll)
	}
}

func TestCopy_At80Columns(t *testing.T) {
	a, p, _, code := setupCopy(t)
	res, volume := everything(os.Getenv("HOME"))
	res.Interrupted, res.Removable, res.Notes = nil, res.Removable[3:], nil
	a.checker, a.volume = fake(res, nil), volume
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	page := func(want string) {
		t.Helper()
		var lines []string
		_, text, _ := strings.Cut(a.text(), "No scan open\n")
		for line := range strings.Lines(text) {
			lines = append(lines, strings.TrimRight(line, " \n"))
		}
		end := len(lines) - 1
		if strings.HasPrefix(lines[end-1], "Copy") {
			end-- // the status line
		}
		body := strings.TrimRight(strings.Join(lines[:end], "\n"), "\n")
		if got := body + "\n" + strings.Join(lines[end:], "\n"); got != want {
			t.Errorf("shows\n%s\nwant\n%s", got, want)
		}
	}
	a.press("c")
	path := a.applying.check.path
	a.applying.check.path = "/data/plans/a.json"
	a.typeText("65b3")
	page(`Saved plan /data/plans/a.json

This copies what is in the plan, as diskmap apply does. Each folder is checked
again right before its turn, and its copy is read back and compared. The
originals stay.

To start, type the approval code: 65b35741b622

> 65b3_
enter copy  ctrl+u clear  esc back  ctrl+c quit`)
	a.press("esc")
	a.applying.check.path = path
	a.press("r")
	next := a.startCopying(p, code)
	a.copying.path = "/data/plans/a.json"
	p.req.Progress(apply.Progress{Entry: entry("tapes"), Phase: apply.Copied})
	p.req.Progress(apply.Progress{Entry: entry("photos"), Phase: apply.Copying, Bytes: 1 << 20})
	next = a.send(next())
	page(`Saved plan /data/plans/a.json

Copying ~/Documents/photos, 4.0 MiB
  to /mnt/archive/photos
  1.0 MiB of 4.0 MiB copied

Copied and checked so far: 1 folder.
The originals stay. Leaving this page doesn't stop the copy.
esc stop safely  1-6 other pages  ? help  q quit`)
	a.press("q")
	page(`The copy is still running.

x    stop it safely and quit. What was copied and checked stays
     The next run starts the folder that is being copied again
esc  stay and let it run
Copy: 1.0 MiB of 4.0 MiB copied. 3 shows details.
x stop and quit  esc stay`)
	a.press("esc")
	a.leaving, a.copying.stopping = true, true
	page(`Stopping safely… The unfinished copy is discarded. What was copied and checked
before stays.

diskmap quits as soon as the copy has ended.
Ctrl-C closes the viewer and waits without it. Another Ctrl-C then ends diskmap
at once, which can leave something unfinished behind.
Copy stopping. 3 shows details.
esc stay in diskmap  ctrl+c close the viewer now`)
	a.leaving, a.copying.stopping = false, false
	p.res, p.err = partly()
	p.res.Notes, p.res.Before = nil, nil
	a.copying.path = path
	close(p.resume)
	a.settle(next)
	a.copying.path = "/data/plans/a.json"
	page(`Saved plan /data/plans/a.json

Copied and checked 1 folder with 4.0 MiB.
Not copied:
  ~/Documents/photos
  ~/Documents/films
This run didn't change or delete any original.
Problem: the drive is full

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
esc back  ↑↓ scroll  r check again  ? help  q quit`)
}

func hostileProgress(phase apply.Phase) copyProgress {
	e := moves.Entry{Source: "/" + hostile, Destination: strings.Repeat("long", 60) + hostile, Kind: moves.Folder}
	return copyProgress{Progress: apply.Progress{Entry: e, Phase: phase}, home: "/home/me"}
}

// copyHostile shows a copy of a plan with unsafe names in every place.
func (a *app) copyHostile(p copyProgress) {
	a.checkHostile()
	a.copying = &copyRun{path: hostile, cancel: func() {}, progress: p}
}

//go:linkname planLstat github.com/llbbl/diskmap/internal/plan.lstat
var planLstat func(path string, st *unix.Stat_t) error

// With the real check and copy, to a folder that seems to be another drive.
func TestCopy_Real(t *testing.T) {
	a, dataDir, _ := setupPlan(t)
	home := os.Getenv("HOME")
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conf := os.Getenv("DISKMAP_CONFIG")
	body, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, bytes.ReplaceAll(body, []byte(drive), []byte(target)), 0o600); err != nil {
		t.Fatal(err)
	}
	real := planLstat
	t.Cleanup(func() { planLstat = real })
	planLstat = func(at string, st *unix.Stat_t) error {
		err := real(at, st)
		if config.Within(target, at) {
			st.Dev++
		}
		return err
	}
	a.volume = func(root string) (mount.Volume, error) {
		var st unix.Stat_t
		err := planLstat(root, &st)
		return mount.Volume{Mounted: true, UUID: "U-1", Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}, err
	}
	sparse(t, home+"/Documents/old/x", 101<<20, 800) // the last use of smaller files isn't looked up
	sparse(t, home+"/Documents/old/sub/y", 3<<10, 800)
	a.settle(a.openScan(scanned(t, home)))
	a.press("3", "p", "s")
	a.shows(moves.Saved)
	a.press("a", "enter", "c")
	path := plans(t, dataDir)[0]
	before := snapshot(t, home+"/Documents")
	a.typeText(codeOf(t, path))
	a.press("enter")
	a.shows("Copied and checked 1 folder with 101 MiB.\n"+apply.Untouched+"\n", "Recorded as copied.", "~/Documents/old", "Removal code: ")
	a.hides("Problem: ")

	if after := snapshot(t, home+"/Documents"); !reflect.DeepEqual(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	for _, name := range []string{"/x", "/sub/y"} {
		want, err := os.ReadFile(home + "/Documents/old" + name)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(target + "/diskmap-test/old" + name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %d bytes arrived, %v", name, len(got), err)
		}
	}
	list, err := record.Read(dataDir, conf)
	if err != nil || len(list.Moves) != 1 || list.Moves[0].State != record.Verified {
		t.Errorf("recorded %+v, %v", list.Moves, err)
	}
}
