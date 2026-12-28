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
	"strconv"
	"strings"
	"sync/atomic"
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
	skip                    string      // the entry that a run leaves out, although the plan has it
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
	f = f.Without(func(e plan.Entry) bool { return e.ID == w.skip })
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
			if err != nil && !errors.Is(err, fs.ErrPermission) {
				return err
			}
			content = fmt.Sprintf("%x %v", sha256.Sum256(b), err)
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
		if got := w.states(); got["verified"] != 1 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
	})
	t.Run("empty folder after a crash", func(t *testing.T) {
		w := newWorld(t, plan.Folder)
		w.crashes("verified")
		must(t, os.MkdirAll(w.drive+"/Docs/old", 0o755))
		w.keeps("It was fully checked", "something is already at its target")
		must(t, os.Remove(w.drive+"/Docs/old"))
		w.ends(0, 1)
		w.ends(1, 0)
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

// begin records a move that was interrupted, and gives it a staging folder.
func (w *world) begin(root, uuid, hash, entry string) (staging string) {
	w.t.Helper()
	r, err := moves.Open(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	id, err := r.Begin(moves.Move{Plan: hash, Entry: entry, Source: "/home/me/x", DestinationName: "nas", Root: root, Destination: root + "/x",
		VolumeUUID: uuid, Kind: plan.Folder, Files: 1, Bytes: 1})
	staging = root + "/.diskmap-staging/" + id
	must(w.t, err, r.Close(), os.MkdirAll(staging+"/partial", 0o700))
	return staging
}

func TestRun_LeavesOtherDestinationsAlone(t *testing.T) {
	w := newWorld(t, plan.Files)
	other := w.base + "/other drive"
	left := []string{w.begin(other, "U-1", "other", "e"), w.begin(w.drive, "U-9", "other", "e"), w.begin(w.drive, "U-1", "other", "e"), w.begin(w.drive, "U-1", "other", "e")}
	checked, err := w.check()
	must(t, err)
	res, err := w.run(t.Context())
	if err != nil || len(res.Copied) != 1 || len(res.Before) != 0 || len(res.Notes) != 2 || !slices.Equal(res.Notes, checked.Notes) {
		t.Errorf("%+v, %v, and the check has %q", res, err, checked.Notes)
	}
	for _, path := range left {
		if !exists(path + "/partial") {
			t.Errorf("%s was removed", path)
		}
	}
	if got := w.states(); got["copying"] != 4 || got["verified"] != 1 {
		t.Errorf("the record has %v", got)
	}
}

// A leftover of another plan with something unknown in it stays as it is, and doesn't stop the run.
func TestRun_LeftoverWithUnknownFile(t *testing.T) {
	w := newWorld(t)
	staging := w.begin(w.drive, "U-1", "other", "e")
	w.file(staging+"/partial/mine", 1, 1)
	left := snapshot(t, staging)
	res, err := w.run(t.Context())
	if err != nil || len(res.Copied) != 2 || w.states()["copying"] != 1 {
		t.Errorf("%+v, %v, the record has %v", res, err, w.states())
	}
	equal(t, "the leftover", left, snapshot(t, staging))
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
			checked, err := w.check()
			w.fails(err, tc.want)
			res, err := w.run(t.Context())
			w.fails(err, tc.want)
			if len(checked.Notes)+len(res.Notes) != 0 { // nothing is staged
				t.Errorf("notes %q and %q", checked.Notes, res.Notes)
			}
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
	w.keeps("It was fully checked", "something is already at its target")
	must(t, os.Rename(w.drive+"/Videos", w.drive+"/foreign"))
	w.ends(0, 1)
	w.ends(1, 0)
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
			w.refused(staging, "by hand")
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
	file := w.request().File
	for range 2 {
		w.begin(w.drive, "U-1", file.Hash, file.Entries()[0].ID)
	}
	ctx, cancel := context.WithCancel(t.Context())
	w.on("given up", cancel)
	if res, err := w.run(ctx); !errors.Is(err, context.Canceled) || len(res.Notes) != 0 {
		t.Errorf("%q, %v", res.Notes, err)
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
			if !tc.other {
				w.ends(tc.before, 1-tc.before)
			} else if res, err := w.run(t.Context()); err != nil || len(res.Copied) != 1 || len(res.Notes) != 1 {
				t.Errorf("%+v, %v", res, err)
			}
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

// swap puts another file with the same content, size and time in place of one that file or a copy of it made.
func swap(t *testing.T, path string) {
	t.Helper()
	st := must1(os.Stat(path))
	must(t, os.WriteFile(path+".new", []byte("x"), 0o600), os.Truncate(path+".new", st.Size()),
		os.Chtimes(path+".new", st.ModTime(), st.ModTime()), os.Rename(path+".new", path))
}

// cutMarker ends the marker of a copy early, as a power loss can.
func cutMarker(t *testing.T, staged string) {
	t.Helper()
	marker := filepath.Dir(staged) + "/marker"
	must(t, os.WriteFile(marker, bytes.Join(bytes.SplitAfter(must1(os.ReadFile(marker)), []byte("\n"))[:3], nil), 0o600))
}

// lose removes the originals of what is staged at "published clip", so that nothing else has their content.
func (w *world) lose() {
	w.t.Helper()
	must(w.t, os.Remove(w.videos+"/notes"), os.Remove(w.videos+"/notes again"))
	w.originals = snapshot(w.t, w.home)
}

// changes are what can happen to a copy that is partly at its target, with what a run says about each.
var changes = map[string]struct {
	kind plan.Kind
	step string
	do   func(t *testing.T, target, staged string)
	want string
}{
	"staged file rewritten":     {plan.Files, "published clip", func(t *testing.T, _, staged string) { rewrite(t, staged+"/notes") }, `"notes" in the staging folder has other content`},
	"staged file cut":           {plan.Files, "published clip", func(t *testing.T, _, staged string) { must(t, os.Truncate(staged+"/notes", 1)) }, `"notes" in the staging folder is not what was copied`},
	"published file cut":        {plan.Files, "published clip", func(t *testing.T, target, _ string) { must(t, os.Truncate(target+"/clip", 1)) }, `"clip" at the target is not what was copied`},
	"published name of a link":  {plan.Files, "published notes", func(t *testing.T, target, _ string) { rewrite(t, target+"/notes") }, `"notes again" in the staging folder has other content`},
	"published file gone":       {plan.Files, "published clip", func(t *testing.T, target, _ string) { must(t, os.Remove(target+"/clip")) }, `"clip" is neither at the target nor in the staging folder`},
	"staged file gone":          {plan.Files, "published clip", func(t *testing.T, _, staged string) { must(t, os.Remove(staged+"/notes")) }, `"notes" is neither at the target nor in the staging folder`},
	"something else in the way": {plan.Files, "published clip", func(t *testing.T, target, _ string) { must(t, os.WriteFile(target+"/notes", nil, 0o600)) }, `something else is at the target as "notes"`},
	"all published files gone": {plan.Files, "published clip", func(t *testing.T, target, _ string) {
		must(t, os.Remove(target+"/clip"), os.Remove(target+"/.DS_Store"))
	}, `"clip" is neither at the target nor in the staging folder`},
	"published file replaced":     {plan.Files, "published clip", func(t *testing.T, target, _ string) { swap(t, target+"/clip") }, `"clip" at the target is not what was copied`},
	"all published, one replaced": {plan.Files, "published", func(t *testing.T, target, _ string) { swap(t, target+"/notes") }, `"notes" at the target is not what was copied`},
	"all published, marker replaced": {plan.Files, "published", func(t *testing.T, _, staged string) {
		must(t, os.WriteFile(filepath.Dir(staged)+"/marker", []byte("mine"), 0o600))
	}, "the staging folder has no marker of move"},
	"all published, a folder as marker": {plan.Files, "published", func(t *testing.T, _, staged string) {
		marker := filepath.Dir(staged) + "/marker"
		must(t, os.Remove(marker), os.Mkdir(marker, 0o700), os.WriteFile(marker+"/mine", nil, 0o600))
	}, "the marker is not a file"},
	"published file replaced, Finder file gone": {plan.Files, "published clip", func(t *testing.T, target, _ string) {
		swap(t, target+"/clip")
		must(t, os.Remove(target+"/.DS_Store"))
	}, `"clip" at the target is not what was copied`},
	"staged file replaced":        {plan.Files, "published clip", func(t *testing.T, _, staged string) { swap(t, staged+"/notes") }, `"data/notes" doesn't belong to the move`},
	"replaced, nothing staged":    {plan.Files, "published", func(t *testing.T, target, _ string) { swap(t, target+"/clip") }, `"clip" at the target is not what was copied`},
	"unknown file in the staging": {plan.Files, "published clip", func(t *testing.T, _, staged string) { must(t, os.WriteFile(staged+"/mine", nil, 0o600)) }, `"data/mine" doesn't belong to the move`},
	"published file gone, and from the marker": {plan.Files, "published clip", func(t *testing.T, target, staged string) {
		marker := filepath.Dir(staged) + "/marker"
		lines := slices.DeleteFunc(bytes.SplitAfter(must1(os.ReadFile(marker)), []byte("\n")), func(line []byte) bool { return bytes.Contains(line, []byte(`"clip"`)) })
		must(t, os.Remove(target+"/clip"), os.Remove(target+"/.DS_Store"), os.WriteFile(marker, bytes.Join(lines, nil), 0o600))
	}, `"clip" is neither at the target nor in the staging folder`},
	"marker gone":                         {plan.Files, "published clip", func(t *testing.T, _, staged string) { must(t, os.Remove(filepath.Dir(staged)+"/marker")) }, `"data" doesn't belong to the move`},
	"marker cut short":                    {plan.Files, "published clip", func(t *testing.T, _, staged string) { cutMarker(t, staged) }, "the marker of the staging folder is damaged"},
	"nothing published, marker cut short": {plan.Files, "verified", func(t *testing.T, _, staged string) { cutMarker(t, staged) }, "the marker of the staging folder is damaged"},
	"marker cut short, complete files":    {plan.Files, "published", func(t *testing.T, _, staged string) { cutMarker(t, staged) }, "the marker of the staging folder is damaged"},
	"marker cut short, complete folder":   {plan.Folder, "published old", func(t *testing.T, _, staged string) { cutMarker(t, staged) }, "the marker of the staging folder is damaged"},
	"link on the way to the target": {plan.Files, "published clip", func(t *testing.T, target, _ string) {
		must(t, os.Rename(target, target+" away"), os.Symlink(target+" away", target))
	}, `the way to "Videos"`},
	"nothing published, unknown file": {plan.Folder, "verified", func(t *testing.T, _, staged string) {
		must(t, os.WriteFile(staged+"/sub/mine", nil, 0o600))
	}, `"data/sub/mine" doesn't belong to the move`},
	"nothing published, staged file gone and another at the target": {plan.Files, "verified", func(t *testing.T, target, staged string) {
		must(t, os.Remove(staged+"/notes"), os.Mkdir(target, 0o755), os.WriteFile(target+"/notes", nil, 0o600))
	}, `"notes" at the target is not what was copied`},
	"file gone from a staged folder": {plan.Folder, "verified", func(t *testing.T, _, staged string) {
		must(t, os.Remove(staged+"/sub/small"))
	}, `"sub/small" is neither at the target nor in the staging folder`},
	"file of a published folder replaced": {plan.Folder, "published old", func(t *testing.T, target, _ string) {
		must(t, os.Chmod(target, 0o755))
		swap(t, target+"/film")
	}, `"film" at the target is not what was copied`},
	"folder in a published folder replaced": {plan.Folder, "published old", func(t *testing.T, target, _ string) {
		sub := target + "/sub"
		must(t, os.Chmod(target, 0o755), os.Rename(sub, sub+" away"), os.Mkdir(sub, 0o755))
		for _, name := range []string{"small", ".DS_Store", "film again"} {
			must(t, os.Rename(sub+" away/"+name, sub+"/"+name))
		}
	}, `the folder "sub" is neither at the target nor in the staging folder`},
	"folder replaced by a link out of the drive": {plan.Folder, "published old", func(t *testing.T, target, _ string) {
		outside := filepath.Dir(filepath.Dir(filepath.Dir(target))) + "/outside"
		must(t, os.WriteFile(outside, nil, 0o600), os.Chmod(target, 0o755), os.RemoveAll(target+"/sub"), os.Symlink(outside, target+"/sub"))
	}, `the folder "sub" is neither at the target nor in the staging folder`},
}

// refused checks that the check and two runs stop with the same error and notes, and change nothing.
func (w *world) refused(wants ...string) (notes []string) {
	w.t.Helper()
	drive, states := snapshot(w.t, w.drive), w.states()
	checked, said := w.check()
	w.fails(said, wants...)
	for range 2 {
		if res, err := w.run(w.t.Context()); err == nil || said == nil || err.Error() != said.Error() || !slices.Equal(res.Notes, checked.Notes) {
			w.t.Errorf("the check says\n%v, %q\nand the run\n%v, %q", said, checked.Notes, err, res.Notes)
		}
		equal(w.t, "the drive", drive, snapshot(w.t, w.drive))
		if got := w.states(); !maps.Equal(got, states) {
			w.t.Errorf("the record had %v and has %v", states, got)
		}
	}
	for _, claim := range []string{"original", "what this copy put"} {
		if said != nil && strings.Contains(said.Error(), claim) {
			w.t.Errorf("%v\nhas %q, which nothing shows", said, claim)
		}
	}
	return checked.Notes
}

// keeps is refused for a plan with one staged copy, which the only note is about.
func (w *world) keeps(how string, wants ...string) {
	w.t.Helper()
	staging := must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))
	notes := w.refused(wants...)
	if len(staging) != 1 || len(notes) != 1 || !strings.HasPrefix(notes[0], "the staged copy of ") || !strings.Contains(notes[0], strconv.Quote(staging[0])+". "+how) ||
		strings.Contains(notes[0], strconv.Quote(staging[0]+"/data")) != (how == "It was fully checked") ||
		!strings.HasSuffix(notes[0], ". Keep it until you know that the originals exist and are intact. If you delete that staging folder by hand, "+
			"don't approve this plan again, but make a new one with: diskmap plan --save") {
		w.t.Errorf("notes %q, staging has %q", notes, staging)
	}
}

// hide takes away the originals of one kind until the returned function brings them back.
func (w *world) hide(kind plan.Kind) (back func()) {
	w.t.Helper()
	away := map[string]string{w.old: w.old + " away"}
	if kind == plan.Files {
		clear(away)
		for _, name := range []string{".DS_Store", "clip", "notes", "notes again"} {
			away[w.videos+"/"+name] = w.base + "/away " + name
		}
	}
	// macOS 15 refuses to rename a folder that can't be written to.
	move := func(from, to string) {
		st := must1(os.Lstat(from))
		if st.IsDir() {
			must(w.t, os.Chmod(from, 0o755))
		}
		must(w.t, os.Rename(from, to))
		if st.IsDir() {
			must(w.t, os.Chmod(to, st.Mode().Perm()))
		}
	}
	for from, to := range away {
		move(from, to)
	}
	w.originals = snapshot(w.t, w.home)
	return func() {
		for from, to := range away {
			move(to, from)
		}
		w.originals = snapshot(w.t, w.home)
	}
}

// Until the check has seen the originals, a staged copy can be the last one.
func TestRun_OriginalsGoneAfterACrash(t *testing.T) {
	for kind, steps := range map[plan.Kind][]string{
		plan.Folder: {"copied film", "copied", "verified"},
		plan.Files:  {"copied clip", "copied", "verified", "published .DS_Store"},
	} {
		for _, step := range steps {
			t.Run(string(kind)+" "+step, func(t *testing.T) {
				if strings.HasPrefix(step, "copied") {
					w := newWorld(t, kind)
					w.crashes(step)
					back := w.hide(kind)
					w.keeps("It is unfinished", "it is not in a plan made now")
					back()
					w.ends(0, 1)
					w.ends(1, 0)
					return
				}
				w, staging, target := stopped(t, kind, step)
				if step == "published .DS_Store" {
					must(t, os.Remove(target+"/.DS_Store"))
				}
				back := w.hide(kind)
				w.keeps("It was fully checked", "it is not in a plan made now")
				if step == "verified" { // the same entry in another plan file
					w.other()
					if notes := w.refused("it is not in a plan made now"); len(notes) != 1 || !strings.HasSuffix(notes[0], disposableAdvice) {
						t.Errorf("notes %q", notes)
					}
				}
				w.leaves(kind, staging, target, disposableAdvice)
				w.only(kind)
				back()
				w.ends(0, 1)
				w.ends(1, 0)
			})
		}
	}
}

// The check of the plan opens no file, so a disk that fails passes it. Both staged copies must outlast that,
// whichever of the two has the bad file.
func TestRun_SourceReadBeforeGivingUp(t *testing.T) {
	w := newWorld(t)
	w.crashes("verified")
	first := must1(moves.Read(w.data, w.base+"/conf/config.toml")).Moves[0]
	path := first.Source + "/" + map[plan.Kind]string{plan.Files: "notes", plan.Folder: "sub/small"}[first.Kind]
	w.skip = first.Entry
	w.crashes("verified") // of the other entry, in the same plan
	w.skip = ""
	refused := func(wants ...string) {
		t.Helper()
		w.originals = snapshot(t, w.home)
		if notes := w.refused(wants...); len(notes) != 2 || !strings.Contains(notes[0], "It was fully checked") || !strings.Contains(notes[1], "It was fully checked") {
			t.Errorf("notes %q", notes)
		}
	}
	for source, name := range map[string]string{w.videos: "notes", w.old: "sub/small"} {
		path := source + "/" + name
		data := strings.TrimSuffix(must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/" + name))[0], "/"+name)
		kept := fmt.Sprintf("the checked copy of %q from an earlier run stays in %q, because %q ", source, data, path)
		st, content := must1(os.Stat(path)), must1(os.ReadFile(path))
		if os.Geteuid() != 0 { // which can read everything
			must(t, os.Chmod(path, 0))
			refused(kept+"can't be read now: ", "permission denied. Nothing was changed there. The next run tries again")
			must(t, os.Chmod(path, st.Mode()))
		}
		rewrite(t, path)
		refused(kept+"has other content than the copy that was checked. Nothing was changed there. ",
			fmt.Sprintf("delete the staging folder %q by hand and make a new plan with: diskmap plan --save. Don't approve this plan again", filepath.Dir(data)))
		must(t, os.WriteFile(path, content, 0o600), os.Chtimes(path, st.ModTime(), st.ModTime()))
	}
	w.originals = snapshot(t, w.home)

	drive, states := snapshot(t, w.drive), w.states()
	during := func(ctx context.Context, do func()) error {
		t.Helper()
		w.on("reading", do)
		_, err := w.run(ctx)
		equal(t, "the drive", drive, snapshot(t, w.drive))
		if got := w.states(); !maps.Equal(got, states) {
			t.Errorf("the record had %v and has %v", states, got)
		}
		return err
	}
	ctx := &lateStop{Context: t.Context()}
	ctx.left.Store(1 << 30)
	at := len(w.steps)
	// More than there are files, so it stops inside a large one, and doesn't get to the other copy.
	if err := during(ctx, func() { ctx.left.Store(50) }); err != context.Canceled || strings.Count(strings.Join(w.steps[at:], "\n"), "reading") != 1 {
		t.Errorf("err = %v after %q", err, w.steps[at:])
	}
	st, content := must1(os.Stat(path)), must1(os.ReadFile(path))
	w.fails(during(t.Context(), func() {
		w.on("reading", func() { // of the second copy, when the first was compared
			must(t, os.WriteFile(path, []byte("changed"), 0o600))
			w.originals = snapshot(t, w.home)
		})
	}), "it is not in a plan made now", "too recent")
	must(t, os.WriteFile(path, content, 0o600), os.Chtimes(path, st.ModTime(), st.ModTime()))
	var back func()
	w.fails(during(t.Context(), func() {
		back = w.hide(plan.Folder)
		must(t, os.Symlink(filepath.Dir(filepath.Dir(must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/sub/small"))[0])), w.old))
		w.originals = snapshot(t, w.home)
	}), "it is not in a plan made now")
	must(t, os.Remove(w.old))
	back()
	w.ends(0, 2)

	// With an empty staging folder and nothing at the target, there is no copy to keep.
	list := must1(moves.Read(w.data, w.base+"/conf/config.toml")).Moves
	m := list[slices.IndexFunc(list, func(m moves.Move) bool { return m.Kind == plan.Files })]
	must(t, os.RemoveAll(m.Destination), os.Mkdir(w.drive+"/.diskmap-staging/"+m.ID, 0o700))
	rewrite(t, w.videos+"/notes")
	w.originals = snapshot(t, w.home)
	if _, err := w.check(); err != nil {
		t.Error(err)
	}
	w.ends(1, 1)
}

// The advice to make a new plan leads here: the same entry in another file, which copies it and leaves the old copy.
func TestRun_LeftoverOfTheSameEntryInAnotherPlan(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("verified")
	mine := w.path
	w.path += "2"
	must(t, os.WriteFile(w.path, append(must1(os.ReadFile(mine)), '\n'), 0o600))
	staging := must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))[0]
	left := snapshot(t, staging)
	for i := range 2 {
		checked, err := w.check()
		must(t, err)
		res, err := w.run(t.Context())
		if err != nil || len(res.Copied) != 1-i || len(res.Before) != i || len(res.Notes) != 1 || !slices.Equal(res.Notes, checked.Notes) ||
			!strings.HasSuffix(res.Notes[0], strconv.Quote(staging)+disposableAdvice) {
			t.Errorf("run %d: %+v, %v, and the check has %q", i, res, err, checked.Notes)
		}
		equal(t, "the leftover", left, snapshot(t, staging))
	}
	w.path = mine
	w.keeps("It was fully checked", "something is already at its target")
}

// Nothing looks at the originals of an entry that another move copied.
func TestRun_LeftoverOfACopiedEntry(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.on("discarded", cancel)
	res, err := w.run(ctx)
	if !errors.Is(err, context.Canceled) || len(res.Copied) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	staging := w.begin(w.drive, "U-1", w.request().File.Hash, res.Copied[0].ID)
	for i := range 2 {
		checked, err := w.check()
		must(t, err)
		res, err := w.run(t.Context())
		if err != nil || len(res.Copied) != 1-i || len(checked.Interrupted) != 0 || len(res.Notes) != 1 || !slices.Equal(res.Notes, checked.Notes) || !strings.Contains(res.Notes[0], strconv.Quote(staging)) {
			t.Errorf("run %d: %+v, %v, and the check has %+v", i, res, err, checked)
		}
		if got := w.states(); !exists(staging+"/partial") || got["copying"] != 1 {
			t.Errorf("the staged copy is there: %t, the record has %v", exists(staging+"/partial"), got)
		}
	}
}

// Without the room that a staged copy takes, the check would refuse forever, and the copy never go.
func TestRun_LeftoverTakesTheRoom(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("verified")
	staging := must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))[0]
	var takes uint64
	for _, path := range []string{"", "/marker", "/data", "/data/.DS_Store", "/data/clip", "/data/notes"} { // which "notes again" is too
		var st unix.Stat_t
		must(t, unix.Lstat(staging+path, &st))
		takes += uint64(st.Blocks) * 512
	}
	w.volume.Free = plan.Margin + uint64(w.entries()[0].Needs) - takes - 1
	w.keeps("It was fully checked", "enough room")
	w.volume.Free++
	if res, err := w.check(); err != nil || res.Plan.Destinations[0].Free != int64(w.volume.Free) {
		t.Errorf("%+v, %v", res, err)
	}
	w.on("removed marker", func() { w.volume.Free += takes })
	w.ends(0, 1)
}

// What a note about a copy of another plan ends with, after its staging folder.
const (
	disposableAdvice = ". A new plan file doesn't use or remove it, even for the same folder. You can delete that staging folder by hand once you know " +
		"that the originals exist. Don't approve that other plan again after that, but make a new one with: diskmap plan --save"
	brokenAdvice = ". A check of its own plan file says what to do with it"
)

// leaves checks that two runs of a plan for the other kind copy it once, and leave alone what is left of this one.
func (w *world) leaves(kind plan.Kind, staging, target, advice string) {
	w.t.Helper()
	look := func(path string) map[string]string {
		if !exists(path) {
			return nil
		}
		return snapshot(w.t, path)
	}
	left, there, states := look(staging), look(target), w.states()
	w.only(map[plan.Kind]plan.Kind{plan.Files: plan.Folder, plan.Folder: plan.Files}[kind])
	noted := func(notes []string) {
		w.t.Helper()
		if len(notes) != 1 || !strings.Contains(notes[0], "from another plan was interrupted") || !strings.HasSuffix(notes[0], strconv.Quote(staging)+advice) {
			w.t.Errorf("notes %q", notes)
		}
	}
	checked, err := w.check()
	if err != nil {
		w.t.Errorf("the check: %v", err)
	}
	noted(checked.Notes)
	for i := range 2 {
		res, err := w.run(w.t.Context())
		noted(res.Notes)
		if err != nil || len(res.Copied) != 1-i || len(res.Before) != i || len(res.Left) != 0 {
			w.t.Errorf("run %d: %+v, %v", i, res, err)
		}
		equal(w.t, "the staging folder of the other plan", left, look(staging))
		equal(w.t, "the target of the other plan", there, look(target))
	}
	states["verified"]++
	if got := w.states(); !maps.Equal(got, states) {
		w.t.Errorf("the record has %v, want %v", got, states)
	}
}

// stopped returns a world with a plan for each kind, where a run of the one for kind stopped at step.
func stopped(t *testing.T, kind plan.Kind, step string) (w *world, staging, target string) {
	t.Helper()
	w = newWorld(t)
	w.whole = w.path
	w.only(kind)
	w.crashes(step)
	target = map[plan.Kind]string{plan.Files: "/Videos", plan.Folder: "/Docs/old"}[kind]
	return w, must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))[0], w.drive + target
}

// The rest of a copy only goes to its target if all of it is still what was recorded. If not, it stays as it
// is, and doesn't keep another plan from its own entries.
func TestRun_ChangedLeftover(t *testing.T) {
	for name, tc := range changes {
		t.Run(name, func(t *testing.T) {
			w, staging, target := stopped(t, tc.kind, tc.step)
			tc.do(t, target, staging+"/data")
			if tc.kind == plan.Files {
				w.lose()
			}
			advice := fmt.Sprintf("Keep both %q and what is at %q, and make sure that an intact copy of every affected file exists before you remove anything. ", staging, target)
			if !exists(target) {
				advice = fmt.Sprintf("Keep %q, and make sure ", staging)
			}
			w.refused("an earlier copy of", tc.want, ". Nothing was changed. "+advice, "Don't approve this plan again after that")
			w.leaves(tc.kind, staging, target, brokenAdvice)
		})
	}
}

// A copy that never was complete is only removed if nothing else is with it.
func TestRun_UnfinishedLeftoverChanged(t *testing.T) {
	for name, do := range map[string]func(t *testing.T, staged string){
		"unknown file":     func(t *testing.T, staged string) { must(t, os.WriteFile(staged+"/mine", nil, 0o600)) },
		"marker cut short": cutMarker,
	} {
		t.Run(name, func(t *testing.T) {
			w, staging, target := stopped(t, plan.Files, "copied")
			do(t, staging+"/data")
			w.refused("an earlier copy of", staging, "doesn't belong to the move", "You can delete that folder by hand if nothing in it is yours and you don't need this copy any more")
			w.leaves(plan.Files, staging, target, brokenAdvice)
		})
	}
}

// What can't be read now may be all right, so nobody should delete it.
func TestRun_UnreadableLeftover(t *testing.T) {
	w, staging, target := stopped(t, plan.Files, "published clip")
	for _, closed := range []string{staging, staging + "/data", staging + "/marker", staging + "/data/notes", target} {
		mode := must1(os.Lstat(closed)).Mode()
		w.only(plan.Files)
		must(t, os.Chmod(closed, 0))
		_, said := Check(t.Context(), w.request())
		w.fails(said, "an earlier copy of", "can't be read now: ", "permission denied. Nothing was changed. The next run tries again")
		_, err := w.run(t.Context())
		if err == nil || said == nil || err.Error() != said.Error() || strings.Contains(err.Error(), "delete") {
			t.Errorf("the check says\n%v\nand the run\n%v", said, err)
		}
		w.only(plan.Folder)
		if res, err := w.run(t.Context()); err != nil || len(res.Copied)+len(res.Before) != 1 || len(res.Notes) != 1 {
			t.Errorf("another plan: %+v, %v", res, err)
		}
		must(t, os.Chmod(closed, mode))
	}
	w.only(plan.Files)
	w.ends(1, 0)
}

// A folder goes over in one rename, so a Finder file at the target of a staged one is not from the copy.
func TestRun_FinderFileGoneFromStagedFolder(t *testing.T) {
	for name, put := range map[string]func(w *world, target string){
		"folder at the target": func(w *world, target string) { w.file(target+"/sub/.DS_Store", 6, 1) },
		"file at the target":   func(w *world, target string) { w.file(target, 6, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plan.Folder)
			w.crashes("verified")
			must(t, os.Remove(must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/sub/.DS_Store"))[0]))
			put(w, w.drive+"/Docs/old")
			_, said := w.check()
			w.fails(said, "something is already at its target")
			for range 2 {
				if _, err := w.run(t.Context()); err == nil || said == nil || err.Error() != said.Error() {
					t.Errorf("the check says\n%v\nand the run\n%v", said, err)
				}
			}
		})
	}
}

// Removing can fail after the record has the move as failed, and the originals can go after that.
func TestRun_LeftoverThatStays(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("verified")
	staging := must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))[0]
	must(t, os.Chmod(staging, 0o500))
	res, err := w.run(t.Context())
	w.fails(err, "the rest of the copy stays in", staging)
	if got := w.states(); len(res.Notes) != 0 || !exists(staging+"/data/notes") || got["failed"] != 1 || len(got) != 1 {
		t.Errorf("%+v, the record has %v", res, got)
	}
	must(t, os.Chmod(staging, 0o700))
	back := w.hide(plan.Files)
	w.keeps("It was fully checked", "it is not in a plan made now")
	back()
	if os.Geteuid() != 0 { // which can read everything
		must(t, os.Chmod(w.videos+"/notes", 0))
		w.originals = snapshot(t, w.home)
		w.keeps("It was fully checked", "can't be read now: ")
		must(t, os.Chmod(w.videos+"/notes", 0o600))
		w.originals = snapshot(t, w.home)
	}
	w.ends(0, 1)
}

// The advice must work without a UUID too, where a run can't copy again what is gone from the drive.
func TestRun_ChangedLeftoverAdvice(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.noUUID()
	w.crashes("published clip")
	must(t, os.Remove(w.drive+"/Videos/clip"))
	_, err := w.run(t.Context())
	w.fails(err, "delete that staging folder by hand and make a new plan with: diskmap plan --save. It says if something is still in the way at the target")
	must(t, os.RemoveAll(must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))[0]))
	w.other() // which is another plan, as a new one would be
	_, err = w.run(t.Context())
	w.fails(err, "something is already at its target")
	must(t, os.RemoveAll(w.drive+"/Videos"))
	if res, err := w.run(t.Context()); err != nil || len(res.Copied) != 1 {
		t.Errorf("%+v, %v", res, err)
	}
}

