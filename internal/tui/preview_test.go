package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

// drive is on another volume than every temporary folder, on each system. A preview only looks at
// it, and a saved plan goes to data_dir.
const drive = "/dev"

func connected(string) (mount.Volume, error) {
	var st unix.Stat_t
	err := unix.Stat(drive, &st)
	return mount.Volume{Mounted: true, Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}, err
}

func disconnected(string) (mount.Volume, error) { return mount.Volume{}, os.ErrNotExist }

func longAgo(_ context.Context, paths []string) ([]time.Time, error) {
	dates := make([]time.Time, len(paths))
	for i := range dates {
		dates[i] = time.Now().AddDate(0, 0, -700)
	}
	return dates, nil
}

// setupPlan opens a scan of a home folder with these unused folders, and shows its report. Only
// Documents has a mirror.
func setupPlan(t *testing.T, folders ...string) (a *app, dataDir, path string) {
	t.Helper()
	a, dataDir = setup(t)
	a.lastUsed, a.volume = longAgo, connected
	home := os.Getenv("HOME")
	planConfig(t, "")
	for _, folder := range []string{"Documents", "Music"} {
		sparse(t, filepath.Join(home, folder, "new"), 1, 0)
	}
	for i, folder := range folders {
		sparse(t, filepath.Join(home, folder, "x"), 200<<20, 800+i)
	}
	path = scanned(t, home)
	a.settle(a.Init())
	a.press("3")
	return a, dataDir, path
}

func planConfig(t *testing.T, rules string) {
	t.Helper()
	home := os.Getenv("HOME")
	body := fmt.Sprintf("data_dir = %q\n[scan]\nroots = [%q]\n[rules]\nmin_unused_size = 0\n%s\n[destinations.nas]\nroot = %q\n[destinations.nas.mirror]\n\"~/Documents\" = %q\n",
		filepath.Join(home, "data"), home, rules, drive, drive+"/diskmap-test")
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sparse(t *testing.T, path string, size int64, days int) {
	t.Helper()
	at := time.Now().AddDate(0, 0, -days)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("x"), 0o600),
		os.Truncate(path, size), os.Chtimes(path, at, at)); err != nil {
		t.Fatal(err)
	}
}

