package apply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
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
	_ "unsafe" // for go:linkname

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

// Tests can't mount a second volume, so they replace what these packages replace in their own tests.
var (
	//go:linkname planLstat github.com/llbbl/diskmap/internal/plan.lstat
	planLstat func(path string, st *unix.Stat_t) error
	//go:linkname transferHook github.com/llbbl/diskmap/internal/transfer.hook
	transferHook func(step, path string)
	//go:linkname transferInto github.com/llbbl/diskmap/internal/transfer.into
	transferInto func(f *os.File) io.Writer
	//go:linkname transferFlush github.com/llbbl/diskmap/internal/transfer.flushOne
	transferFlush func(f *os.File, drive bool) error
)

const (
	big       = report.LargeFile + 1
	elsewhere = 1000 // is added to the device of the drive
)

// world is a made-up home folder and drive, with a saved plan for the folder Documents/old, for the files
// directly in Videos, or for both.
type world struct {
	t                       *testing.T
	base, home, drive, data string
	old, videos             string            // sources
	path                    string            // of the plan
	whole                   string            // of the plan with all entries, once only has made others
	originals               map[string]string // before the first run
	volume                  mount.Volume
	steps                   []string // that hook had
	at                      string   // the step at which do runs, once
	do                      func()
	progress                func(Progress)
	kinds                   []plan.Kind // of the entries
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func replace[T any](t *testing.T, what *T, with T) {
	t.Helper()
	old := *what
	*what = with
	t.Cleanup(func() { *what = old })
}

// holes writes zeros as a hole, because every entry needs a large file.
type holes struct {
	f    *os.File
	size int64
}

var zeros = make([]byte, 1<<20)

func (h *holes) Write(b []byte) (int, error) {
	at := h.size
	h.size += int64(len(b))
	if len(b) <= len(zeros) && bytes.Equal(b, zeros[:len(b)]) {
		return len(b), h.f.Truncate(h.size)
	}
	return h.f.WriteAt(b, at)
}

func newWorld(t *testing.T, kinds ...plan.Kind) *world {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	w := &world{t: t, base: base, home: base + "/home", drive: base + "/drive", data: base + "/data",
		old: base + "/home/Documents/old", videos: base + "/home/Videos"}
	must(t, os.Mkdir(w.drive, 0o755), os.Mkdir(w.data, 0o755), os.Mkdir(base+"/conf", 0o755))
	t.Setenv("HOME", w.home)
	t.Setenv("DISKMAP_CONFIG", base+"/conf/config.toml")
	w.config("")

	real := planLstat
	replace(t, &planLstat, func(path string, st *unix.Stat_t) error {
		err := real(path, st)
		if config.Within(w.drive, path) {
			for range elsewhere { // the type differs between systems
				st.Dev++
			}
		}
		return err
	})
	replace(t, &transferInto, func(f *os.File) io.Writer { return &holes{f: f} })
	replace(t, &transferFlush, func(*os.File, bool) error { return nil }) // slow, and its own tests cover it
	replace(t, &transferHook, func(step, path string) { w.step(step + " " + path) })
	replace(t, &hook, w.step)
	var st unix.Stat_t
	must(t, planLstat(w.drive, &st))
	w.volume = mount.Volume{Mounted: true, UUID: "U-1", Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}

	w.file(w.home+"/new", 1, 1)
	w.file(w.home+"/Documents/new", 1, 1)
	w.file(w.home+"/Videos/new/new", 1, 1)
	if len(kinds) == 0 {
		kinds = []plan.Kind{plan.Folder, plan.Files}
	}
	if slices.Contains(kinds, plan.Folder) {
		w.file(w.old+"/film", big, 800)
		w.file(w.old+"/sub/small", 10, 700)
		w.file(w.old+"/sub/.DS_Store", 6, 700)
		at := unix.NsecToTimespec(time.Now().AddDate(-3, 0, 0).UnixNano())
		must(t, os.Link(w.old+"/film", w.old+"/sub/film again"), os.Symlink("sub/small", w.old+"/link"),
			unix.UtimesNanoAt(unix.AT_FDCWD, w.old+"/link", []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW),
			os.Chtimes(w.old+"/sub", time.Unix(at.Unix()), time.Unix(at.Unix())), os.Chmod(w.old, 0o555))
	}
	if slices.Contains(kinds, plan.Files) {
		w.file(w.videos+"/clip", big+5, 800)
		w.file(w.videos+"/notes", 20, 800)
		w.file(w.videos+"/.DS_Store", 6, 800)
		must(t, os.Link(w.videos+"/notes", w.videos+"/notes again"))
		w.file(w.videos+"/app/go.mod", 5, 1) // with a project in it, only its own files are user data
	}
	w.kinds = kinds
	t.Cleanup(func() { // read-only folders can't be emptied
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})

	cfg, err := config.Load()
	must(t, err)
	scan, err := walk.Scan(t.Context(), walk.Request{Roots: []string{w.home}, OneFilesystem: true, DataDir: w.data}, nil)
	must(t, err)
	_, err = classify.Run(t.Context(), classify.Request{Path: scan.Path, Home: w.home, Rules: cfg.Rules, Now: time.Now()}, nil)
	must(t, err)
	made, err := plan.Make(t.Context(), plan.Request{Index: scan.Path, Home: w.home, Config: cfg, LastUsed: longAgo, Volume: w.lookup})
	must(t, err)
	if len(made.Entries) != len(kinds) || len(kinds) == 2 && made.Entries[0].Kind == made.Entries[1].Kind {
		t.Fatalf("entries %+v, undecided %+v", made.Entries, made.Undecided)
	}
	w.path, err = made.Save(t.Context(), w.data)
	must(t, err)
	w.originals = snapshot(t, w.home)
	return w
}

// config writes the config with more lines for the scan.
func (w *world) config(scan string) {
	w.t.Helper()
	must(w.t, os.WriteFile(w.base+"/conf/config.toml", fmt.Appendf(nil,
		"data_dir = %q\n[scan]\n%s\n[rules]\nmin_unused_size = 0\n[destinations.nas]\nroot = %q\n[destinations.nas.mirror]\n\"~/Documents\" = %q\n\"~/Videos\" = %q\n",
		w.data, scan, w.drive, w.drive+"/Docs", w.drive+"/Videos"), 0o600))
}

func (w *world) file(path string, size int64, days int) {
	w.t.Helper()
	at := time.Now().AddDate(0, 0, -days)
	must(w.t, os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("x"), 0o600), os.Truncate(path, size), os.Chtimes(path, at, at))
}