// lateStop is cancelled once Err was called a few times.
type lateStop struct {
	context.Context
	left atomic.Int32
}

func (c *lateStop) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func stopsAfter(t *testing.T, calls int32) context.Context {
	c := &lateStop{Context: t.Context()}
	c.left.Store(calls)
	return c
}

func TestRun_StoppedWhileReadingLeftover(t *testing.T) {
	w := newWorld(t, plan.Files)
	w.crashes("published clip")
	drive := snapshot(t, w.drive)
	if _, err := w.run(stopsAfter(t, 1)); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "can't be read") {
		t.Errorf("err = %v", err)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
	w.other() // the reading of its leftover is stopped too, but there is nothing to say about that
	if res, err := w.run(stopsAfter(t, 1)); !errors.Is(err, context.Canceled) || len(res.Notes) != 0 {
		t.Errorf("another plan: %q, %v", res.Notes, err)
	}
	root := must1(os.OpenRoot(w.home))
	defer func() { must(t, root.Close()) }()
	if _, err := digest(stopsAfter(t, 2), root, "Videos/clip"); !errors.Is(err, context.Canceled) {
		t.Errorf("in the middle of a file: %v", err)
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

// With only the Finder file published, what became of that decides whether the rest goes on or is copied again.
func TestRun_OnlyFinderFilePublished(t *testing.T) {
	for name, tc := range map[string]struct {
		do     func(t *testing.T, path string)
		before int
	}{
		"replaced": {swap, 1},
		"gone":     {func(t *testing.T, path string) { must(t, os.Remove(path)) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, plan.Files)
			w.crashes("published .DS_Store")
			tc.do(t, w.drive+"/Videos/.DS_Store")
			if res, err := w.check(); err != nil || len(res.Interrupted) != 1 || (res.Plan == nil) != (tc.before == 1) {
				t.Errorf("check: %+v, %v", res, err)
			}
			w.ends(tc.before, 1-tc.before)
		})
	}
}

// When Publish fails halfway in the run itself, what was published can be gone already.
func TestRun_PublishFailsAfterAPart(t *testing.T) {
	w := newWorld(t, plan.Files)
	target := w.drive + "/Videos"
	w.on("published clip", func() {
		swap(t, target+"/clip")
		must(t, os.Remove(target+"/.DS_Store"))
		w.file(target+"/notes", 3, 5)
	})
	_, err := w.run(t.Context())
	w.fails(err, "exist", "The next run looks at it again, and finishes it if it can. Until then, keep both", w.drive+"/.diskmap-staging", target)
	if left := must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/notes*")); len(left) != 2 || w.states()["verified"] != 1 {
		t.Errorf("staging has %q, the record %v", left, w.states())
	}
}