func scanned(t *testing.T, root string) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	res, err := walk.Scan(t.Context(), walk.Request{Roots: []string{root}, OneFilesystem: true, DataDir: filepath.Join(os.Getenv("HOME"), "data")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	classifiedNow(t, res.Path)
	return res.Path
}

func classifiedNow(t *testing.T, path string) {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := classify.Run(t.Context(), classify.Request{Path: path, Home: os.Getenv("HOME"), Rules: cfg.Rules, Now: time.Now()}, nil); err != nil {
		t.Fatal(err)
	}
}

// receive fails the test instead of waiting forever.
func receive[T any](t *testing.T, from <-chan T) (value T) {
	t.Helper()
	select {
	case value = <-from:
	case <-time.After(10 * time.Second):
		t.Fatal("waited too long")
	}
	return value
}

// waits returns a lookup that waits until it is cancelled, and what tells that it runs.
func waits() (report.LastUsed, <-chan struct{}) {
	started := make(chan struct{}, 9)
	return func(ctx context.Context, _ []string) ([]time.Time, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}, started
}

// inBackground runs a command and passes on its reply.
func inBackground(cmd tea.Cmd) <-chan tea.Msg {
	reply := make(chan tea.Msg, 1)
	go func() { reply <- cmd() }()
	return reply
}

func plans(t *testing.T, dataDir string) []string {
	t.Helper()
	found, err := filepath.Glob(dataDir + "/plans*/*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// sources returns the names of the folders in a saved plan.
func sources(t *testing.T, path string) (names []string) {
	t.Helper()
	f, err := moves.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range f.Entries() {
		names = append(names, filepath.Base(e.Source))
	}
	return names
}

func TestPreview_SaysTheSameAsTheCommand(t *testing.T) {
	for name, volume := range map[string]func(string) (mount.Volume, error){"connected": connected, "problem": disconnected,
		"no room": func(string) (mount.Volume, error) {
			v, err := connected("")
			v.Free = 1
			return v, err
		}} {
		t.Run(name, func(t *testing.T) {
			a, dataDir, _ := setupPlan(t, "Documents/old", "Music/album")
			a.volume = volume
			home := os.Getenv("HOME")
			if err := os.Link(home+"/Documents/old/x", home+"/Documents/old/same"); err != nil {
				t.Fatal(err)
			}
			path := scanned(t, home)
			a.settle(a.openScan(path))
			a.press("3")
			planConfig(t, "nas_after_days = 400")
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			want, err := moves.Make(t.Context(), moves.Request{Index: path, Home: home, Config: cfg, LastUsed: longAgo, Volume: volume})
			if err != nil {
				t.Fatal(err)
			}
			if len(want.Entries) != 1 || len(want.Undecided) != 1 || len(want.Entries[0].Warnings) != 1 {
				t.Fatalf("entries %+v, undecided %+v", want.Entries, want.Undecided)
			}
			a.shows("p plan")
			a.press("p")
			a.send(tea.WindowSizeMsg{Width: 600, Height: 60})
			d, e, c := want.Destinations[0], want.Entries[0], want.Undecided[0]
			last := 0
			for _, line := range []string{want.About, report.RulesNote, classify.Command(path), want.Title(d), d.Status(), want.Frees(d), e.Line(home),
				want.UndecidedTitle(), c.Line(home), "(" + c.Why + ")", want.Total()[0], want.Total()[1], moves.Note} {
				at := strings.Index(a.text(), line)
				if at <= last {
					t.Errorf("%q is missing or in the wrong place:\n%s", line, a.text())
				}
				last = at
			}
			a.hides(e.Target())
			a.hides("Warning: some files")
			a.shows(e.Line(home) + "  (1 warning)")
			a.seekRow("~/Documents/old")
			a.shows(e.Target(), "2 files, ", e.Evidence()[0], e.Evidence()[1])
			a.seekRow("~/Music/album")
			a.shows(c.Reason())
			a.hides(e.Target())
			if len(plans(t, dataDir)) != 0 {
				t.Error("a preview wrote a file")
			}
		})
	}
}

func TestPreview_ShowsWhatIsAlreadyThere(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Music/album")
	a.press("p")
	a.send(tea.WindowSizeMsg{Width: 600, Height: 60})
	a.hides("Already at the destination")
	home := os.Getenv("HOME")
	e := moves.Entry{ID: "seen", Source: home + "/Music/album", Destination: "/mnt/nas/album\x1b", DestinationName: "nas", Kind: moves.Folder, Files: 3, Warnings: []string{moves.WarnLeftOut}, Dir: a.preview.plan.Undecided[0].Dir, Indexed: home + "/Music/album"}
	a.preview.plan.Seen, a.preview.plan.Undecided = []moves.Entry{e}, nil
	a.shows("Already at the destination, not verified: 1 folder\n", a.preview.plan.SeenNote(), e.Line(home)+"  (1 warning)")
	a.hides("Warning: links")
	a.seekRow("~/Music/album")
	a.shows(`at /mnt/nas/album\x1b on nas, 3 files`, "Warning: "+moves.WarnLeftOut+".", "space leave out")
	a.press("space")
	a.shows("(left out)  "+e.Line(home), "space put back")
	if left := a.preview.plan.Without(a.preview.leftOut); len(left.Seen) != 0 {
		t.Errorf("would save %+v", left.Seen)
	}
	a.press("space")
	a.hides("(left out)")
	a.preview.plan.RecordNote = "Left out\x1b: 1 folder."
	a.shows(`Left out\x1b: 1 folder.`)
	a.press("enter")
	if a.page != browsePage || a.open.sel.path() != home+"/Music/album" {
		t.Errorf("page %d, selected %s", a.page, a.open.sel.path())
	}
}

func TestPreview_NothingToMove(t *testing.T) {
	a, _, _ := setupPlan(t)
	a.press("p")
	a.shows(moves.Nothing, moves.Note)
	a.hides("For you to decide")
	a.hides("would free")
	a.press("s")
	a.shows("Problem: the plan was not saved: there is nothing to move")
}

func TestPreview_EscLeadsBack(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Documents/older", "Music/album")
	a.seekRow("Documents/older")
	row := a.selectedRow()
	a.press("p", "end", "esc")
	if a.preview != nil || a.page != reportsPage || a.selectedRow() != row {
		t.Fatalf("back on page %d at %q, want %q", a.page, a.selectedRow(), row)
	}
	a.press("p")
	for _, name := range []string{"Documents/older", "Music/album"} {
		a.seekRow(name)
		row := a.selectedRow()
		a.press("enter")
		if a.page != browsePage || a.open.sel.path() != os.Getenv("HOME")+"/"+name {
			t.Fatalf("page %d, selected %s", a.page, a.open.sel.path())
		}
		a.shows("esc plan")
		a.press("esc")
		if a.page != reportsPage || a.selectedRow() != row {
			t.Errorf("back on page %d at %q, want %q", a.page, a.selectedRow(), row)
		}
	}
	made := a.preview.plan
	a.press("1", "tab", "3")
	if a.preview == nil || a.preview.plan != made {
		t.Error("the plan is lost after a look at other pages")
	}
	a.press("esc")
	a.shows("r again")
}

// The files directly in a folder are a row of their own if there is a project below it.
func TestPreview_EnterOpensTheFolderOfFiles(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old")
	home := os.Getenv("HOME")
	sparse(t, home+"/Documents/old/app/go.mod", 1, 1)
	a.settle(a.openScan(scanned(t, home)))
	a.press("3", "p")
	a.seekRow("~/Documents/old (only the files directly in it)")
	a.press("enter")
	if a.open.sel.path() != home+"/Documents/old" || !a.open.sel.open {
		t.Errorf("selected %s", a.open.sel.path())
	}
}

// On macOS a scan can have the long one of two paths, while the plan names the short one.
func TestPreview_EnterFindsTheOtherPath(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Music/album")
	home := os.Getenv("HOME")
	long := walk.Alias(home)
	if long == "" {
		t.Skip("this system has one path for each file")
	}
	a.settle(a.openScan(scanned(t, long)))
	a.press("3", "p")
	for _, name := range []string{"/Documents/old", "/Music/album"} {
		a.seekRow("~" + name)
		a.press("enter")
		if a.page != browsePage || a.open.sel.path() != long+name || a.notice != "" {
			t.Errorf("page %d, selected %s, notice %q", a.page, a.open.sel.path(), a.notice)
		}
		a.press("esc")
	}
}

func TestPreview_ShowsMoreRows(t *testing.T) {
	var folders []string
	for i := range firstRows + 3 {
		folders = append(folders, fmt.Sprintf("Music/album-%02d", i))
	}
	a, _, _ := setupPlan(t, folders...)
	a.press("p")
	rows := func() int { return strings.Count(a.text(), "~/Music/album-") }
	if rows() != firstRows {
		t.Fatalf("%d rows", rows())
	}
	a.seekRow("and 3 more")
	a.press("enter")
	if rows() != firstRows+3 || !strings.Contains(a.selectedRow(), "~/Music/album-") {
		t.Errorf("%d rows, selected %q", rows(), a.selectedRow())
	}
	a.hides("more. Enter")
}

func TestPreview_Save(t *testing.T) {
	a, dataDir, path := setupPlan(t, "Documents/old")
	a.press("p", "end", "g")
	if len(plans(t, dataDir)) != 0 {
		t.Fatal("wrote a file without s")
	}
	save := a.send(key("s"))
	a.shows("Saving the plan…")
	if a.send(key("s")) != nil {
		t.Error("a second s started another save")
	}
	a.settle(save)
	saved := plans(t, dataDir)
	if len(saved) != 1 {
		t.Fatalf("saved %q", saved)
	}
	a.shows(moves.Saved + saved[0])
	a.press("s", "1", "3", "s")
	a.shows(moves.Saved + saved[0])
	if got := plans(t, dataDir); !slices.Equal(got, saved) {
		t.Errorf("files %q", got)
	}
	data, err := os.ReadFile(saved[0])
	if err != nil || !strings.Contains(string(data), fmt.Sprintf("%q", path)) || !strings.Contains(string(data), drive+"/diskmap-test/old") {
		t.Errorf("%v, saved %s", err, data)
	}
}

func TestPreview_LeaveOut(t *testing.T) {
	a, dataDir, _ := setupPlan(t, "Documents/old", "Documents/tapes", "Music/album")
	a.volume = func(string) (mount.Volume, error) {
		v, err := connected("")
		v.Free = moves.Margin + 300<<20 // for one of the two folders
		return v, err
	}
	a.press("p")
	all := func() {
		t.Helper()
		a.shows("2 folders, needs 400 MiB", "Warning: not enough room.", "space leave out")
		a.hides("(left out)")
	}
	a.seekRow("~/Documents/tapes")
	all()
	a.press(" ")
	a.shows("1 folder, needs 200 MiB", "It has 1.3 GiB free now.", "~/Documents/old\n", "space put back")
	if row := a.selectedRow(); !strings.HasPrefix(row, "> (left out) ") || !strings.HasSuffix(row, "~/Documents/tapes") {
		t.Errorf("selected %q", row)
	}
	if strings.Count(a.text(), "(left out)") != 1 {
		t.Errorf("not one row is marked:\n%s", a.text())
	}
	a.press(" ")
	all()

	a.press(" ", "s")
	files := plans(t, dataDir)
	if len(files) != 1 || !slices.Equal(sources(t, files[0]), []string{"old"}) {
		t.Fatalf("files %q", files)
	}
	a.shows(moves.Saved+files[0], "(left out)", "1 folder, needs 200 MiB")
	before, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(2 * time.Millisecond) // plan names have millisecond timestamps
	a.seekRow("~/Documents/tapes")
	a.press(" ")
	a.hides(moves.Saved)
	all()
	a.seekRow("~/Documents/old")
	a.press(" ", "s")
	files = plans(t, dataDir)
	if len(files) != 2 || !slices.Equal(sources(t, files[1]), []string{"tapes"}) {
		t.Fatalf("files %q", files)
	}
	a.shows(moves.Saved + files[1])
	if after, err := os.ReadFile(files[0]); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the first file changed: %v", err)
	}
}

func TestPreview_LeftOutFoldersAreNotCountedAsFreed(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Documents/tapes", "Music/album")
	a.press("p")
	a.send(tea.WindowSizeMsg{Width: 120, Height: 60})
	for i, e := range a.preview.plan.Entries {
		a.preview.plan.Entries[i].Allocated = map[string]int64{"old": 3 << 20, "tapes": 5 << 20}[filepath.Base(e.Source)]
	}
	all := func() {
		t.Helper()
		a.shows("  Removing the originals later would free about 8.0 MiB on the source.", "Together: needs 400 MiB at the destinations, would free about 8.0 MiB on the source.")
	}
	all()
	a.seekRow("~/Documents/tapes")
	a.press(" ")
	a.shows("  Removing the originals later would free about 3.0 MiB on the source.", "Together: needs 200 MiB at the destinations, would free about 3.0 MiB on the source.")
	a.press(" ")
	all()
	a.press(" ")
	a.seekRow("~/Documents/old")
	a.press(" ")
	a.hides("would free")
	a.hides("Clones, snapshots")
}

func TestPreview_CheckingAgainKeepsWhatIsLeftOut(t *testing.T) {
	volume := connected
	for name, again := range map[string]func(a *app, path string){
		"r": func(a *app, _ string) { a.press("r") },
		"failed save": func(a *app, _ string) {
			volume = disconnected
			a.press("s")
			a.shows("Problem: the plan was not saved: destination nas")
			a.press("r")
			a.shows("(left out)", "1 folder, needs 200 MiB", "Warning: it is not connected.")
			volume = connected
			a.press("r")
		},
		"classified again": func(a *app, path string) {
			classifiedNow(t, path)
			a.press("r")
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir, path := setupPlan(t, "Documents/old", "Documents/tapes")
			a.volume = func(root string) (mount.Volume, error) { return volume(root) }
			a.press("p")
			a.seekRow("~/Documents/tapes")
			a.press(" ")
			before := a.preview
			again(a, path)
			if a.preview == before {
				t.Fatal("did not check again")
			}
			a.shows("1 folder, needs 200 MiB", "It has 100 GiB free now.")
			a.seekRow("~/Documents/tapes")
			if row := a.selectedRow(); !strings.HasPrefix(row, "> (left out) ") {
				t.Errorf("selected %q", row)
			}
			a.press("s")
			if files := plans(t, dataDir); len(files) != 1 || !slices.Equal(sources(t, files[0]), []string{"old"}) {
				t.Errorf("files %q", files)
			}
			a.press("esc", "p")
			a.shows("2 folders, needs 400 MiB")
			a.hides("(left out)")
		})
	}
}

func TestPreview_ForgetsALeftOutFolderThatIsGone(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Documents/tapes")
	tapes := os.Getenv("HOME") + "/Documents/tapes"
	a.press("p")
	a.seekRow("~/Documents/tapes")
	a.press(" ")
	if err := os.Rename(tapes, tapes+"2"); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.shows("1 folder, needs 200 MiB", "For you to decide: 1 folder")
	a.hides("(left out)")
	if err := os.Rename(tapes+"2", tapes); err != nil {
		t.Fatal(err)
	}
	a.press("r")
	a.shows("2 folders, needs 400 MiB")
	a.hides("(left out)")
}

func TestPreview_LeaveOutOneOfTwoDestinations(t *testing.T) {
	a, dataDir, _ := setupPlan(t, "Documents/old", "Documents/tapes", "Music/album")
	config, err := os.ReadFile(os.Getenv("DISKMAP_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	config = fmt.Appendf(config, "[destinations.shelf]\nroot = %q\n[destinations.shelf.mirror]\n\"~/Music\" = %q\n", drive, drive+"/diskmap-music")
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	const nas, shelf = "To nas at " + drive + ": 2 folders, needs 400 MiB", "To shelf at " + drive + ": 1 folder, needs 200 MiB"
	a.press("p")
	a.shows(nas, shelf)
	a.seekRow("~/Music/album")
	a.press(" ")
	a.shows(nas, "To shelf at "+drive+": 0 folders, needs 0 B")
	a.press("s")
	if files := plans(t, dataDir); len(files) != 1 || !slices.Equal(slices.Sorted(slices.Values(sources(t, files[0]))), []string{"old", "tapes"}) {
		t.Fatalf("files %q", files)
	}
	a.seekRow("~/Music/album")
	a.press(" ")
	a.shows(nas, shelf)
}

func TestPreview_LeaveOutEverything(t *testing.T) {
	a, dataDir, _ := setupPlan(t, "Documents/old")
	a.press("p")
	a.seekRow("~/Documents/old")
	a.press(" ")
	a.shows("0 folders, needs 0 B", "(left out)")
	a.hides("GiB free now")
	a.press("s")
	a.shows("Problem: the plan was not saved: there is nothing to move", "(left out)")
	if got := plans(t, dataDir); len(got) != 0 {
		t.Errorf("files %q", got)
	}
	a.seekRow("~/Documents/old")
	a.press(" ")
	a.hides("Problem: ")
	a.shows("1 folder, needs 200 MiB", "GiB free now")
	a.press("s")
	a.shows(moves.Saved)
}

func TestPreview_SpaceOnlyChangesEntries(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Music/album")
	a.press("p", "g")
	rows := 0
	for i, b := range a.previewBlocks() {
		if a.preview.at != i {
			t.Fatalf("at block %d, not %d", a.preview.at, i)
		}
		if b.entry == "" {
			rows++
			before := a.text()
			a.press(" ")
			if a.text() != before {
				t.Errorf("space changed the screen:\n%s\nto\n%s", before, a.text())
			}
		}
		a.press("down")
	}
	if rows != 5 { // the top, two titles, what is left to decide, and the end
		t.Errorf("%d rows that are no entries", rows)
	}

	save := a.send(key("s"))
	a.seekRow("~/Documents/old")
	a.press(" ")
	a.shows("The plan is being saved, so it can't be changed right now.")
	a.hides("(left out)")
	a.settle(save)
}

// A drive that was away can be back with other files on it, which only a new check can find.
func TestPreview_KeepsAProblemWhenAFolderIsLeftOut(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old", "Documents/older")
	volume := connected
	a.volume = func(root string) (mount.Volume, error) { return volume(root) }
	a.press("p")
	volume = disconnected
	a.press("s")
	volume = connected
	a.seekRow("~/Documents/old")
	a.press(" ")
	a.hides("Problem: ")
	a.shows("1 folder, needs 200 MiB", "Warning: it is not connected.")
	a.press("s")
	a.shows("Problem: the plan was not saved: destination nas")
}

func TestPreview_FailedSave(t *testing.T) {
	a, dataDir, _ := setupPlan(t, "Documents/old")
	volume := connected
	a.volume = func(root string) (mount.Volume, error) { return volume(root) }
	a.press("p")
	a.shows("It has 100 GiB free now.")
	volume = disconnected
	a.press("s")
	a.shows("Problem: the plan was not saved: destination nas at "+drive+": it is not connected", "Warning: it is not connected.", "Press r to check the folders and destinations again.")
	if len(plans(t, dataDir)) != 0 {
		t.Error("a failed save left a file")
	}
	volume = connected
	a.press("r")
	a.hides("Problem: ")
	a.press("s")
	a.shows(moves.Saved + dataDir)
}

func TestPreview_LeavingStopsTheSave(t *testing.T) {
	for _, leave := range []string{"1", "enter", "esc", "r"} {
		t.Run(leave, func(t *testing.T) {
			a, dataDir, _ := setupPlan(t, "Documents/old")
			a.press("p")
			save := a.send(key("s"))
			a.seekRow("Documents/old")
			a.press(leave)
			a.settle(save)
			if len(plans(t, dataDir)) != 0 {
				t.Error("a stopped save left a file")
			}
			switch leave {
			case "esc":
				if a.preview != nil {
					t.Error("a late reply brought the plan back")
				}
			case "r":
				a.shows(moves.Note)
				a.hides("not saved")
			default:
				a.press("3", "end")
				a.shows("the plan was not saved: you left the page")
				a.press("s")
				a.shows(moves.Saved)
			}
		})
	}
}

func TestPreview_LateRepliesAreIgnored(t *testing.T) {
	for name, tc := range map[string]struct {
		leave func(a *app, other string)
		again bool // another check is running after that
	}{
		"esc":          {leave: func(a *app, _ string) { a.press("esc") }},
		"another page": {leave: func(a *app, _ string) { a.press("1", "3") }},
		"another scan": {leave: func(a *app, other string) { a.settle(a.openScan(other)) }},
		"r":            {leave: func(a *app, _ string) { a.send(key("r")) }, again: true},
	} {
		for _, finished := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, finished %v", name, finished), func(t *testing.T) {
				a, _, path := setupPlan(t, "Documents/old")
				other := scanned(t, os.Getenv("HOME"))
				var started <-chan struct{}
				if !finished {
					a.lastUsed, started = waits()
				}
				reply := inBackground(a.send(key("p")))
				a.shows("Checking the folders on the disk", "Esc stops it", "esc stop")
				var late tea.Msg
				if finished {
					late = receive(t, reply)
				} else {
					receive(t, started)
				}
				a.lastUsed = longAgo
				tc.leave(a, other)
				before := a.text()
				if !finished {
					late = receive(t, reply)
					if msg := late.(checkedMsg); !errors.Is(msg.err, context.Canceled) {
						t.Errorf("err = %v", msg.err)
					}
				}
				a.settle(a.send(late))
				if a.text() != before || (a.preview != nil) != tc.again {
					t.Errorf("a late reply changed the screen:\n%s", a.text())
				}
				if want := map[bool]string{true: other, false: path}[name == "another scan"]; a.open.path != want {
					t.Errorf("open %s, want %s", a.open.path, want)
				}
			})
		}
	}
}