func longAgo(_ context.Context, paths []string) ([]time.Time, error) {
	return slices.Repeat([]time.Time{time.Now().AddDate(0, 0, -600)}, len(paths)), nil
}

func (w *world) lookup(root string) (mount.Volume, error) {
	if _, err := os.Lstat(root); err != nil {
		return mount.Volume{}, err
	}
	return w.volume, nil
}

func (w *world) step(name string) {
	w.steps = append(w.steps, name)
	if name == w.at {
		w.at = ""
		w.do()
	}
}

// on runs do at the next time of a step.
func (w *world) on(step string, do func()) { w.at, w.do = step, do }

func (w *world) request() Request {
	w.t.Helper()
	f, err := plan.Read(w.t.Context(), w.path)
	must(w.t, err)
	return Request{File: f, Home: w.home, LastUsed: longAgo, Volume: w.lookup, Progress: w.progress}
}

func (w *world) run(ctx context.Context) (Result, error) {
	w.t.Helper()
	req := w.request()
	res, err := Run(ctx, req, req.File.Code)
	w.untouched()
	if w.at != "" {
		w.t.Fatalf("step %q never came, but %q", w.at, w.steps)
	}
	return res, err
}

// other makes another plan of the file, with the same entries.
func (w *world) other() {
	w.t.Helper()
	must(w.t, os.WriteFile(w.path, append(must1(os.ReadFile(w.path)), '\n'), 0o600))
}

// noUUID makes the drive one without a UUID, also in the plan.
func (w *world) noUUID() {
	w.t.Helper()
	w.volume.UUID = ""
	must(w.t, os.WriteFile(w.path, bytes.ReplaceAll(must1(os.ReadFile(w.path)), []byte("U-1"), nil), 0o600))
}

type crash struct{}

// crashes runs until a step and stops there, like a process that is killed.
func (w *world) crashes(step string) {
	w.t.Helper()
	w.on(step, func() { panic(crash{}) })
	defer func() {
		if got := recover(); got != (crash{}) {
			w.t.Fatalf("no crash at %q: %v", step, got)
		}
		w.untouched()
	}()
	_, err := w.run(w.t.Context())
	w.t.Fatalf("the run ended: %v", err)
}

func (w *world) untouched() {
	w.t.Helper()
	equal(w.t, "originals", w.originals, snapshot(w.t, w.home))
}

func equal(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	if !maps.Equal(want, got) {
		t.Errorf("%s were\n%v\nand are\n%v", what, want, got)
	}
}

// snapshot has everything but the last access, which reading can change.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	must(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err = errors.Join(err, unix.Lstat(path, &st)); err != nil {
			return err
		}
		content := ""
		if d.Type().IsRegular() && st.Size < 1<<20 {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content = fmt.Sprintf("%x", sha256.Sum256(b))
		}
		got[path] = fmt.Sprint(st.Ino, st.Nlink, st.Mode, st.Uid, st.Gid, st.Size, st.Mtim, st.Ctim, content)
		return nil
	}))
	return got
}

// complete checks that all copies are there, are recorded as verified, and that nothing is left over.
func (w *world) complete() {
	w.t.Helper()
	for _, kind := range w.kinds {
		source, target := w.old, w.drive+"/Docs/old"
		if kind == plan.Files {
			source, target = w.videos, w.drive+"/Videos"
		}
		must(w.t, filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if kind == plan.Files && d.IsDir() {
				if path == source {
					return nil
				}
				return fs.SkipDir
			}
			rel, _ := filepath.Rel(source, path)
			var a, b unix.Stat_t
			if err := errors.Join(unix.Lstat(path, &a), unix.Lstat(filepath.Join(target, rel), &b)); err != nil {
				return err
			}
			if a.Mode != b.Mode || a.Mtim.Nano() != b.Mtim.Nano() || !d.IsDir() && (a.Size != b.Size || a.Nlink != b.Nlink) {
				w.t.Errorf("%s is %v, and its copy is %v", path, a, b)
			}
			return nil
		}))
	}
	if left, err := filepath.Glob(w.drive + "/.diskmap-staging/*"); err != nil || len(left) != 0 {
		w.t.Errorf("staging has %q, %v", left, err)
	}
	if got := w.states(); got["verified"] != len(w.kinds) || got["copying"] != 0 {
		w.t.Errorf("the record has %v", got)
	}
}