// An intact rest that can't be published now waits for a later run, and doesn't stop another plan.
func TestRun_PublishFailsDuringCleanUp(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("another plan %t", other), func(t *testing.T) {
			w := newWorld(t)
			w.whole = w.path
			w.only(plan.Files)
			w.crashes("published clip")
			if other {
				w.only(plan.Folder)
			}
			steps, broken := len(w.steps), true
			replace(t, &transferFlush, func(*os.File, bool) error {
				if broken && !slices.Contains(w.steps[steps:], "begun") {
					return errors.New("broken drive")
				}
				return nil
			})
			drive := snapshot(t, w.drive)
			res, err := w.run(t.Context())
			if other {
				if err != nil || len(res.Copied) != 1 || len(res.Notes) != 1 || !strings.HasSuffix(res.Notes[0], brokenAdvice) {
					t.Errorf("%+v, %v", res, err)
				}
			} else {
				w.fails(err, "broken drive", "keep both")
				equal(t, "the drive", drive, snapshot(t, w.drive))
			}
			if left := must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/notes*")); len(left) != 2 || w.states()["failed"] != 0 {
				t.Errorf("staging has %q, the record %v", left, w.states())
			}
			broken = false
			if res, err := w.run(t.Context()); err != nil || len(res.Before) != 1 || !exists(w.drive+"/Videos/notes") {
				t.Errorf("the next run: %+v, %v", res, err)
			}
		})
	}
}

// The check without approval says the same as a run about a finished copy that was changed.
func TestCheck_ChangedBeforeTheStagingFolderWasRemoved(t *testing.T) {
	w, _, target := stopped(t, plan.Files, "removed marker")
	must(t, os.Truncate(target+"/clip", 1))
	w.only(plan.Folder) // for which the other copy is done, whatever became of it
	if res, err := w.check(); err != nil || len(res.Notes) != 0 {
		t.Errorf("%q, %v", res.Notes, err)
	}
	w.only(plan.Files)
	_, err := w.check()
	w.fails(err, "isn't all as it was recorded")
	_, err = w.run(t.Context())
	w.fails(err, "isn't all as it was recorded")
}