func TestPreview_ReplacedIndex(t *testing.T) {
	for name, replace := range replaceBy {
		t.Run(name, func(t *testing.T) {
			a, _, path := setupPlan(t, "Documents/old")
			other := scanned(t, os.Getenv("HOME"))
			replace(t, path, other)
			a.press("p")
			a.shows("Problem: ", "deleted or replaced", "Press r to check what is there now")
			a.hides("Documents/old")
			a.press("r")
			if name == "another index" {
				a.shows("Another scan has replaced the open one", "~/Documents/old")
				if a.preview != nil {
					t.Error("still shows the plan of the earlier scan")
				}
				return
			}
			a.shows("Problem: ")
			a.press("esc")
			a.shows("~/Documents/old")
		})
	}
}

// The note about changed rules says to classify the scan again, which replaces the index.
func TestPreview_ChecksAgainAfterAClassification(t *testing.T) {
	a, dataDir, path := setupPlan(t, "Documents/old")
	planConfig(t, "nas_after_days = 400")
	a.press("p")
	a.shows("different now")
	a.press("s")
	a.shows("the plan was not saved: the [rules] in the config differ")
	classifiedNow(t, path)
	a.press("r")
	a.shows("~/Documents/old", moves.Note)
	a.hides("different now")
	a.press("s")
	a.shows(moves.Saved)
	if len(plans(t, dataDir)) != 1 {
		t.Errorf("files %q", plans(t, dataDir))
	}
}

