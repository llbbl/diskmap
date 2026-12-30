package plan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/memstats"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

const (
	big = report.LargeFile + 1
	gib = 1 << 30
	// The same name in both Unicode forms.
	composed, decomposed = "caf\u00e9", "cafe\u0301"
)

// world is a made-up home folder and drive. Documents/old is unused, and everything else is in use.
type world struct {
	t                      *testing.T
	home, old, drive, data string
	cfg                    *config.Config
	volume                 mount.Volume // at drive
	during                 func()       // runs after the index was read and before the live check
}

func newWorld(t *testing.T) *world {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, home: base + "/home", old: base + "/home/Documents/old", drive: base + "/drive", data: base + "/data",
		volume: mount.Volume{Mounted: true, UUID: "U-1", Free: 100 * gib, Total: 200 * gib}}
	for _, dir := range []string{w.drive, w.data, base + "/conf"} {
		w.mkdir(dir)
	}
	real := lstat
	t.Cleanup(func() { lstat = real })
	w.elsewhere(w.drive, 1000)
	var st unix.Stat_t
	w.check(lstat(w.drive, &st))
	w.volume.Device = uint64(st.Dev)
	w.file(w.home+"/new", 1, 1)
	w.file(w.home+"/Documents/new", 1, 1)
	w.file(w.old+"/video", big, 800)
	w.file(w.old+"/sub/small", 10, 700)
	w.cfg = &config.Config{Path: base + "/conf/config.toml", DataDir: w.data, Rules: config.Rules{StaleDays: 90, NASAfterDays: 365},
		Destinations: map[string]config.Destination{"nas": {Root: w.drive, Mirror: map[string]string{w.home + "/Documents": w.drive + "/Docs"}}}}
	return w
}