func (w *world) states() map[string]int {
	w.t.Helper()
	list, err := moves.Read(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	if len(list.Notes) > 0 {
		w.t.Errorf("the record has notes %q", list.Notes)
	}
	got := map[string]int{}
	for _, m := range list.Moves {
		got[m.State.String()]++
	}
	return got
}

// ends runs the same plan again, which must copy the rest and leave everything right.
func (w *world) ends(before, copied int) {
	w.t.Helper()
	res, err := w.run(w.t.Context())
	if err != nil || len(res.Before) != before || len(res.Copied) != copied || len(res.Left) != 0 {
		w.t.Fatalf("the next run: %v, %d before, %d copied, %d left", err, len(res.Before), len(res.Copied), len(res.Left))
	}
	w.complete()
}

func (w *world) fails(err error, wants ...string) {
	w.t.Helper()
	for _, want := range wants {
		if err == nil || !strings.Contains(err.Error(), want) {
			w.t.Errorf("err = %v, want %q", err, want)
		}
	}
}

func (w *world) check() (Checked, error) {
	w.t.Helper()
	before := snapshot(w.t, w.base)
	res, err := Check(w.t.Context(), w.request())
	equal(w.t, "files before a check", before, snapshot(w.t, w.base))
	return res, err
}

func TestRun_WrongCodeWritesNothing(t *testing.T) {
	w := newWorld(t)
	before := snapshot(t, w.base)
	code := w.request().File.Code
	for _, wrong := range []string{"", code[:11], code + "0", strings.ToUpper(code) + " ", "000000000000"} {
		if _, err := Run(t.Context(), w.request(), wrong); err == nil || !strings.Contains(err.Error(), "doesn't approve") {
			t.Errorf("%q: %v", wrong, err)
		}
	}
	must(t, os.WriteFile(w.path+"2", append(must1(os.ReadFile(w.path)), '\n'), 0o600))
	w.path += "2"
	if _, err := Run(t.Context(), w.request(), code); err == nil {
		t.Error("the code of the file before it was changed was accepted")
	}
	must(t, os.Remove(w.path))
	delete(before, w.data+"/plans") // its time changed
	after := snapshot(t, w.base)
	delete(after, w.data+"/plans")
	equal(t, "files", before, after)
}

func must1[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestRun_CopiesOnce(t *testing.T) {
	w := newWorld(t)
	last := map[string]Progress{}
	w.progress = func(p Progress) { last[fmt.Sprint(p.Entry.Kind, " ", p.Phase)] = p }
	if res, err := w.check(); err != nil || len(res.Plan.Entries) != 2 || len(res.Before)+len(res.Interrupted)+len(res.Notes) != 0 {
		t.Fatalf("check before: %+v, %v", res, err)
	}
	w.ends(0, 2)
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		for _, phase := range []Phase{Copying, Reading} {
			// Links have no contents to read.
			if p := last[fmt.Sprint(kind, " ", phase)]; p.Bytes < big || p.Bytes > p.Entry.Logical || p.Bytes < p.Entry.Logical-20 {
				t.Errorf("%s, phase %d: %d of %d bytes", kind, phase, p.Bytes, p.Entry.Logical)
			}
		}
	}
	list, err := moves.Read(w.data, w.base+"/conf/config.toml")
	must(t, err)
	for _, m := range list.Moves {
		if want := fmt.Sprintf("%x", sha256.Sum256(must1(os.ReadFile(w.path)))); m.Plan != want || m.VolumeUUID != "U-1" {
			t.Errorf("recorded %+v, want plan %s", m, want)
		}
	}
	if res, err := w.check(); err != nil || res.Plan != nil || len(res.Before) != 2 {
		t.Errorf("check after: %+v, %v", res, err)
	}
	archive := snapshot(t, w.drive)
	w.ends(2, 0)
	equal(t, "copies", archive, snapshot(t, w.drive))
}

// What was copied stays that way when someone looks at it, or adds something of their own.
func TestRun_ArchiveInUse(t *testing.T) {
	w := newWorld(t)
	w.ends(0, 2)
	w.file(w.drive+"/Videos/other", 1, 0)
	for _, change := range []func(path string){
		func(path string) { w.file(path, 8196, 0) },
		func(path string) { must(t, os.Remove(path)) },
	} {
		change(w.drive + "/Docs/old/sub/.DS_Store")
		change(w.drive + "/Videos/.DS_Store")
		if res, err := w.check(); err != nil || len(res.Before) != 2 {
			t.Errorf("check: %+v, %v", res, err)
		}
		if res, err := w.run(t.Context()); err != nil || len(res.Before) != 2 {
			t.Errorf("run: %+v, %v", res, err)
		}
	}
}

// begun is how many moves were recorded so far.
func (w *world) begun() (n int) {
	for _, step := range w.steps {
		if step == "begun" {
			n++
		}
	}
	return n
}

func TestRun_CrashBeforePublish(t *testing.T) {
	for kind, steps := range map[plan.Kind][]string{
		plan.Folder: {"rechecked", "begun", "listed ", "opened film", "copied sub", "checked ", "copied", "verified", "publish old"},
		plan.Files:  {"begun", "copied notes", "copied", "verified", "publish .DS_Store"},
	} {
		t.Run(string(kind), func(t *testing.T) {
			w := newWorld(t, kind)
			for _, step := range steps {
				w.crashes(step) // after cleaning up what the crash before left
				unfinished := 1
				if step == "rechecked" {
					unfinished = 0
				}
				if got := w.states(); got["copying"]+got["verified"] != unfinished || got["failed"] != w.begun()-unfinished {
					t.Errorf("after %q, the record has %v", step, got)
				}
				if res, err := w.check(); err != nil || len(res.Before) != 0 || res.Plan == nil {
					t.Errorf("check after %q: %+v, %v", step, res, err)
				}
			}
			w.ends(0, 1)
		})
	}
}

func TestRun_CrashAfterPublish(t *testing.T) {
	for kind, steps := range map[plan.Kind][]string{
		plan.Folder: {"published old", "published", "removed marker", "discarded"},
		plan.Files:  {"published .DS_Store", "published clip", "published notes again", "published", "removed marker"},
	} {
		for _, step := range steps {
			t.Run(string(kind)+" "+step, func(t *testing.T) {
				w := newWorld(t, kind)
				w.crashes(step)
				part := step == "published .DS_Store" || step == "published clip"
				if res, err := w.check(); err != nil || res.Plan != nil || part && len(res.Interrupted) != 1 || !part && len(res.Before) != 1 {
					t.Errorf("check: %+v, %v", res, err)
				}
				w.ends(1, 0)
			})
		}
	}
}

// An interruption can also come while an earlier one is cleaned up.
func TestRun_CrashDuringCleanUp(t *testing.T) {
	for _, uuid := range []bool{true, false} {
		t.Run(fmt.Sprintf("nothing published, UUID %t", uuid), func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			if !uuid {
				w.noUUID()
			}
			for _, begun := range []string{"copied", "verified"} {
				for _, step := range []string{begun, "given up", "removed partial/film", "removed marker"} {
					w.crashes(step)
					if res, err := w.check(); err != nil || len(res.Interrupted) != 1 || res.Plan == nil {
						t.Errorf("check after %q: %+v, %v", step, res, err)
					}
				}
			}
			w.ends(0, 1)
		})
	}
	t.Run("a part published", func(t *testing.T) {
		w := newWorld(t, plan.Files)
		for _, step := range []string{"published clip", "published notes", "published notes again", "removed marker"} {
			w.crashes(step)
		}
		w.ends(1, 0)
	})
}