func TestPreview_NeedsAClassifiedScan(t *testing.T) {
	a, dataDir := setup(t)
	a.settle(a.Init())
	a.press("3", "p")
	a.shows("No scan is open.")
	path := add(t, dataDir, sample()).Path
	a.press("r", "p")
	a.shows("not classified yet", "diskmap classify '"+path+"'")
	report := a.loadReport()
	a.press("p") // before the report knows
	a.settle(report)
	a.shows("not classified yet")
	if a.preview != nil {
		t.Error("shows a plan")
	}
}

func TestRun_QuitStopsTheCheck(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old")
	var started <-chan struct{}
	a.lastUsed, started = waits()
	check := a.send(key("p"))
	reply := inBackground(check)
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
	if msg := receive(t, reply).(checkedMsg); !errors.Is(msg.err, context.Canceled) {
		t.Errorf("err = %v", msg.err)
	}
	// A command that only starts now must not check anything.
	if msg := check().(checkedMsg); !errors.Is(msg.err, context.Canceled) || len(started) != 0 {
		t.Errorf("err = %v", msg.err)
	}
}

func TestRun_WaitsUntilTheSaveEnds(t *testing.T) {
	a, dataDir, _ := setupPlan(t, "Documents/old")
	a.press("p")
	save, v := a.send(key("s")), a.preview
	v.running.Lock() // as the command does while it saves
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
	}()
	select {
	case <-done:
		t.Error("ended during a save")
	case <-time.After(100 * time.Millisecond):
	}
	v.running.Unlock()
	if !t.Failed() {
		if err := receive(t, done); err == nil {
			t.Error("no error after a signal")
		}
	}
	if msg := save().(savedMsg); !errors.Is(msg.err, context.Canceled) || len(plans(t, dataDir)) != 0 {
		t.Errorf("err = %v, files %q", msg.err, plans(t, dataDir))
	}
}

