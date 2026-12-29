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

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/walk"
)

func hostilePlan() *plan {
	return &plan{scan: &walk.Request{Roots: []string{hostile, hostile}, Exclude: []string{hostile}, DataDir: hostile}}
}

// newRoot creates a folder with two files, an excluded folder and an unreadable one.
func newRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/one", "b/two", "skip/three"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "closed\x1b"), 0); err != nil {
		t.Fatal(err)
	}
	return root
}

// configure writes the [scan] part of the config that setup made.
func configure(t *testing.T, dataDir, scan string) {
	t.Helper()
	body := fmt.Sprintf("data_dir = %q\n[scan]\n%s\n", dataDir, scan)
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func setupScan(t *testing.T) (a *app, dataDir, root string) {
	t.Helper()
	a, dataDir = setup(t)
	root = newRoot(t)
	configure(t, dataDir, fmt.Sprintf("roots = [%q]\nexclude = [%q]", root, root+"/skip"))
	return a, dataDir, root
}

// pauseScan is pause for scans.
func (a *app) pauseScan() *paused {
	p := &paused{running: make(chan struct{}), resume: make(chan struct{})}
	a.scanner = func(ctx context.Context, req walk.Request, report func(index.Progress)) (index.Built, error) {
		if p.calls.Add(1) > 1 {
			return index.Built{}, errors.New("a second scan ran")
		}
		p.ctx, p.report = ctx, report
		close(p.running)
		<-p.resume
		return walk.Scan(ctx, req, nil)
	}
	return p
}

func (a *app) startPausedScan() (*paused, tea.Cmd) {
	a.t.Helper()
	p := a.pauseScan()
	a.press("6", "s")
	a.shows("Scan these folders?")
	next := a.send(key("y"))
	<-p.running
	return p, next
}

func TestScan_PreviewThenResultMatchesTheOperation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	a, dataDir, root := setupScan(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	// Both roots lead to one folder, and the preview must show what will really be scanned.
	configure(t, dataDir, fmt.Sprintf("roots = [%q, %q]\nexclude = [%q]", link, root, link+"/skip"))
	a.settle(a.Init())
	a.press("6", "s")
	a.shows("Scan these folders?", "Folders      "+root+"\n", "Filesystems  stays on", "Excluded     "+root+"/skip", "Into         "+dataDir)
	a.hides(link)

	a.press("esc")
	a.shows("s    scan the folders")
	a.press("y")
	if a.job != nil || len(files(t, dataDir)) != 0 {
		t.Fatal("a declined scan started")
	}

	a.press("s", "y")
	a.shows("Scan finished: 2 files in 5 folders", "1 folder could not be read", `closed\x1b": permission denied`,
		"Skipped: 1 folder excluded from the scan.")
	want, err := walk.Scan(t.Context(), walk.Request{Roots: []string{root}, Exclude: []string{root + "/skip"},
		OneFilesystem: true, DataDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := a.job.res
	if got.Path != current(t, dataDir) {
		t.Errorf("reported %s", got.Path)
	}
	got.Path, got.File, got.Elapsed, want.Path, want.File, want.Elapsed = "", nil, 0, "", nil, 0
	if !reflect.DeepEqual(got, want) {
		t.Errorf("scanned %+v, walk.Scan gives %+v", got, want)
	}

	a.press("o")
	a.choose("skip/ (excluded from the scan)")
	a.press("right")
	a.shows("Contents missing or incomplete: excluded from the scan")
	a.choose("(could not be read)")
	a.press("1")
	a.shows("Filesystems  stays on", "Excluded     "+root+"/skip", "contents of 1 folder could not be read",
		"contents of 1 folder excluded from the scan")
}

func TestScan_PreviewExplainsProblems(t *testing.T) {
	a, dataDir, root := setupScan(t)
	a.scanner = func(context.Context, walk.Request, func(index.Progress)) (index.Built, error) {
		t.Error("scanned after a failed check")
		return index.Built{}, nil
	}
	path := os.Getenv("DISKMAP_CONFIG")
	a.press("6")
	for _, tc := range []struct{ scan, want string }{
		{"", "names no folder to scan. Add one below [scan], such as roots = "},
		{fmt.Sprintf("roots = [%q, %q]", root, root+"/a"), "overlap; scan only one of them. Correct roots or exclude"},
		{fmt.Sprintf("roots = [%q]", root+"/gone"), "no such file"},
		{fmt.Sprintf("roots = [%q]\nexclude = [%q]", root, root), "is excluded"},
		{"roots = [", "load config"},
	} {
		configure(t, dataDir, tc.scan)
		a.press("s", "y")
		a.shows("Problem: ", tc.want, path, "Nothing was scanned.", "5 for Doctor")
	}
	if a.job != nil {
		t.Error("a job started")
	}
	configure(t, dataDir+"/gone", fmt.Sprintf("roots = [%q]", root))
	a.press("s", "y")
	a.shows("Problem: ", "data_dir")

	configure(t, dataDir, fmt.Sprintf("roots = [%q]\none_filesystem = false", root)) // read again
	a.press("s")
	a.shows("Scan these folders?", "also enters other filesystems", "Excluded     nothing")
}

func TestScan_ChoosingImportDropsTheCheck(t *testing.T) {
	a, _, _ := setupScan(t)
	a.press("6")
	check := a.send(key("s"))
	a.shows("Checking…")
	a.press("i")
	a.settle(check)
	if a.form.plan != nil {
		t.Error("the scan plan replaced the import form")
	}
	a.press("esc")
	a.shows("s    scan the folders")
}

func TestScan_OnlyOneJobRuns(t *testing.T) {
	a, _, _ := setupScan(t)
	scans := a.pauseScan()
	p, next := a.startPaused(first)
	running := a.job
	a.press("s", "2", "6", "s", "n", "o")
	if a.send(key("y")) != nil || a.job != running || scans.calls.Load() != 0 {
		t.Error("a scan started during an import")
	}
	close(p.resume)
	a.settle(next)
	a.shows("Import finished")

	a.press("n")
	imports := a.pause()
	scan, next := a.startPausedScan()
	running = a.job
	a.press("i", "s", "n", "o")
	if a.send(key("y")) != nil || a.job != running || imports.calls.Load() != 0 || scan.calls.Load() != 1 {
		t.Error("another job started during a scan")
	}
	close(scan.resume)
	a.settle(next)
	a.shows("Scan finished")
}

func TestScan_BrowseMeanwhileThenStop(t *testing.T) {
	a, dataDir, _ := setupScan(t)
	old := add(t, dataDir, first).Path
	a.settle(a.Init())
	before := files(t, dataDir)

	p, next := a.startPausedScan()
	p.report(index.Progress{Phase: index.Reading, Files: 5678, Dirs: 90, Allocated: 2048, Warnings: 3, Elapsed: 4 * time.Second})
	next = a.send(next())
	a.shows("5,678 files in 90 folders", "2.0 KiB", "contents of 3 folders could not be read", "Elapsed      4s")
	a.hides("%")
	a.hides("gdu")
	a.press("2")
	a.shows("top.bin", "Scan reading: 5,678 files, 4s.")
	a.press("6", "x")
	a.shows("Stopping safely")
	if a.job.finished || p.ctx.Err() == nil {
		t.Error("the stop did not reach the scan, or did not wait for it")
	}
	close(p.resume)
	a.settle(next)
	a.shows("Scan stopped. The earlier scans are unchanged.")
	if got := files(t, dataDir); !slices.Equal(got, before) || current(t, dataDir) != old {
		t.Errorf("data_dir has %q, want %q", got, before)
	}

	a.press("n")
	a.scanner = walk.Scan
	a.press("s", "y")
	a.shows("Scan finished")
	if a.open.path != old {
		t.Error("the scan replaced the open one")
	}
	a.press("1")
	a.shows("(older scan)", "Press o to open it")
}

// A real scan ignores its context once it is finalizing.
func TestScan_LateStopIsReportedAsCompleted(t *testing.T) {
	a, dataDir, _ := setupScan(t)
	proceed := make(chan struct{})
	a.scanner = func(_ context.Context, req walk.Request, report func(index.Progress)) (index.Built, error) {
		report(index.Progress{Phase: index.Finalizing})
		<-proceed
		return walk.Scan(context.Background(), req, nil)
	}
	a.press("6", "s")
	next := a.send(key("y"))
	a.press("x")
	next = a.send(next())
	a.shows("The request to stop came too late. The scan is finishing")
	close(proceed)
	a.settle(next)
	a.shows("Scan finished", "came too late, so the scan completed")
	a.hides("Scan stopped")
	if a.job.res.Path != current(t, dataDir) {
		t.Errorf("reported %s", a.job.res.Path)
	}
}

func TestScan_QuitWaits(t *testing.T) {
	for phase, want := range map[index.Phase]string{index.Reading: "Scan stopped.", index.Finalizing: "Scan finished"} {
		t.Run(string(phase), func(t *testing.T) {
			a, _, _ := setupScan(t)
			p, next := a.startPausedScan()
			p.report(index.Progress{Phase: phase})
			next = a.send(next())
			a.press("q")
			a.shows("The scan is")
			a.press("x")
			a.shows("diskmap quits as soon as")
			if stopped := p.ctx.Err() != nil; a.quit || stopped != (phase == index.Reading) {
				t.Errorf("quit = %v, cancelled = %v", a.quit, stopped)
			}
			close(p.resume)
			a.settle(next)
			if got := a.job.outcome()[0]; !a.quit || !strings.HasPrefix(got, want) {
				t.Errorf("quit = %v, outcome %q, want %q", a.quit, got, want)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var out bytes.Buffer
			_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
			if !strings.HasPrefix(out.String(), want) {
				t.Errorf("printed %q, want %q", out.String(), want)
			}
		})
	}
}

func TestScan_SignalWaits(t *testing.T) {
	a, dataDir, _ := setupScan(t)
	p, _ := a.startPausedScan()
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-p.ctx.Done()
		time.Sleep(20 * time.Millisecond)
		close(p.resume)
	}()
	cancel()
	var out bytes.Buffer
	err := run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	if err == nil || !strings.Contains(out.String(), "Waiting for the scan to end safely.\nScan stopped.") {
		t.Errorf("err = %v, output %q", err, out.String())
	}
	if got := files(t, dataDir); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

func TestScan_SecondCtrlCWaitsWithoutTheViewer(t *testing.T) {
	a, _, _ := setupScan(t)
	p, _ := a.startPausedScan()
	a.press("q", "x")
	a.shows("Ctrl-C closes the viewer")
	a.press("ctrl+c")
	if !a.quit || a.job.finished {
		t.Fatalf("quit = %v", a.quit)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	_ = run(ctx, func() { close(p.resume) }, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	if !strings.HasPrefix(out.String(), "Waiting for the scan to end safely.\nScan stopped.") {
		t.Errorf("printed %q", out.String())
	}
}

func TestHome_Coverage(t *testing.T) {
	const unknown = "not recorded in this index"
	for name, tc := range map[string]struct {
		s    index.Summary
		want []string
	}{
		"old index": {index.Summary{Source: "gdu"},
			[]string{"Filesystems  " + unknown, "Excluded     " + unknown, "Missing      " + unknown}},
		"import": {index.Summary{Source: "gdu", Missing: map[index.Reason]int64{index.Unreadable: 2}},
			[]string{"Filesystems  " + unknown, "Excluded     " + unknown, "Missing      contents of 2 folders that gdu could not read"}},
		"complete scan": {index.Summary{Source: "walk", Scope: &index.Scope{OneFilesystem: true}, Missing: map[index.Reason]int64{}},
			[]string{"Filesystems  stays on the filesystem of each root", "Excluded     nothing", "Missing      nothing, every folder was read"}},
		"partial scan": {index.Summary{Source: "walk", Scope: &index.Scope{Exclude: []string{"/a", "/b"}},
			Missing: map[index.Reason]int64{index.Protected: 2, index.Vanished: 1, index.Virtual: 3, "later": 1}},
			[]string{"Filesystems  also enters other filesystems mounted below a root", "Excluded     /a", "             /b",
				"Missing      contents of 1 folder later", "             contents of 2 folders protected by macOS", "             contents of 1 folder disappeared during the scan",
				"             contents of 3 folders on a virtual filesystem"}},
	} {
		if got := coverage(tc.s); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestScan_PreviewFitsASmallTerminal(t *testing.T) {
	a, _, _ := setupScan(t)
	a.send(tea.WindowSizeMsg{Width: 30, Height: 8})
	a.press("6", "s")
	a.shows("Scan these folders?")
	a.press("end")
	a.shows("Earlier ones are kept.")
	a.press("y")
	a.shows("Scan finished")
}

func TestNewIndex_RefusesFoldersReplacedAfterThePreview(t *testing.T) {
	for _, tc := range []struct{ job, target string }{{"scan", "root"}, {"scan", "data"}, {"import", "data"}} {
		for _, link := range []bool{true, false} {
			t.Run(fmt.Sprint(tc.job, " ", tc.target, " link=", link), func(t *testing.T) {
				a, dataDir, root := setupScan(t)
				old := filepath.Base(add(t, dataDir, first).Path)
				if tc.job == "scan" {
					a.press("6", "s")
					a.shows("Scan these folders?")
				} else {
					a.plan(first)
				}

				target := map[string]string{"root": root, "data": dataDir}[tc.target]
				aside, other := filepath.Join(t.TempDir(), "aside"), filepath.Join(t.TempDir(), "other")
				replace := func() error { return os.Rename(other, target) }
				if link {
					replace = func() error { return os.Symlink(other, target) }
				}
				if err := errors.Join(os.Mkdir(other, 0o700), os.WriteFile(filepath.Join(other, "secret"), nil, 0o600),
					os.Rename(target, aside), replace()); err != nil {
					t.Fatal(err)
				}
				a.press("y")
				a.shows("failed: ", "was replaced after the check", "The earlier scans are unchanged.")

				if got := files(t, target); !slices.Equal(got, []string{"secret"}) {
					t.Errorf("the replacement has %q", got)
				}
				kept := dataDir
				if tc.target == "data" {
					kept = aside
				}
				if got := files(t, kept); !slices.Equal(got, []string{"current.db", old}) || filepath.Base(current(t, kept)) != old {
					t.Errorf("data_dir has %q", got)
				}
			})
		}
	}
}