func TestRun_Stopped(t *testing.T) {
	stopped := func(t *testing.T, w *world, step string, copied int) {
		t.Helper()
		before := w.states()
		started := 0
		w.progress = func(p Progress) {
			if p.Phase == Started {
				started++
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		w.on(step, cancel)
		res, err := w.run(ctx)
		if !errors.Is(err, context.Canceled) || len(res.Copied) != copied || len(res.Copied)+len(res.Left) != len(w.kinds) {
			t.Fatalf("%q: %+v, %v", step, res, err)
		}
		if started != 1 {
			t.Errorf("%q: %d entries were started", step, started)
		}
		if got := w.states(); got["copying"] != 0 || got["verified"] != before["verified"]+copied {
			t.Errorf("after %q, the record has %v", step, got)
		}
		if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*"); len(left) != 0 {
			t.Errorf("after %q, staging has %q", step, left)
		}
	}
	t.Run("before publish", func(t *testing.T) {
		w := newWorld(t, plan.Folder)
		for _, step := range []string{"rechecked", "read film", "reread film", "copied"} {
			stopped(t, w, step, 0)
		}
		w.ends(0, 1)
	})
	for _, step := range []string{"verified", "publish"} { // the entry is published to the end
		t.Run(step, func(t *testing.T) {
			w := newWorld(t)
			if step == "publish" {
				step = map[plan.Kind]string{plan.Folder: "publish old", plan.Files: "publish clip"}[w.entries()[0].Kind]
			}
			stopped(t, w, step, 1)
			w.ends(1, 1)
		})
	}
}

// entries returns the plan in the order of a run.
func (w *world) entries() []plan.Entry {
	w.t.Helper()
	res, err := w.check()
	must(w.t, err)
	return res.Plan.Entries
}

func TestRun_SourceChangesBeforeItsTurn(t *testing.T) {
	w := newWorld(t)
	last := w.entries()[1]
	w.on("discarded", func() { // of the first entry
		w.file(last.Source+"/more", 30, 700)
		w.originals = snapshot(t, w.home)
	})
	if last.Kind == plan.Folder {
		must(t, os.Chmod(w.old, 0o755))
		w.originals = snapshot(t, w.home)
	}
	res, err := w.run(t.Context())
	w.fails(err, "its files changed")
	if len(res.Copied) != 1 || len(res.Left) != 1 || res.Left[0].ID != last.ID || exists(last.Destination+"/more") {
		t.Errorf("%+v", res)
	}
	if got := w.states(); got["verified"] != 1 || w.begun() != 1 {
		t.Errorf("the record has %v", got)
	}
}

func TestRun_SourceChangesAfterTheCheck(t *testing.T) {
	for step, want := range map[string]string{
		"begun":   "isn't what was approved",
		"listed ": "changed or replaced during the copy",
	} {
		t.Run(step, func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			w.on(step, func() {
				w.file(w.old+"/sub/small", 30, 700)
				w.originals = snapshot(t, w.home)
			})
			res, err := w.run(t.Context())
			w.fails(err, want)
			if len(res.Copied) != 0 || len(res.Left) != 1 || exists(w.drive+"/Docs") {
				t.Errorf("%+v", res)
			}
			if got := w.states(); got["failed"] != 1 || len(got) != 1 {
				t.Errorf("the record has %v", got)
			}
			_, err = w.run(t.Context())
			w.fails(err, "its files changed")
		})
	}
}

func TestRun_TargetTaken(t *testing.T) {
	t.Run("folder", func(t *testing.T) {
		w := newWorld(t, plan.Folder)
		foreign := w.drive + "/Docs/old/film"
		w.on("verified", func() { w.file(foreign, 3, 5) })
		_, err := w.run(t.Context())
		w.fails(err, "exist")
		if got := w.states(); got["failed"] != 1 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
		_, err = w.run(t.Context())
		w.fails(err, "something is already at its target")
		if st, err := os.Lstat(foreign); err != nil || st.Size() != 3 {
			t.Errorf("%v, %v", st, err)
		}
		must(t, os.RemoveAll(w.drive+"/Docs/old"))
		w.ends(0, 1)
	})
	t.Run("after a crash, for another plan", func(t *testing.T) {
		w := newWorld(t)
		w.crashes("verified")
		taken := w.drive + "/Videos/notes"
		if got := must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/film")); len(got) == 1 {
			taken = w.drive + "/Docs/old/film"
		}
		w.file(taken, 3, 5)
		w.other()
		_, err := w.run(t.Context())
		w.fails(err, "it is not in a plan made now: something is already at its target")
		if got := w.states(); got["failed"] != 1 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
	})
	t.Run("one of several files", func(t *testing.T) {
		w := newWorld(t, plan.Files)
		foreign := w.drive + "/Videos/notes"
		w.on("published clip", func() { w.file(foreign, 3, 5) })
		_, err := w.run(t.Context())
		w.fails(err, "exist", ".diskmap-staging")
		_, err = w.run(t.Context())
		w.fails(err, `something else is at the target as "notes"`, "Nothing was changed", ".diskmap-staging")
		if st, err := os.Lstat(foreign); err != nil || st.Size() != 3 {
			t.Errorf("%v, %v", st, err)
		}
		must(t, os.Remove(foreign))
		w.ends(1, 0) // it goes on with the part that is staged
	})
}

func TestRun_ChangesAfterTheFirstCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *world)
		want   string
	}{
		"excluded": {func(w *world) { w.config(fmt.Sprintf("exclude = [%q]", w.old+"/sub")) }, "which the config excludes"},
		"data_dir": {func(w *world) {
			data := w.data
			w.data += "2"
			must(w.t, os.Mkdir(w.data, 0o755))
			w.config("")
			w.data = data
		}, "data_dir in the config changed"},
		"config gone":  {func(w *world) { must(w.t, os.Rename(w.base+"/conf/config.toml", w.base+"/conf/x")) }, "load config"},
		"other volume": {func(w *world) { w.volume.UUID = "U-2" }, `with the UUID "U-2"`},
		"not mounted":  {func(w *world) { w.volume.Mounted = false }, "plain folder"},
		"full":         {func(w *world) { w.volume.Free = 1 << 30 }, "enough room"},
		"target taken": {func(w *world) { w.file(w.drive+"/Docs/OLD/x", 1, 1) }, "its target"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			w.progress = func(p Progress) {
				if p.Phase == Started {
					tc.change(w)
				}
			}
			res, err := w.run(t.Context())
			w.fails(err, tc.want)
			if len(res.Left) != 1 || w.begun() != 0 || exists(w.drive+"/.diskmap-staging") {
				t.Errorf("%+v", res)
			}
		})
	}
}