func TestRun_SaysHowTheSaveEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		before func(a *app, save tea.Cmd)
		want   string
	}{
		"stopped":              {func(*app, tea.Cmd) {}, "Stopped: the plan was not saved"},
		"saved":                {func(_ *app, save tea.Cmd) { save() }, moves.Saved},
		"saved, page was left": {func(a *app, save tea.Cmd) { save(); a.press("esc") }, moves.Saved},
		"failed": {func(a *app, save tea.Cmd) {
			if err := os.Remove(a.open.path); err != nil {
				t.Error(err)
			}
			save()
		}, "Problem: the plan was not saved"},
		"saved behind the help": {func(a *app, save tea.Cmd) { a.press("?"); a.settle(save) }, moves.Saved},
		"saved behind a question": {func(a *app, save tea.Cmd) {
			a.asking = true
			a.settle(save)
			a.asking = false
		}, moves.Saved},
		"saved, another page": {func(a *app, save tea.Cmd) {
			msg := save()
			a.press("2")
			a.send(msg)
			a.shows(moves.Saved)
		}, moves.Saved},
		"stopped after a failure": {func(a *app, _ tea.Cmd) {
			a.preview.ended = &savedMsg{err: errors.New("earlier")}
			a.preview.saving = false
			a.send(key("s"))
		}, "Stopped: the plan was not saved"},
		"already on the screen": {func(a *app, save tea.Cmd) { a.settle(save) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir, _ := setupPlan(t, "Documents/old")
			a.press("p")
			tc.before(a, a.send(key("s")))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var out bytes.Buffer
			_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
			if !strings.HasPrefix(out.String(), tc.want) || (tc.want == "") != (out.Len() == 0) {
				t.Errorf("wrote %q", out.String())
			}
			if tc.want == moves.Saved && out.String() != moves.Saved+plans(t, dataDir)[0]+"\n" {
				t.Errorf("wrote %q, files %q", out.String(), plans(t, dataDir))
			}
		})
	}
}

