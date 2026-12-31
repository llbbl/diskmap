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
	"github.com/llbbl/diskmap/internal/transfer"
	"github.com/llbbl/diskmap/internal/walk"
)

// Tests can't mount a second volume, so TestMain replaces what these packages replace in their own tests.
var (
	//go:linkname planLstat github.com/llbbl/diskmap/internal/plan.lstat
	planLstat func(path string, st *unix.Stat_t) error
	//go:linkname transferInto github.com/llbbl/diskmap/internal/transfer.into
	transferInto func(f *os.File) io.Writer
	//go:linkname transferFlush github.com/llbbl/diskmap/internal/transfer.flushOne
	transferFlush func(f *os.File, drive bool) error
	//go:linkname transferNoCache github.com/llbbl/diskmap/internal/transfer.noCache
	transferNoCache func(f *os.File) error
	//go:linkname transferSameVolume github.com/llbbl/diskmap/internal/transfer.sameVolume
	transferSameVolume func(a, b uint64) bool
	//go:linkname transferRename github.com/llbbl/diskmap/internal/transfer.rename
	transferRename func(from int, name string, to int, newName string) error
)

const (
	big       = report.LargeFile + 1
	elsewhere = 1000 // is added to the device of the drive

	otherDevice = "made-up-drive" // the name of every folder that seems to be on another device
)

func TestMain(m *testing.M) {
	// A run that doesn't use the config of its request must fail, and never find a real one.
	if err := errors.Join(os.Setenv("DISKMAP_CONFIG", "/nonexistent/config.toml"), os.Setenv("HOME", "/nonexistent")); err != nil {
		panic(err)
	}
	real := planLstat
	planLstat = func(path string, st *unix.Stat_t) error {
		err := real(path, st)
		if strings.Contains(path+"/", "/"+otherDevice+"/") {
			for range elsewhere { // the type differs between systems
				st.Dev++
			}
		}
		return err
	}
	transferInto = func(f *os.File) io.Writer { return &holes{f: f} }
	transferFlush = func(*os.File, bool) error { return nil } // slow, and its own tests cover it
	transferSameVolume = func(uint64, uint64) bool { return false }
	m.Run()
}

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
	steps                   []string // of the runs so far
	at                      string   // the step at which do runs, once
	do                      func()
	progress                func(Progress)
	kinds                   []plan.Kind // of the entries
	skip                    string      // the entry that a run leaves out, although the plan has it
	limit                   config.Size // of the memory

	// What a test of the destination returns, and how many there were.
	limits transfer.Limits
	broken error
	tests  int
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

// sample skips a case of a long table in a -short run, unless it is one of those named.
func sample(t *testing.T, name string, names ...string) {
	t.Helper()
	if testing.Short() && !slices.Contains(names, name) {
		t.Skip("not in the sample of a -short run")
	}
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
	w := &world{t: t, base: base, home: base + "/home", drive: base + "/" + otherDevice, data: base + "/data",
		old: base + "/home/Documents/old", videos: base + "/home/Videos"}
	must(t, os.Mkdir(w.drive, 0o755), os.Mkdir(w.data, 0o755), os.Mkdir(base+"/conf", 0o755))
	w.config("")

	var st unix.Stat_t
	must(t, planLstat(w.drive, &st))
	w.volume = mount.Volume{Mounted: true, Local: true, UUID: "U-1", Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}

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

	cfg, err := config.LoadFile(w.base + "/conf/config.toml")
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
		"data_dir = %q\n[scan]\n%s\n[rules]\nmin_unused_size = 0\n[destinations.nas]\nroot = %q\n[destinations.nas.mirror]\n%q = %q\n%q = %q\n",
		w.data, scan, w.drive, w.home+"/Documents", w.drive+"/Docs", w.home+"/Videos", w.drive+"/Videos"), 0o600))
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
	return Request{File: f, config: w.base + "/conf/config.toml", Home: w.home, LastUsed: longAgo, Volume: w.lookup, Progress: w.progress, step: w.step,
		probe: w.test, MemoryLimit: w.limit}
}

// test stands in for transfer.Probe, which would find nothing missing here.
func (w *world) test(job transfer.Job) (transfer.Limits, error) {
	if w.volume.Local {
		w.t.Error("a local drive was tested")
	}
	w.tests++
	return w.limits, w.broken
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
	before, tests := snapshot(w.t, w.base), w.tests
	res, err := Check(w.t.Context(), w.request())
	equal(w.t, "files before a check", before, snapshot(w.t, w.base))
	if w.tests != tests {
		w.t.Error("the check tested the destination, which writes there")
	}
	return res, err
}

func must1[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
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

// entries returns the plan in the order of a run.
func (w *world) entries() []plan.Entry {
	w.t.Helper()
	res, err := w.check()
	must(w.t, err)
	return res.Plan.Entries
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