func TestRun_RootReplacedDuringTheCheck(t *testing.T) {
	w := newWorld(t)
	calls, replaced := 0, false
	req := w.request()
	req.LastUsed = func(ctx context.Context, paths []string) ([]time.Time, error) {
		if calls++; calls == 3 { // the first check asks once for each entry
			replaced = true
			must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755))
		}
		return longAgo(ctx, paths)
	}
	res, err := Run(t.Context(), req, req.File.Code)
	w.fails(err, "another folder or drive came to")
	if !replaced || len(res.Copied) != 0 || len(must1(os.ReadDir(w.drive))) != 0 {
		t.Errorf("replaced %t, %+v", replaced, res)
	}
}

func TestRun_RecordFails(t *testing.T) {
	for _, step := range []string{"rechecked", "copied"} {
		t.Run(step, func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			record := w.base + "/conf/moves.db"
			staged := 0
			w.on(step, func() { must(t, os.Rename(record, record+"2")) })
			res, err := w.run(t.Context())
			w.fails(err, "moves.db")
			if len(res.Copied) != 0 || exists(w.drive+"/Docs") || exists(w.drive+"/Videos") {
				t.Errorf("%+v", res)
			}
			if step == "copied" {
				staged = 1
				w.fails(err, "until the next run")
			}
			if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*"); len(left) != staged {
				t.Errorf("staging has %q, want %d", left, staged)
			}
			must(t, os.Rename(record+"2", record))
			w.ends(0, 1)
		})
	}
}

func TestRun_TwoAtOnce(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.on("copied", func() {
		req := w.request()
		if _, err := Run(t.Context(), req, req.File.Code); err == nil || !strings.Contains(err.Error(), "another run") {
			t.Errorf("the second run: %v", err)
		}
	})
	w.ends(0, 1)
}

// With its drive gone, an earlier copy only seems to be missing.
func TestRun_DriveGone(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.ends(0, 1)
	must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755))
	w.volume.Mounted = false
	_, err := w.run(t.Context())
	w.fails(err, "plain folder")
	if got := w.states(); got["verified"] != 1 || len(got) != 1 {
		t.Errorf("the record has %v", got)
	}
}