func TestPreview_NamesAFileThatWasWrittenBeforeLeaving(t *testing.T) {
	for _, leave := range []string{"esc", "r"} {
		a, dataDir, _ := setupPlan(t, "Documents/old")
		a.press("p")
		late := a.send(key("s"))()
		a.press(leave)
		a.settle(a.send(late))
		if a.notice != moves.Saved+plans(t, dataDir)[0] {
			t.Errorf("%s: notice %q", leave, a.notice)
		}
	}
}

func TestPreview_DoesNotSaveForAReplacedIndex(t *testing.T) {
	a, dataDir, path := setupPlan(t, "Documents/old")
	other := scanned(t, os.Getenv("HOME"))
	a.press("p")
	overwrite(t, path, other)
	a.press("s")
	a.shows("the plan was not saved: ", "deleted or replaced", "Press r")
	if got := plans(t, dataDir); len(got) != 0 {
		t.Errorf("files %q", got)
	}
}

// The lookup of a share can take long enough for another scan to replace the index.
func TestPreview_DoesNotSaveForAnIndexReplacedMeanwhile(t *testing.T) {
	a, dataDir, path := setupPlan(t, "Documents/old")
	other := scanned(t, os.Getenv("HOME"))
	started, release := make(chan struct{}, 9), make(chan struct{})
	blocked := false
	a.volume = func(root string) (mount.Volume, error) {
		if blocked {
			started <- struct{}{}
			<-release
		}
		return connected(root)
	}
	a.press("p")
	blocked = true
	reply := inBackground(a.send(key("s")))
	receive(t, started)
	overwrite(t, path, other)
	close(release)
	a.settle(a.send(receive(t, reply)))
	a.shows("the plan was not saved: ", "deleted or replaced", "Press r")
	if got := plans(t, dataDir); len(got) != 0 {
		t.Errorf("files %q", got)
	}
}