func (w *world) check(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// elsewhere imitates another volume at path.
func (w *world) elsewhere(path string, number int) {
	before := lstat
	lstat = func(at string, st *unix.Stat_t) error {
		err := before(at, st)
		if config.Within(path, at) {
			for range number { // the type differs between systems
				st.Dev++
			}
		}
		return err
	}
}

func (w *world) mkdir(path string) {
	w.t.Helper()
	w.check(os.MkdirAll(path, 0o755))
}

// file makes a file that takes hardly any space, but some, or it is no user data.
func (w *world) file(path string, size int64, days int) {
	w.t.Helper()
	w.mkdir(filepath.Dir(path))
	at := time.Now().AddDate(0, 0, -days)
	w.check(errors.Join(os.WriteFile(path, []byte("x"), 0o600), os.Truncate(path, size), os.Chtimes(path, at, at)))
}

// needs is the room that the files of old can take.
func (w *world) needs() (total int64) {
	w.check(filepath.WalkDir(w.old, func(path string, d fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err == nil && !d.IsDir() {
			err = lstat(path, &st)
			total += max(st.Size, st.Blocks*512)
		}
		return err
	}))
	return total
}

func (w *world) mirror(from, to string) {
	w.cfg.Destinations["nas"].Mirror[from] = to
}

func (w *world) scan(root string) string {
	w.t.Helper()
	res, err := walk.Scan(w.t.Context(), walk.Request{Roots: []string{root}, OneFilesystem: true, DataDir: w.data}, nil)
	w.check(err)
	_, err = classify.Run(w.t.Context(), classify.Request{Path: res.Path, Home: w.home, Rules: w.cfg.Rules, Now: time.Now()}, nil)
	w.check(err)
	return res.Path
}

func (w *world) request(path string) Request {
	return Request{Index: path, Home: w.home, Config: w.cfg,
		LastUsed: func(_ context.Context, paths []string) ([]time.Time, error) {
			if w.during != nil {
				w.during()
				w.during = nil
			}
			dates := make([]time.Time, len(paths))
			for i := range dates {
				dates[i] = time.Now().AddDate(0, 0, -600)
			}
			return dates, nil
		},
		Volume: func(root string) (mount.Volume, error) {
			if _, err := os.Lstat(root); err != nil {
				return mount.Volume{}, err
			}
			return w.volume, nil
		}}
}

func (w *world) make() *Plan {
	w.t.Helper()
	p, err := Make(w.t.Context(), w.request(w.scan(w.home)))
	w.check(err)
	return p
}

// moves returns the entries as "source > destination", relative to the home folder and the drive.
func (w *world) moves(p *Plan) string {
	var all []string
	for _, e := range p.Entries {
		all = append(all, fmt.Sprintf("%s %s > %s", e.Kind, strings.TrimPrefix(e.Source, w.home+"/"), strings.TrimPrefix(e.Destination, w.drive+"/")))
	}
	return strings.Join(all, ", ")
}

func (w *world) why(p *Plan) string {
	var all []string
	for _, c := range p.Undecided {
		all = append(all, strings.TrimPrefix(c.Path, w.home+"/")+": "+c.Why)
	}
	return strings.Join(all, "\n")
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		got[path] = fmt.Sprint(st.Ino, st.Nlink, st.Mode, st.Size, st.Mtim, st.Ctim)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestMake_Entry(t *testing.T) {
	w := newWorld(t)
	w.check(os.Symlink("/nowhere", w.old+"/link"))
	at := unix.NsecToTimespec(time.Now().AddDate(-3, 0, 0).UnixNano())
	w.check(unix.UtimesNanoAt(unix.AT_FDCWD, w.old+"/link", []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW))
	w.check(os.Link(w.old+"/video", w.old+"/sub/same"))
	p := w.make()
	if got := w.moves(p); got != "folder Documents/old > Docs/old" || len(p.Undecided) != 0 {
		t.Fatalf("entries %q, undecided %q", got, w.why(p))
	}
	e := p.Entries[0]
	if e.Files != 3 || e.Folders != 1 || e.Links != 1 || e.Logical != big+10+int64(len("/nowhere")) || e.IdleDays != 700 || len(e.ID) != 16 || e.Reason == "" {
		t.Errorf("entry %+v", e)
	}
	if e.Named != e.Logical+big {
		t.Errorf("%d bytes by name, and %d without counting a file twice", e.Named, e.Logical)
	}
	if len(e.Warnings) != 1 || !strings.Contains(e.Warnings[0], "hard links") {
		t.Errorf("warnings %q", e.Warnings)
	}
	if d := p.Destinations; len(d) != 1 || d[0].VolumeUUID != "U-1" || d[0].Problem != "" || d[0].Short || d[0].Need != e.Needs {
		t.Errorf("destinations %+v", d[0])
	}
}

// Version 2 of the classification took them for user data.
func TestMake_NoToolchains(t *testing.T) {
	w := newWorld(t)
	w.mirror(w.home+"/.rustup", w.drive+"/rustup")
	w.mirror(w.home+"/sdk", w.drive+"/sdk")
	w.file(w.home+"/.rustup/toolchains/1.79-example/lib/std", big, 800)
	w.file(w.home+"/sdk/go1.22.1/bin/go", big, 800)
	w.file(w.home+"/sdk/other/x", big, 800)
	p := w.make()
	if got := w.moves(p); got != "folder Documents/old > Docs/old, folder sdk/other > sdk/other" || len(p.Undecided) != 0 {
		t.Errorf("entries %q, undecided %q", got, w.why(p))
	}
}

func TestMake_NothingInToolHomes(t *testing.T) {
	for _, days := range []int{1, 800} {
		w := newWorld(t)
		for home, version := range map[string]string{".rustup": "toolchains/1.79", ".nvm": "versions/node/v20", ".pyenv": "versions/3.12", ".rbenv": "versions/3.3", ".local/share/uv": "python/cpython-3.12"} {
			home = w.home + "/" + home
			w.mirror(home, w.drive+"/"+filepath.Base(home))
			w.file(home+"/"+version+"/bin/x", big, days)
			w.file(home+"/backup.tar", big, 800)
			w.file(filepath.Dir(home+"/"+version)+"/loose", big, 800)
			w.file(home+"/shims/x", big, 800)
		}
		// Files next to a tool in a folder that isn't its own are listed, as next to a cache.
		w.mirror(w.home+"/sdk", w.drive+"/sdk")
		w.mirror(w.home+"/.local/share", w.drive+"/share")
		w.file(w.home+"/sdk/go1.22.1/bin/go", big, days)
		w.file(w.home+"/sdk/loose", big, 800)
		w.file(w.home+"/.local/share/loose", big, 800)
		p := w.make()
		moves := strings.Split(w.moves(p), ", ")
		slices.Sort(moves)
		if want := []string{"files .local/share > share", "files sdk > sdk", "folder Documents/old > Docs/old"}; !slices.Equal(moves, want) || len(p.Undecided) != 0 {
			t.Errorf("%d days: entries %q, undecided %q", days, moves, w.why(p))
		}
	}
}

func TestMake_FilesOnly(t *testing.T) {
	w := newWorld(t)
	w.cfg.Destinations["nas"].Mirror[w.home+"/Videos"] = w.drive + "/Videos"
	w.file(w.home+"/Videos/film", big, 800)
	w.file(w.home+"/Videos/app/go.mod", 5, 1) // with a project below it, only its own files are user data
	w.file(w.drive+"/Videos/other", 5, 1)     // the folder itself may exist
	w.during = func() { w.check(unix.Mkfifo(w.home+"/Videos/pipe", 0o600)) }
	p := w.make()
	if got := w.moves(p); !strings.Contains(got, "files Videos > Videos") {
		t.Fatalf("entries %q, undecided %q", got, w.why(p))
	}
	for _, e := range p.Entries {
		if e.Kind == Files && (e.Files != 1 || e.Folders != 0 || e.Logical != big || len(e.Warnings) != 1) {
			t.Errorf("entry %+v", e)
		}
	}
	w.check(os.Remove(w.home + "/Videos/pipe"))
	w.file(w.drive+"/Videos/FILM", 5, 1)
	if p := w.make(); strings.Contains(w.moves(p), "Videos") || !strings.Contains(w.why(p), "Videos: ") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestMake_LeavesOut(t *testing.T) {
	inode := func(w *world, path string) uint64 {
		var st unix.Stat_t
		w.check(lstat(path, &st))
		return st.Ino
	}
	for name, tc := range map[string]struct {
		during func(*world) // changes the disk after the scan
		setup  func(*world) // or before it
		want   string
	}{
		"gone":       {during: func(w *world) { w.check(os.RemoveAll(w.old)) }, want: "it is gone"},
		"now a file": {during: func(w *world) { w.check(os.RemoveAll(w.old)); w.file(w.old, 1, 800) }, want: "is no longer a folder"},
		"now a link": {during: func(w *world) { w.check(os.Rename(w.old, w.old+"2")); w.check(os.Symlink(w.old+"2", w.old)) }, want: "Documents/old is a symlink"},
		"link on the way": {during: func(w *world) {
			d := w.home + "/Documents"
			w.check(os.Rename(d, d+"2"))
			w.check(os.Symlink(d+"2", d))
		}, want: "Documents is a symlink"},
		"emptied":     {during: func(w *world) { w.check(os.RemoveAll(w.old)); w.mkdir(w.old) }, want: "no files any more"},
		"recent file": {during: func(w *world) { w.file(w.old+"/sub/x", 1, 10) }, want: "sub/x was modified on"},
		"future file": {during: func(w *world) { w.file(w.old+"/sub/x", 1, -10) }, want: "sub/x was modified on"},
		"no time": {during: func(w *world) { w.check(os.Chtimes(w.old+"/sub/small", time.Unix(0, 0), time.Unix(0, 0))) },
			want: "sub/small has no usable time"},
		"new large file": {during: func(w *world) { w.file(w.old+"/x", big, 800) }, want: "since its last use was looked up"},
		"other large file": {during: func(w *world) {
			w.check(os.Rename(w.old+"/video", w.home+"/video"))
			w.file(w.old+"/replacement", big+10, 800)
		}, want: "since its last use was looked up"},
		"large file replaced": {during: func(w *world) {
			st, err := os.Lstat(w.old + "/video")
			w.check(err)
			w.file(w.home+"/twin", big, 800)
			w.check(os.Chtimes(w.home+"/twin", st.ModTime(), st.ModTime()))
			w.check(os.Rename(w.home+"/twin", w.old+"/video"))
		}, want: "since its last use was looked up"},
		"excluded file replaced": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old + "/sub/small"} }, during: func(w *world) {
			w.file(w.home+"/twin", 20, 700)
			w.check(os.Rename(w.home+"/twin", w.old+"/sub/small"))
		}, want: "sub/small, which the config excludes"},
		"excluded folder replaced": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old + "/sub"} }, during: func(w *world) {
			w.check(os.Rename(w.old+"/sub", w.home+"/sub"))
			w.file(w.old+"/sub/small", 10, 700)
		}, want: "sub, which the config excludes"},
		"exclusion shows up": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old + "/" + composed + "/x"} },
			during: func(w *world) { w.file(w.old+"/"+decomposed+"/X", 1, 700) }, want: "x, which the config excludes"},
		"exclusion shows up behind a link": {setup: func(w *world) {
			w.check(os.Symlink(w.old+"/none", w.home+"/link"))
			w.cfg.Scan.Exclude = []string{w.home + "/link/x"}
		}, during: func(w *world) { w.file(w.old+"/none/x", 1, 700) }, want: "x, which the config excludes"},
		"excluded itself, replaced": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old} }, during: func(w *world) {
			w.check(os.Rename(w.old, w.home+"/before"))
			w.mkdir(w.old)
			w.check(os.Rename(w.home+"/before/video", w.old+"/video"))
		}, want: "it is /"},
		"project above":    {during: func(w *world) { w.file(w.home+"/Documents/go.mod", 1, 1) }, want: "belongs to a project"},
		"project below":    {during: func(w *world) { w.file(w.old+"/sub/package.json", 1, 700) }, want: "belongs to a project"},
		"build output":     {during: func(w *world) { w.file(w.old+"/node_modules/pkg/file", 1, 700) }, want: "belongs to a project"},
		"repository above": {during: func(w *world) { w.mkdir(w.home + "/Documents/.git") }, want: "belongs to a project"},
		"pipe":             {during: func(w *world) { w.check(unix.Mkfifo(w.old+"/pipe", 0o600)) }, want: "pipe is a socket, pipe or device"},
		"hard link out":    {during: func(w *world) { w.check(os.Link(w.old+"/sub/small", w.home+"/twin")) }, want: "sub/small has another hard link outside"},
		"unreadable": {during: func(w *world) {
			w.check(os.Chmod(w.old+"/sub", 0))
			w.t.Cleanup(func() { _ = os.Chmod(w.old+"/sub", 0o700) })
		}, want: "sub can't be read"},
		"excluded file":   {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old + "/sub/small"} }, want: "it contains"},
		"excluded folder": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old + "/sub"} }, want: "which the config excludes"},
		"excluded itself": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.old} }, want: "it is /"},
		"in an exclusion": {setup: func(w *world) { w.cfg.Scan.Exclude = []string{w.home + "/Documents"} }, want: "it is inside"},
		"excluded by link": {setup: func(w *world) {
			l := w.home + "/link"
			w.check(os.Symlink(w.old+"/sub", l))
			w.cfg.Scan.Exclude = []string{l}
		}, want: "it contains"},
		"excluded, composed": {setup: func(w *world) {
			w.file(w.old+"/"+decomposed+"/x", 1, 800)
			w.cfg.Scan.Exclude = []string{w.old + "/" + composed + "/x"}
		}, want: "it contains"},
		"excluded, decomposed": {setup: func(w *world) {
			w.file(w.old+"/"+composed+"/x", 1, 800)
			w.cfg.Scan.Exclude = []string{w.old + "/" + decomposed + "/x"}
		}, want: "it contains"},
		"data_dir":        {setup: func(w *world) { w.cfg.DataDir = w.old + "/sub" }, want: "it contains data_dir"},
		"config folder":   {setup: func(w *world) { w.cfg.Path = w.old + "/sub/none.toml" }, want: "it contains the folder of the config file"},
		"linked config":   {setup: func(w *world) { w.check(os.Symlink(w.old+"/sub/small", w.cfg.Path)) }, want: "it contains the config file"},
		"in the config's": {setup: func(w *world) { w.cfg.Path = w.home + "/config.toml" }, want: "it is inside the folder of the config file"},
		"placeholder": {setup: func(w *world) {
			ino := inode(w, w.old+"/sub/small")
			placeholder = func(st *unix.Stat_t) bool { return st.Ino == ino }
		}, want: "sub/small is in the cloud"},
		"placeholder on the way": {setup: func(w *world) {
			ino := inode(w, w.home+"/Documents")
			placeholder = func(st *unix.Stat_t) bool { return st.Ino == ino }
		}, want: "Documents is in the cloud"},
		"another filesystem": {setup: func(w *world) {
			fstatat = func(fd int, name string, st *unix.Stat_t, flags int) error {
				err := unix.Fstatat(fd, name, st, flags)
				if name == "sub" {
					st.Dev++
				}
				return err
			}
		}, want: "sub is on another filesystem"},
		"no mirror":      {setup: func(w *world) { clear(w.cfg.Destinations["nas"].Mirror) }, want: "no mirror"},
		"missing mirror": {setup: func(w *world) { clear(w.cfg.Destinations["nas"].Mirror); w.mirror(w.home+"/none", w.drive) }, want: "no mirror"},
		"two destinations": {setup: func(w *world) {
			w.cfg.Destinations["b"] = config.Destination{Root: w.drive, Mirror: map[string]string{w.home + "/Documents": w.drive + "/B"}}
		}, want: "to several places"},
		"same volume": {setup: func(w *world) {
			var st unix.Stat_t
			w.check(lstat(w.old, &st))
			w.volume.Device = uint64(st.Dev)
		}, want: "already on the volume of nas"},
		"target inside":         {setup: func(w *world) { w.mirror(w.home+"/Documents", w.old+"/x") }, want: "inside each other"},
		"target exists":         {setup: func(w *world) { w.mkdir(w.drive + "/Docs/old") }, want: "something is already at"},
		"target in other case":  {setup: func(w *world) { w.mkdir(w.drive + "/Docs/OLD") }, want: "its target "},
		"target is a dead link": {setup: func(w *world) { w.mkdir(w.drive + "/Docs"); w.check(os.Symlink("/none", w.drive+"/Docs/old")) }, want: "is a symlink"},
		"file on the way":       {setup: func(w *world) { w.file(w.drive+"/Docs", 1, 1) }, want: "is not a folder"},
		"link out of the drive": {setup: func(w *world) { w.check(os.Symlink(w.data, w.drive+"/Docs")) }, want: "is a symlink"},
		"link in the drive": {setup: func(w *world) {
			w.mkdir(w.drive + "/Videos")
			w.check(os.Symlink("Videos", w.drive+"/Docs"))
		}, want: "is a symlink"},
		"mount in the drive":    {setup: func(w *world) { w.mkdir(w.drive + "/Docs"); w.elsewhere(w.drive+"/Docs", 1) }, want: "is not on the volume of nas"},
		"other drive meanwhile": {setup: func(w *world) { w.elsewhere(w.drive, 1) }, want: "is not on the volume of nas"},
		"mirror below":          {setup: func(w *world) { w.mirror(w.old+"/sub", w.drive+"/Sub") }, want: "mirror of its own for sub"},
		"mirror below elsewhere": {setup: func(w *world) {
			w.cfg.Destinations["b"] = config.Destination{Root: w.drive, Mirror: map[string]string{w.old + "/sub": w.drive + "/Sub"}}
		}, want: "mirror of its own for sub"},
		"a volume of its own": {setup: func(w *world) {
			w.elsewhere(w.old, 2)
			if long := walk.Alias(w.old); long != "" {
				w.elsewhere(long, 2)
			}
		}, want: "it is the top folder of a volume"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { fstatat, placeholder = unix.Fstatat, walk.Placeholder })
			w := newWorld(t)
			if tc.setup != nil {
				tc.setup(w)
			}
			if tc.during != nil {
				w.during = func() { tc.during(w) }
			}
			p := w.make()
			if got := w.moves(p); got != "" || !strings.Contains(w.why(p), "Documents/old: ") || !strings.Contains(w.why(p), tc.want) || len(p.Destinations) != 0 {
				t.Errorf("entries %q, undecided %q, want %q", got, w.why(p), tc.want)
			}
		})
	}
}

// The memory runs out while a source is listed, which must not look like a folder that can't be moved.
func TestMemory_LimitWhileASourceIsListed(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	w := newWorld(t)
	req := w.request(w.scan(w.home))
	if p, err := Make(memlimit.With(t.Context(), 1<<40), req); err != nil || len(p.Entries) != 1 {
		t.Fatalf("with a generous limit: %+v, %v", p, err)
	}
	if p, err := Make(memlimit.With(t.Context(), 1), req); !errors.Is(err, memlimit.ErrReached) || p != nil {
		t.Errorf("%+v, %v", p, err)
	}
	debug.FreeOSMemory()
	var ballast []byte
	w.during = func() { ballast = make([]byte, 1<<30) }
	p, err := Make(memlimit.With(t.Context(), config.Size(memstats.Held()+256<<20)), req)
	runtime.KeepAlive(ballast)
	if !errors.Is(err, memlimit.ErrReached) || p != nil {
		t.Errorf("late: %+v, %v", p, err)
	}
	if len(ballast) == 0 {
		t.Error("it stopped before the source was listed")
	}
}