// begin records a move of another plan that was interrupted, and gives it a staging folder.
func (w *world) begin(root, uuid string) (staging string) {
	w.t.Helper()
	r, err := moves.Open(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	id, err := r.Begin(moves.Move{Plan: "other", Entry: "e", Source: "/home/me/x", DestinationName: "nas", Root: root, Destination: root + "/x",
		VolumeUUID: uuid, Kind: plan.Folder, Files: 1, Bytes: 1})
	staging = root + "/.diskmap-staging/" + id
	must(w.t, err, r.Close(), os.MkdirAll(staging+"/partial", 0o700))
	return staging
}

func TestRun_LeavesOtherDestinationsAlone(t *testing.T) {
	w := newWorld(t, plan.Files)
	other := w.base + "/other drive"
	left := []string{w.begin(other, "U-1"), w.begin(w.drive, "U-9")}
	mine := w.begin(w.drive, "U-1")
	res, err := w.run(t.Context())
	if err != nil || len(res.Copied) != 1 || len(res.Before) != 0 {
		t.Errorf("%+v, %v", res, err)
	}
	for _, path := range left {
		if !exists(path + "/partial") {
			t.Errorf("%s was removed", path)
		}
	}
	if exists(mine) {
		t.Errorf("%s was not removed", mine)
	}
	if got := w.states(); got["copying"] != 2 || got["failed"] != 1 || got["verified"] != 1 {
		t.Errorf("the record has %v", got)
	}
}

// A leftover with something unknown in it stops the run, and stays as it is.
func TestRun_LeftoverWithUnknownFile(t *testing.T) {
	w := newWorld(t)
	staging := w.begin(w.drive, "U-1")
	w.file(staging+"/partial/mine", 1, 1)
	res, err := w.run(t.Context())
	w.fails(err, staging, "doesn't belong to the move")
	if len(res.Copied) != 0 || !exists(staging+"/partial/mine") || w.states()["copying"] != 1 {
		t.Errorf("%+v, %v", res, w.states())
	}
}

func TestRun_CopyChangedSince(t *testing.T) {
	w := newWorld(t)
	w.ends(0, 2)
	must(t, os.Chmod(w.drive+"/Docs/old", 0o755))
	aside := w.drive + "/aside"
	for _, tc := range []struct {
		name, path string
		put        func(path string) // in place of what was there
	}{
		{"size", "/Videos/clip", func(path string) { w.file(path, 7, 800) }},
		{"time", "/Docs/old/film", func(path string) { w.file(path, big, 790) }},
		{"one gone", "/Videos/notes", func(string) {}},
		{"kind", "/Docs/old/sub/small", func(path string) { must(t, os.Mkdir(path, 0o755)) }},
		{"kind of a Finder file", "/Videos/.DS_Store", func(path string) { must(t, os.Mkdir(path, 0o755)) }},
		{"kind of a folder", "/Docs/old/sub", func(path string) { must(t, os.Symlink("../../aside", path)) }},
		{"time of a link", "/Docs/old/link", func(path string) { must(t, os.Symlink("sub/small", path)) }},
		{"link", "/Docs/old/link", func(path string) {
			var st unix.Stat_t
			must(t, os.Symlink("elsewhere", path), unix.Lstat(w.old+"/link", &st),
				unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{st.Mtim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW))
		}},
		{"behind a link", "/Docs", func(path string) { must(t, os.Symlink("aside", path)) }},
	} {
		must(t, os.Rename(w.drive+tc.path, aside))
		tc.put(w.drive + tc.path)
		archive := snapshot(t, w.drive)
		_, err := w.check()
		w.fails(err, "isn't all as it was recorded")
		_, err = w.run(t.Context())
		w.fails(err, "isn't all as it was recorded")
		if t.Failed() {
			t.Fatal(tc.name)
		}
		equal(t, tc.name+": copies", archive, snapshot(t, w.drive))
		must(t, os.RemoveAll(w.drive+tc.path), os.Rename(aside, w.drive+tc.path))
	}
	must(t, os.RemoveAll(w.drive+"/Docs"))
	if res, err := w.check(); err != nil || len(res.Before) != 1 || len(res.Plan.Entries) != 1 {
		t.Errorf("check: %+v, %v", res, err)
	}
	w.ends(1, 1)
}

// Someone may do what they like with an archive, and later plans must still work.
func TestRun_CopyOfAnotherPlanChangedSince(t *testing.T) {
	w := newWorld(t)
	w.ends(0, 2)
	must(t, os.Remove(w.drive+"/Videos/notes"), os.Chmod(w.drive+"/Docs/old", 0o755), os.RemoveAll(w.drive+"/Docs/old"))
	w.other()
	_, err := w.run(t.Context())
	w.fails(err, "something is already at its target "+w.drive+"/Videos/")
	if got := w.states(); got["verified"] != 2 || len(got) != 1 {
		t.Errorf("the record has %v", got)
	}
}

// A copy that is not at its target may be on another drive, or somewhere else on the same one.
func TestRun_CopyGone(t *testing.T) {
	swap := func(w *world) { must(w.t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755)) }
	rename := func(w *world) { must(w.t, os.Rename(w.drive+"/Docs", w.drive+"/Documents")) }
	for name, tc := range map[string]struct {
		uuid, other, full bool
		change            func(w *world)
		want              string
	}{
		"other share":                      {false, false, false, swap, "but it isn't there now"},
		"other share, refused":             {false, false, true, swap, "/drive/Docs/old\" before"},
		"other share, other plan refused":  {false, true, true, swap, "enough room"},
		"folder renamed, refused":          {true, false, true, rename, "enough room"},
		"folder renamed, other plan, same": {true, true, true, rename, "enough room"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			if !tc.uuid {
				w.noUUID()
			}
			w.ends(0, 1)
			tc.change(w)
			if tc.other {
				w.other()
			}
			if tc.full {
				w.volume.Free = 1 << 30
			}
			archive := snapshot(t, w.drive)
			_, err := w.check()
			w.fails(err, tc.want)
			_, err = w.run(t.Context())
			w.fails(err, tc.want)
			equal(t, "files on the drive", archive, snapshot(t, w.drive))
			if got := w.states(); got["verified"] != 1 || len(got) != 1 {
				t.Errorf("the record has %v", got)
			}
		})
	}
	t.Run("folder renamed after a crash, other plan", func(t *testing.T) {
		w := newWorld(t, plan.Folder)
		w.crashes("published old")
		rename(w)
		w.other()
		if res, err := w.run(t.Context()); err != nil || len(res.Copied) != 1 {
			t.Errorf("%+v, %v", res, err)
		}
		if got := w.states(); got["verified"] != 2 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
	})
	t.Run("other plan copies", func(t *testing.T) {
		w := newWorld(t, plan.Folder)
		w.noUUID()
		w.ends(0, 1)
		swap(w)
		w.other()
		if res, err := w.run(t.Context()); err != nil || len(res.Copied) != 1 {
			t.Errorf("%+v, %v", res, err)
		}
		if got := w.states(); got["verified"] != 2 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
	})
}

func TestRun_RefusedSaysWhatIsLeft(t *testing.T) {
	w := newWorld(t)
	w.volume.Free = 1 << 30
	res, err := w.run(t.Context())
	w.fails(err, "enough room")
	if len(res.Left) != 2 {
		t.Errorf("%+v", res)
	}
}

// What could not be flushed only looks complete, so it doesn't count until Publish passed.
func TestRun_PublishFails(t *testing.T) {
	for kind, last := range map[plan.Kind]string{plan.Folder: "published old", plan.Files: "published notes again"} {
		for _, crashes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, crash %t", kind, crashes), func(t *testing.T) {
				w := newWorld(t, kind)
				broken := true
				replace(t, &transferFlush, func(*os.File, bool) error {
					if broken && slices.Contains(w.steps, last) {
						return errors.New("broken drive")
					}
					return nil
				})
				if crashes {
					w.crashes("not published")
				}
				for range 2 { // the second time, or after a crash the first, it is during clean-up
					res, err := w.run(t.Context())
					w.fails(err, "broken drive", ".diskmap-staging")
					if len(res.Before)+len(res.Copied) != 0 {
						t.Errorf("%+v", res)
					}
					if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*/marker"); len(left) != 1 || w.states()["verified"] != 1 {
						t.Errorf("staging has %q, the record %v", left, w.states())
					}
				}
				broken = false
				w.ends(1, 0)
			})
		}
	}
}

// Publish found something in its way that has the names, sizes and times of the copy.
func TestRun_ForeignLooksLikeTheCopy(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("verified")
	for _, name := range []string{".DS_Store", "clip", "notes", "notes again"} {
		st := must1(os.Stat(w.videos + "/" + name))
		w.file(w.drive+"/Videos/"+name, st.Size(), 1)
		must(t, os.Chtimes(w.drive+"/Videos/"+name, st.ModTime(), st.ModTime()))
	}
	foreign := snapshot(t, w.drive+"/Videos")
	_, err := w.check()
	w.fails(err, "something is already at its target")
	w.crashes("given up")
	res, err := w.run(t.Context())
	w.fails(err, "something is already at its target")
	if got := w.states(); len(res.Before) != 0 || got["failed"] != 1 || len(got) != 1 {
		t.Errorf("%+v, the record has %v", res, got)
	}
	if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*"); len(left) != 0 {
		t.Errorf("staging has %q", left)
	}
	equal(t, "foreign files", foreign, snapshot(t, w.drive+"/Videos"))
}