func TestPreview_SaysHowASaveEndedAfterScrollingAway(t *testing.T) {
	for _, fails := range []bool{false, true} {
		for _, away := range []string{"g", "up", "pgup"} {
			t.Run(fmt.Sprintf("%s, fails %v", away, fails), func(t *testing.T) {
				a, dataDir, _ := setupPlan(t, "Documents/old", "Music/a", "Music/b", "Music/c")
				volume := connected
				a.volume = func(root string) (mount.Volume, error) { return volume(root) }
				a.send(tea.WindowSizeMsg{Width: 80, Height: 12})
				a.press("p")
				want := moves.Saved
				if fails {
					volume, want = disconnected, "Problem: the plan was not saved: "
				}
				save := a.send(key("s"))
				a.press(away)
				a.settle(save)
				a.shows(want)
				a.press("esc")
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				var out bytes.Buffer
				_ = run(ctx, cancel, a.model, &out, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}))
				if !strings.HasPrefix(out.String(), want) {
					t.Errorf("wrote %q", out.String())
				}
				if got := plans(t, dataDir); (len(got) == 0) != fails {
					t.Errorf("files %q", got)
				}
			})
		}
	}
}

func TestPreview_TopOfATallBlock(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old")
	a.press("p")
	a.preview.plan.RulesChanged = true
	a.send(tea.WindowSizeMsg{Width: 40, Height: 10})
	for _, key := range []string{"g", "home", "pgup"} {
		a.press("g", "down", "down")
		if a.preview.at != 0 || a.preview.skip == 0 {
			t.Fatalf("block %d, skip %d", a.preview.at, a.preview.skip)
		}
		a.press(key)
		if a.preview.at != 0 || a.preview.skip != 0 {
			t.Errorf("%s: block %d, skip %d", key, a.preview.at, a.preview.skip)
		}
	}
}