// After a power loss, the marker can end early although all else is there.
func TestRun_MarkerLinesLost(t *testing.T) {
	for step, before := range map[string]int{"copied": 0, "verified": 0, "published": 1} {
		t.Run(step, func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			w.crashes(step)
			staging := must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))[0]
			lines := bytes.SplitAfter(must1(os.ReadFile(staging+"/marker")), []byte("\n"))
			must(t, os.WriteFile(staging+"/marker", bytes.Join(lines[:3], nil), 0o600))
			archive := snapshot(t, w.drive)
			_, err := w.run(t.Context())
			w.fails(err, staging, "by hand")
			equal(t, "files on the drive", archive, snapshot(t, w.drive))
			must(t, filepath.WalkDir(staging, func(path string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					err = os.Chmod(path, 0o700)
				}
				return err
			}), os.RemoveAll(staging))
			w.ends(before, 1-before)
		})
	}
}

func TestRun_Unreadable(t *testing.T) {
	w := newWorld(t, plan.Files)
	closed := w.drive + "/closed"
	r, err := moves.Open(w.data, w.base+"/conf/config.toml")
	must(t, err, os.Mkdir(closed, 0))
	id, err := r.Begin(moves.Move{Plan: "other", Entry: "e", Source: "/home/me/x", DestinationName: "nas", Root: w.drive, Destination: closed + "/x",
		VolumeUUID: "U-1", Kind: plan.Files, Files: 1, Bytes: 1})
	staged := w.drive + "/.diskmap-staging/" + id + "/data"
	must(t, err, r.Verify(id, []moves.File{{Path: "a", Kind: moves.Regular, Size: 1, SHA256: sha256.Sum256(nil)}}), r.Close(), os.MkdirAll(staged, 0o700))
	w.config("[protect]\npaths = [\"/home/me/kept\"]") // so the copy is also looked at for the protection
	if res, err := w.run(t.Context()); err != nil || len(res.Copied) != 1 || !exists(staged) {
		t.Errorf("another plan: %+v, %v", res, err)
	}
	must(t, os.Chmod(w.drive+"/Videos", 0))
	_, err = w.run(t.Context())
	w.fails(err, "an earlier copy of", "permission denied")
	if got := w.states(); got["verified"] != 2 || len(got) != 1 {
		t.Errorf("the record has %v", got)
	}
}

func TestRun_StoppedDuringCleanUp(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.begin(w.drive, "U-1")
	w.begin(w.drive, "U-1")
	ctx, cancel := context.WithCancel(t.Context())
	w.on("given up", cancel)
	if _, err := w.run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if got := w.states(); got["failed"] != 1 || got["copying"] != 1 {
		t.Errorf("the record has %v", got)
	}
}

// What the config protects stays as an earlier run left it, and no new copy goes through it.
func TestRun_ProtectedLeftover(t *testing.T) {
	for name, tc := range map[string]struct {
		step    string
		protect string // below the drive
		other   bool   // the leftover is of another plan
		before  int    // entries that the run without the protection finds copied
		want    string
	}{
		"staging":                         {"copied", "/.diskmap-staging", false, 0, "its unfinished copy in"},
		"target, a part published":        {"published clip", "/Videos/clip", false, 1, "its unfinished copy in"},
		"target folder, a part published": {"published clip", "/Videos", false, 1, "its unfinished copy in"},
		"staging of another plan":         {"copied", "/.diskmap-staging", true, 0, "copies are made in"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plan.Files)
			w.crashes(tc.step)
			if tc.other {
				w.other()
			}
			w.config(fmt.Sprintf("[protect]\npaths = [%q]", w.drive+tc.protect))
			drive, states := snapshot(t, w.drive), w.states()
			_, err := w.check()
			w.fails(err, "the config protects", tc.want)
			steps := len(w.steps)
			_, err = w.run(t.Context())
			if slices.Contains(w.steps[steps:], "rechecked") {
				t.Error("the copy of an entry began")
			}
			w.fails(err, "the config protects", tc.want, w.drive+"/.diskmap-staging")
			equal(t, "the drive", drive, snapshot(t, w.drive))
			if got := w.states(); !maps.Equal(got, states) {
				t.Errorf("the record had %v and has %v", states, got)
			}
			w.config("")
			w.ends(tc.before, 1-tc.before)
		})
	}
}

// A files entry only writes its own names, so something protected next to them doesn't stop clean-up.
func TestRun_ProtectedBesideLeftover(t *testing.T) {
	for step, before := range map[string]int{"copied": 0, "verified": 0, "published clip": 1, "removed marker": 1} {
		t.Run(step, func(t *testing.T) {
			w := newWorld(t, plan.Files)
			w.crashes(step)
			w.config(fmt.Sprintf("[protect]\npaths = [%q, %q]", w.drive+"/Videos/family", w.drive+"/Videos.old"))
			if _, err := w.check(); err != nil {
				t.Errorf("the check: %v", err)
			}
			w.ends(before, 1-before)
		})
	}
}