func TestPreview_EndOnASmallScreen(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {80, 10}, {80, 8}, {60, 10}, {40, 12}, {40, 10}} {
		a, _, _ := setupPlan(t, "Documents/old")
		a.press("p")
		a.preview.plan.Unjudged = 2
		a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		a.press("s")
		a.shows("Saved the plan")
		a.press("end", "g", "end")
		last := 0
		for range 14 {
			a.press("down")
			if a.preview.skip < last {
				t.Errorf("%v: down jumped back", size)
			}
			last = a.preview.skip
		}
	}
}

func TestPreview_FitsAndIsSafe(t *testing.T) {
	const evil = "bad\x1b[2J\r\n\u202egpj"
	a, _, _ := setupPlan(t, "Documents/"+evil, "Documents/"+strings.Repeat("long", 60), "Music/"+evil)
	a.volume = func(string) (mount.Volume, error) { return mount.Volume{}, errors.New(evil) }
	a.press("p")
	v := a.preview
	v.plan.Unjudged, v.plan.RulesChanged = 2, true
	v.plan.Index, v.plan.Entries[0].Reason = evil, evil
	v.plan.Entries[0].Warnings = []string{evil, strings.Repeat("careful ", 40)}
	v.plan.Destinations[0].Root = "/" + evil
	a.shows(`~/Documents/bad\x1b[2J\r\n\u202egpj`, `~/Music/bad\x1b[2J\r\n\u202egpj`, `it can't be checked: bad\x1b[2J`, `at /bad\x1b[2J`, `diskmap classify 'bad\x1b[2J`)
	sizes := [][2]int{{200, 60}, {80, 24}, {80, 12}, {40, 16}, {30, 8}, {20, 5}, {10, 3}, {1, 1}}
	for state, change := range map[string]func(){
		"preview": func() { v.saving, v.saved, v.saveErr = false, "", nil },
		"saving":  func() { v.saving = true },
		"saved":   func() { v.saving, v.saved = false, "/"+evil+strings.Repeat("/long", 40) },
		"failed, all left out": func() {
			v.saving, v.saved, v.saveErr = false, "", errors.New(evil+strings.Repeat(" reason", 40))
			for _, e := range v.plan.Entries {
				v.left[e.ID] = true
			}
		},
	} {
		clear(v.left)
		change()
		for _, size := range sizes {
			a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			a.press("g")
			seen := ""
			for range 150 {
				text := a.text()
				seen += text + "\n"
				lines := strings.Split(text, "\n")
				if len(lines) > size[1] {
					t.Fatalf("%s, %v: %d lines", state, size, len(lines))
				}
				for _, line := range lines {
					if ansi.StringWidth(line) > size[0] || strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsPrint(r) }) {
						t.Fatalf("%s, %v: bad line %q", state, size, line)
					}
				}
				if size[1] >= 5 && !strings.Contains(text, ">") && v.skip == 0 {
					t.Fatalf("%s, %v: the selected row is not visible:\n%s", state, size, text)
				}
				a.press("down")
			}
			if size[1] < 8 {
				continue
			}
			body, _, _ := a.previewView() // with the end selected
			for _, line := range body {
				if line := strings.TrimLeft(ansi.Truncate(ansi.Strip(line), size[0], "…"), "> "); !strings.Contains(seen, line) {
					t.Errorf("%s, %v: %q never shows", state, size, line)
				}
			}
		}
	}
	v.plan, v.err = nil, errors.New(evil)
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.shows(`Problem: bad\x1b[2J`, "Press r to try again")
}