// Another plan's copy stays as it is, and only the check of this plan's entry speaks of the protection.
func TestRun_ProtectedTargetOfAnotherPlan(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("published clip")
	w.other()
	w.config(fmt.Sprintf("[protect]\npaths = [%q]", w.drive+"/Videos/clip"))
	drive, states := snapshot(t, w.drive), w.states()
	if _, err := w.run(t.Context()); err == nil || strings.Contains(err.Error(), "its unfinished copy in") {
		t.Errorf("err = %v", err)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
	if got := w.states(); !maps.Equal(got, states) {
		t.Errorf("the record had %v and has %v", states, got)
	}
}

// A copy that is all at its target isn't written to again, so only its empty staging folder goes.
func TestRun_ProtectedTargetOfFinishedCopy(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("removed marker")
	w.config(fmt.Sprintf("[protect]\npaths = [%q]", w.drive+"/Videos"))
	if _, err := w.check(); err != nil {
		t.Errorf("the check: %v", err)
	}
	w.ends(1, 0)
}

// only saves the plan again with the entries of one kind, as another file.
func (w *world) only(kind plan.Kind) {
	w.t.Helper()
	var doc map[string]json.RawMessage
	var entries []json.RawMessage
	must(w.t, json.Unmarshal(must1(os.ReadFile(w.whole)), &doc), json.Unmarshal(doc["entries"], &entries))
	doc["entries"] = must1(json.Marshal(slices.DeleteFunc(entries, func(e json.RawMessage) bool {
		return !bytes.Contains(e, fmt.Appendf(nil, `"kind":%q`, kind)) && !bytes.Contains(e, fmt.Appendf(nil, `"kind": %q`, kind))
	})))
	w.path = filepath.Join(filepath.Dir(w.whole), string(kind)+".json")
	must(w.t, os.WriteFile(w.path, must1(json.Marshal(doc)), 0o600))
}

// rewrite changes the content of a file and keeps its size, time and permissions.
func rewrite(t *testing.T, path string) {
	t.Helper()
	st := must1(os.Stat(path))
	must(t, os.Chmod(path, 0o600), os.WriteFile(path, bytes.Repeat([]byte("z"), int(st.Size())), 0o600), os.Chmod(path, st.Mode()),
		os.Chtimes(path, st.ModTime(), st.ModTime()))
}

// changes are what can happen to a copy that is partly at its target, with what a run says about each.
var changes = map[string]struct {
	step string
	do   func(t *testing.T, target, staged string)
	want string
}{
	"staged file rewritten":     {"published clip", func(t *testing.T, _, staged string) { rewrite(t, staged+"/notes") }, `"notes" in the staging folder has other content`},
	"staged file cut":           {"published clip", func(t *testing.T, _, staged string) { must(t, os.Truncate(staged+"/notes", 1)) }, `"notes" in the staging folder is not what was copied`},
	"published file cut":        {"published clip", func(t *testing.T, target, _ string) { must(t, os.Truncate(target+"/clip", 1)) }, `"clip" at the target is not what was copied`},
	"published name of a link":  {"published notes", func(t *testing.T, target, _ string) { rewrite(t, target+"/notes") }, `"notes again" in the staging folder has other content`},
	"published file gone":       {"published clip", func(t *testing.T, target, _ string) { must(t, os.Remove(target+"/clip")) }, `"clip" is neither at the target nor in the staging folder`},
	"staged file gone":          {"published clip", func(t *testing.T, _, staged string) { must(t, os.Remove(staged+"/notes")) }, `"notes" is neither at the target nor in the staging folder`},
	"something else in the way": {"published clip", func(t *testing.T, target, _ string) { must(t, os.WriteFile(target+"/notes", nil, 0o600)) }, `something else is at the target as "notes"`},
}

// The rest of a copy only goes to its target if all of it is still what was recorded.
func TestRun_ChangedLeftover(t *testing.T) {
	for name, tc := range changes {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plan.Files)
			w.crashes(tc.step)
			tc.do(t, w.drive+"/Videos", must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data"))[0])
			drive, states := snapshot(t, w.drive), w.states()
			_, err := w.check()
			w.fails(err, tc.want)
			for range 2 {
				_, err = w.run(t.Context())
				w.fails(err, "an earlier copy of", tc.want, "Nothing was changed", w.drive+"/.diskmap-staging")
				equal(t, "the drive", drive, snapshot(t, w.drive))
				if got := w.states(); !maps.Equal(got, states) {
					t.Errorf("the record had %v and has %v", states, got)
				}
			}
		})
	}
}

// Another plan's changed copy stays as it is, and doesn't keep this plan from its own entries.
func TestRun_ChangedLeftoverOfAnotherPlan(t *testing.T) {
	for name, tc := range changes {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.whole = w.path
			w.only(plan.Files)
			w.crashes(tc.step)
			staged := must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data"))[0]
			tc.do(t, w.drive+"/Videos", staged)
			left := [2]map[string]string{snapshot(t, w.drive+"/Videos"), snapshot(t, filepath.Dir(staged))}
			w.only(plan.Folder)
			if _, err := w.check(); err != nil {
				t.Errorf("the check: %v", err)
			}
			for i := range 2 {
				res, err := w.run(t.Context())
				if err != nil || len(res.Copied) != 1-i || len(res.Before) != i || len(res.Left) != 0 {
					t.Errorf("run %d: %+v, %v", i, res, err)
				}
				equal(t, "the target of the other plan", left[0], snapshot(t, w.drive+"/Videos"))
				equal(t, "the staging folder of the other plan", left[1], snapshot(t, filepath.Dir(staged)))
			}
			if got := w.states(); got["verified"] != 2 || len(got) != 1 {
				t.Errorf("the record has %v", got)
			}
		})
	}
}

// Finder removes its file as it likes, so the rest of the copy still goes to the target.
func TestRun_FinderFileGoneFromLeftover(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("another plan %t", other), func(t *testing.T) {
			w := newWorld(t)
			w.whole = w.path
			w.only(plan.Files)
			w.crashes("published clip")
			must(t, os.Remove(w.drive+"/Videos/.DS_Store"))
			if other {
				w.only(plan.Folder)
			}
			for i := range 2 {
				res, err := w.run(t.Context())
				if err != nil || len(res.Left) != 0 {
					t.Fatalf("run %d: %+v, %v", i, res, err)
				}
				if before := !other || i == 1; before != (len(res.Before) == 1) || before == (len(res.Copied) == 1) {
					t.Errorf("run %d: %d before, %d copied", i, len(res.Before), len(res.Copied))
				}
			}
			for _, name := range []string{"clip", "notes", "notes again"} {
				if _, err := os.Lstat(w.drive + "/Videos/" + name); err != nil {
					t.Error(err)
				}
			}
			if left, err := filepath.Glob(w.drive + "/.diskmap-staging/*"); err != nil || len(left) != 0 {
				t.Errorf("staging has %q, %v", left, err)
			}
		})
	}
}

// The check without approval says the same as a run about a finished copy that was changed.
func TestCheck_ChangedBeforeTheStagingFolderWasRemoved(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("removed marker")
	must(t, os.Truncate(w.drive+"/Videos/clip", 1))
	_, err := w.check()
	w.fails(err, "isn't all as it was recorded")
	_, err = w.run(t.Context())
	w.fails(err, "isn't all as it was recorded")
}
