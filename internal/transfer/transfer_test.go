package transfer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

const (
	odd    = "a\x1b[2J\n\u202e \u00e9"
	attr   = "user.diskmap.test" // Linux needs the prefix
	double = "\x00\x05\x16\x07\x00\x02\x00\x00"
)

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// hook gets the steps of every job from newJob.
var hook = func(step, path string) {}

func write(path, content string) error { return os.WriteFile(path, []byte(content), 0o644) }

// newJob returns a job with an empty source and root on the same volume, which seems to have a lot of room.
func newJob(t *testing.T, kind plan.Kind) Job {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err, os.Mkdir(base+"/source", 0o755), os.Mkdir(base+"/root", 0o755))
	t.Cleanup(func() { // read-only folders can't be emptied
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	replace(t, &lookup, func(string) (mount.Volume, error) { return mount.Volume{Free: 1 << 50}, nil })
	replace(t, &rename, strictRename)
	var st unix.Stat_t
	must(t, unix.Lstat(base+"/root", &st))
	return Job{ID: "MOVE1", Source: base + "/source", Kind: kind, Root: base + "/root", Dev: uint64(st.Dev), Ino: st.Ino,
		Target: base + "/root/archive/old/source", Hook: func(step, path string) { hook(step, path) }}
}

// strictRename refuses folders that aren't writable, as older versions of macOS do.
func strictRename(from int, name string, to int, newName string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(from, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if kindOf(&st) == unix.S_IFDIR && st.Mode&0o200 == 0 {
		return unix.EACCES
	}
	return renameNew(from, name, to, newName)
}

func (j Job) entry() string { return j.Root + "/" + stagingName + "/" + j.ID }

// small fills the source with one of each kind.
func (j Job) small(t *testing.T) {
	t.Helper()
	s := j.Source
	must(t, write(s+"/a", "first"), os.Mkdir(s+"/dir", 0o755), write(s+"/dir/b", "second"), os.Symlink("a", s+"/link"),
		os.Link(s+"/a", s+"/dir/hard"), write(s+"/z", "last"), unix.Lsetxattr(s+"/z", attr, []byte("tag"), 0))
	j.age(t)
}

// age gives everything in the source an old time.
func (j Job) age(t *testing.T) {
	t.Helper()
	at := []unix.Timespec{{Sec: 1500000000, Nsec: 123456789}, {Sec: 1400000000, Nsec: 987654321}}
	must(t, filepath.WalkDir(j.Source, func(path string, _ fs.DirEntry, err error) error {
		return errors.Join(err, unix.UtimesNanoAt(unix.AT_FDCWD, path, at, unix.AT_SYMLINK_NOFOLLOW))
	}))
}

// snapshot has everything about each item below dir except its last access. Without identity it has
// only what a copy must keep.
func snapshot(t *testing.T, dir string, identity bool) map[string]string {
	t.Helper()
	found := map[string]string{}
	must(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		content := ""
		switch {
		case d.Type().IsRegular():
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content = fmt.Sprintf("%d %x", len(b), sha256.Sum256(b))
		case d.Type() == fs.ModeSymlink:
			if content, err = os.Readlink(path); err != nil {
				return err
			}
		}
		attrs, err := xattrs(path)
		if err != nil {
			return err
		}
		st.Atim = unix.Timespec{}
		rel, _ := filepath.Rel(dir, path)
		if identity {
			found[rel] = fmt.Sprintf("%+v %q %q", st, content, attrs)
			return nil
		}
		delete(attrs, "com.apple.provenance")
		found[rel] = fmt.Sprintf("%o %d %q %q", st.Mode, st.Mtim.Nano(), content, attrs)
		return nil
	}))
	return found
}

func xattrs(path string) (map[string]string, error) {
	buf := make([]byte, 8<<20)
	n, err := unix.Llistxattr(path, buf)
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	for name := range strings.SplitSeq(string(buf[:n]), "\x00") {
		if name == "" {
			continue
		}
		n, err := unix.Lgetxattr(path, name, buf)
		if err != nil {
			return nil, fmt.Errorf("%s of %s: %w", name, path, err)
		}
		found[name] = string(buf[:n])
	}
	return found, nil
}

func equal(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("%s: %q was\n%.500s\nand is\n%.500s", what, name, want[name], got[name])
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: %q is new", what, name)
		}
	}
}

// onStep runs do once, at the first time of a step. An empty path fits every path.
func onStep(t *testing.T, step, path string, do func()) {
	t.Helper()
	ran := false
	hook = func(s, p string) {
		if !ran && s == step && (path == "" || path == p) {
			ran = true
			do()
		}
	}
	t.Cleanup(func() {
		hook = func(string, string) {}
		if !ran {
			t.Errorf("step %s %q never came", step, path)
		}
	})
}

func replace[T any](t *testing.T, what *T, with T) {
	t.Helper()
	old := *what
	*what = with
	t.Cleanup(func() { *what = old })
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// discarded removes the staged copy and checks that nothing is left of it.
func (j Job) discarded(t *testing.T) {
	t.Helper()
	must(t, Discard(j), Discard(j))
	if exists(j.entry()) {
		t.Error("the staging folder is still there")
	}
}

func TestCopyAndPublish_KeepsEverything(t *testing.T) {
	j := newJob(t, plan.Folder)
	s := j.Source
	large := strings.Repeat("0123456789abcdef", 200_000) // several buffers and a part of one
	must(t, write(s+"/large", large), write(s+"/empty", ""), write(s+"/"+odd, "odd"), write(s+"/tagged", "x"),
		os.Mkdir(s+"/empty folder", 0o755), os.MkdirAll(s+"/locked/inner", 0o755), write(s+"/locked/file", "read only"),
		os.Link(s+"/large", s+"/locked/hard"), os.Link(s+"/large", s+"/locked/inner/hard"),
		os.Symlink("../"+odd, s+"/locked/link"), os.Symlink("/nowhere/at all", s+"/broken"),
		unix.Lsetxattr(s+"/tagged", attr, []byte("a\x00b"), 0), unix.Lsetxattr(s+"/tagged", attr+".empty", nil, 0),
		unix.Lsetxattr(s+"/tagged", attr+".large", []byte(large[:3000]), 0), unix.Lsetxattr(s+"/locked", attr, []byte("folder"), 0),
		unix.Lsetxattr(s, attr, []byte("top"), 0))
	if runtime.GOOS == "linux" {
		must(t, write(s+"/invalid \xff", "invalid UTF-8"))
	}
	sparse, err := os.Create(s + "/sparse")
	must(t, err)
	_, err = sparse.WriteAt([]byte("end"), 5<<20)
	must(t, err, sparse.Close())
	systemAttributes(t, s)
	j.age(t)
	must(t, os.Chtimes(s+"/empty", time.Time{}, time.Unix(1450000000, 0))) // later than its creation
	must(t, os.Chmod(s+"/locked/file", 0o400), os.Chmod(s+"/locked/inner", 0o500), os.Chmod(s+"/locked", 0o555), os.Chmod(s, 0o555))
	before, plain := snapshot(t, s, true), snapshot(t, s, false)

	files, err := Copy(t.Context(), j)
	must(t, err)
	if exists(j.Target) {
		t.Error("Copy already made the target")
	}
	checkFiles(t, j, files, len(before))
	// The large file has three names, and each counts. The last number is what only this system has.
	recorded(t, j, files, 9, 3*3_200_000+3+1+9+(5<<20+3)+15+15+map[string]int64{"darwin": 1 + 3, "linux": 13}[runtime.GOOS])
	staged := snapshot(t, j.entry()+"/data", false)
	staged["."] = strings.Replace(staged["."], "40755 ", "40555 ", 1) // it stays writable until Publish
	equal(t, "staged copy", plain, staged)

	must(t, Publish(j))
	equal(t, "published copy", plain, snapshot(t, j.Target, false))
	if exists(j.entry()+"/data") || !exists(j.entry()+"/marker") {
		t.Error("the staging folder doesn't show that the copy was published")
	}
	must(t, Publish(j)) // as after an interruption
	j.discarded(t)
	equal(t, "published copy after Discard", plain, snapshot(t, j.Target, false))
	equal(t, "original", before, snapshot(t, s, true))
	var a, b, c unix.Stat_t
	must(t, unix.Lstat(j.Target+"/large", &a), unix.Lstat(j.Target+"/locked/hard", &b), unix.Lstat(j.Target+"/locked/inner/hard", &c))
	if a.Ino != b.Ino || a.Ino != c.Ino || a.Nlink != 3 {
		t.Error("the hard links were not kept")
	}
	if err := Publish(j); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Publish after Discard: %v", err)
	}
}

// checkFiles compares the list with the source as package os sees it.
func checkFiles(t *testing.T, j Job, files []moves.File, count int) {
	t.Helper()
	if len(files) != count {
		t.Errorf("%d files, want %d", len(files), count)
	}
	for _, f := range files {
		path := filepath.Join(j.Source, f.Path)
		var st unix.Stat_t
		must(t, unix.Lstat(path, &st))
		want := moves.File{Path: f.Path, Mtime: st.Mtim.Nano(), Mode: uint32(st.Mode) & 0o7777, UID: st.Uid, GID: st.Gid,
			Dev: uint64(st.Dev), Ino: st.Ino, Ctime: st.Ctim.Nano(), Created: f.Created, Lost: f.Lost}
		switch kindOf(&st) {
		case unix.S_IFREG:
			content, err := os.ReadFile(path)
			must(t, err)
			want.Kind, want.Size, want.SHA256 = moves.Regular, st.Size, sha256.Sum256(content)
		case unix.S_IFDIR:
			want.Kind = moves.Folder
		case unix.S_IFLNK:
			want.Kind, want.Size = moves.Link, st.Size
			want.Target, _ = os.Readlink(path)
		}
		if f != want {
			t.Errorf("file\n%+v, want\n%+v", f, want)
		}
		if f.Created == 0 {
			t.Errorf("%q has no creation time", f.Path)
		}
		// Linux can't set the creation time.
		if runtime.GOOS != "linux" && f.Lost != "" {
			t.Errorf("%q lost %s", f.Path, f.Lost)
		}
	}
}

// recorded checks that the record of moves takes the list for a move with these totals.
func recorded(t *testing.T, j Job, files []moves.File, count, bytes int64) {
	t.Helper()
	dir := t.TempDir()
	must(t, os.Mkdir(dir+"/data", 0o700), write(dir+"/data/index", ""), os.Mkdir(dir+"/config", 0o700))
	r, err := moves.Open(dir+"/data", dir+"/config/config.toml")
	must(t, err)
	defer func() { must(t, r.Close()) }()
	m := moves.Move{Plan: "p", Entry: "e", Source: j.Source, Root: j.Root, Destination: j.Target, Kind: j.Kind, Files: count, Bytes: bytes}
	id, err := r.Begin(m)
	must(t, err, r.Verify(id, files))
	if !validID.MatchString(id) {
		t.Errorf("the record uses the ID %q", id)
	}
}

func TestCopyAndPublish_SingleFiles(t *testing.T) {
	j := newJob(t, plan.Files)
	j.small(t)
	must(t, os.Link(j.Source+"/z", j.Source+"/z2"), os.Remove(j.Source+"/dir/hard"), unix.Mkfifo(j.Source+"/pipe", 0o600))
	j.age(t)
	must(t, os.MkdirAll(j.Target+"/dir", 0o755), write(j.Target+"/other", "from before"))
	before, plain := snapshot(t, j.Source, true), snapshot(t, j.Source, false)

	files, err := Copy(t.Context(), j)
	must(t, err)
	checkFiles(t, j, files, 3)
	recorded(t, j, files, 3, 5+4+4)

	// The second rename fails, as in a crash between two files.
	calls := 0
	replace(t, &rename, func(from int, name string, to int, newName string) error {
		if calls++; calls == 2 {
			return unix.EIO
		}
		return strictRename(from, name, to, newName)
	})
	if err := Publish(j); !errors.Is(err, unix.EIO) {
		t.Fatalf("interrupted Publish: %v", err)
	}
	if !exists(j.Target+"/a") || !exists(j.entry()+"/data/z") {
		t.Error("a file is in neither place")
	}
	must(t, Publish(j), Publish(j))
	j.discarded(t)

	got := snapshot(t, j.Target, false)
	for _, name := range []string{"a", "z", "z2"} {
		if got[name] != plain[name] {
			t.Errorf("%s was %s and is %s", name, plain[name], got[name])
		}
	}
	if len(got) != 6 || !strings.Contains(got["other"], " 11 ") && !strings.Contains(got["other"], "\"11 ") {
		t.Errorf("the target has %v", got)
	}
	equal(t, "original", before, snapshot(t, j.Source, true))
}

func TestCopy_SingleFilesChange(t *testing.T) {
	for name, do := range map[string]func(s string) error{
		"new file":      func(s string) error { return write(s+"/zz", "") },
		"file vanishes": func(s string) error { return os.Remove(s + "/z") },
		"other folder":  func(s string) error { return errors.Join(os.Rename(s, s+" away"), os.CopyFS(s, os.DirFS(s+" away"))) },
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Files)
			j.small(t)
			must(t, os.Remove(j.Source+"/dir/hard"))
			onStep(t, "checked", "", func() { must(t, do(j.Source)) })
			if _, err := Copy(t.Context(), j); !errors.Is(err, errChanged) {
				t.Errorf("err = %v", err)
			}
			j.discarded(t)
		})
	}
}

// Another program changes the original while it is copied.
func TestCopy_SourceChanges(t *testing.T) {
	overwrite := func(path, content string) error {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		return errors.Join(write(path, content), unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{st.Atim, st.Mtim}, 0))
	}
	grow := func(path string) error {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = f.WriteString("more")
		return errors.Join(err, f.Close())
	}
	swap := func(path string, with func(string) error) error {
		return errors.Join(os.Rename(path, path+" away"), with(path))
	}
	toLink := func(path string) error { return os.Symlink(path+" away", path) }
	pipe := func(path string) error { return unix.Mkfifo(path, 0o600) }

	for name, c := range map[string]struct {
		step, path string
		do         func(s string) error
	}{
		"same size and time before": {"listed", "", func(s string) error { return overwrite(s+"/z", "LAST") }},
		"same size and time during": {"opened", "z", func(s string) error { return overwrite(s+"/z", "LAST") }},
		"same size and time after":  {"copied", "z", func(s string) error { return overwrite(s+"/z", "LAST") }},
		"at the end":                {"checked", "", func(s string) error { return overwrite(s+"/z", "LAST") }},
		"grows":                     {"opened", "z", func(s string) error { return grow(s + "/z") }},
		"shrinks":                   {"opened", "z", func(s string) error { return os.Truncate(s+"/z", 1) }},
		"vanishes before":           {"listed", "", func(s string) error { return os.Remove(s + "/z") }},
		"vanishes after":            {"copied", "z", func(s string) error { return os.Remove(s + "/z") }},
		"replaced by a link":        {"listed", "", func(s string) error { return swap(s+"/z", toLink) }},
		"replaced by a pipe":        {"listed", "", func(s string) error { return swap(s+"/z", pipe) }},
		"replaced later":            {"copied", "z", func(s string) error { return swap(s+"/z", toLink) }},
		"folder now a link":         {"copied", "a", func(s string) error { return swap(s+"/dir", toLink) }},
		"folder a link at the end":  {"checked", "", func(s string) error { return swap(s+"/dir", toLink) }},
		"source now a link":         {"checked", "", func(s string) error { return swap(s, toLink) }},
		"link leads elsewhere": {"listed", "", func(s string) error {
			return errors.Join(os.Remove(s+"/link"), os.Symlink("z", s+"/link"))
		}},
		"new file":         {"checked", "", func(s string) error { return write(s+"/dir/new", "new") }},
		"new attribute":    {"copied", "z", func(s string) error { return unix.Lsetxattr(s+"/z", attr, []byte("new"), 0) }},
		"new permissions":  {"checked", "", func(s string) error { return os.Chmod(s+"/dir/b", 0o600) }},
		"new outside link": {"checked", "", func(s string) error { return os.Link(s+"/dir/b", s+" away") }},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			var after map[string]string
			parent := filepath.Dir(j.Source)
			onStep(t, c.step, c.path, func() {
				must(t, c.do(j.Source))
				after = snapshot(t, parent, true)
				if (c.step == "listed" || c.step == "opened") && name != "link leads elsewhere" {
					hook = func(step, _ string) {
						if step == "flushed" {
							t.Error("the change was not noticed at the file")
						}
					}
				}
			})
			if files, err := Copy(t.Context(), j); err == nil || files != nil {
				t.Errorf("Copy returned %d files and %v", len(files), err)
			}
			if err := Publish(j); err == nil || exists(j.Target) {
				t.Errorf("a failed copy was published: %v", err)
			}
			j.discarded(t)
			now := snapshot(t, parent, true)
			for _, m := range []map[string]string{after, now} {
				maps.DeleteFunc(m, func(path, _ string) bool { return path == "." || strings.HasPrefix(path, "root") })
			}
			equal(t, "original", after, now)
		})
	}
}

func TestCopy_RefusesSource(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(t *testing.T, j *Job)
		want    string
	}{
		"pipe": {func(t *testing.T, j *Job) { must(t, unix.Mkfifo(j.Source+"/pipe", 0o600)) }, "socket, pipe or device"},
		"socket": {func(t *testing.T, j *Job) {
			t.Chdir(j.Source) // the full path can be too long for a socket
			l, err := net.Listen("unix", "socket")
			must(t, err)
			t.Cleanup(func() { _ = l.Close() })
		}, "socket, pipe or device"},
		"hard link outside": {func(t *testing.T, j *Job) { must(t, os.Link(j.Source+"/z", j.Source+" outside")) }, "outside"},
		"no files":          {func(t *testing.T, j *Job) { must(t, os.RemoveAll(j.Source), os.Mkdir(j.Source, 0o755)) }, "no files"},
		"cloud": {func(t *testing.T, _ *Job) {
			replace(t, &placeholder, func(st *unix.Stat_t) bool { return st.Size == int64(len("last")) })
		}, "cloud"},
		"other volume": {func(t *testing.T, _ *Job) {
			replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
				err := unix.Fstatat(dir, name, st, flags)
				if name == "dir" {
					st.Dev++
				}
				return err
			})
		}, "another volume"},
		"source is a link": {func(t *testing.T, j *Job) {
			must(t, os.Rename(j.Source, j.Source+"2"), os.Symlink(j.Source+"2", j.Source))
		}, ""},
		"link on the way": {func(t *testing.T, j *Job) {
			must(t, os.Symlink(filepath.Dir(j.Source), j.Source+" way"))
			j.Source += " way/source"
		}, ""},
		"source is a file":   {func(_ *testing.T, j *Job) { j.Source += "/a" }, ""},
		"source is missing":  {func(_ *testing.T, j *Job) { j.Source += "/none" }, ""},
		"source in the root": {func(t *testing.T, j *Job) { must(t, os.Rename(j.Source, j.Root+"/s")); j.Source = j.Root + "/s" }, "in the destination"},
		"root in the source": {func(t *testing.T, j *Job) { must(t, os.Rename(j.Root, j.Source+"/r")); j.moveRoot(j.Source + "/r") }, "is the destination"},
		"root is the source": {func(t *testing.T, j *Job) { *j = j.on(t, j.Source) }, "in the destination"},
		"not enough room":    {func(t *testing.T, _ *Job) { spare(t, 10) }, "not enough room"},
		"volume can't be asked": {func(t *testing.T, _ *Job) {
			replace(t, &lookup, func(string) (v mount.Volume, err error) { return v, unix.EIO })
		}, ""},
		"no room for a hole in a file": {func(t *testing.T, j *Job) {
			must(t, os.Truncate(j.Source+"/z", 1<<20))
			spare(t, 1<<19)
		}, "not enough room"},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			c.prepare(t, &j)
			_, err := Copy(t.Context(), j)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if exists(j.Root + "/" + stagingName) {
				t.Error("it wrote to the destination")
			}
		})
	}
}

func (j *Job) moveRoot(root string) { j.Root, j.Target = root, root+"/archive" }

func (j Job) on(t *testing.T, root string) Job {
	t.Helper()
	var st unix.Stat_t
	must(t, unix.Lstat(root, &st))
	j.moveRoot(root)
	j.Dev, j.Ino = uint64(st.Dev), st.Ino
	return j
}

// spare makes the destination look like it has only a few bytes more than must be left.
func spare(t *testing.T, bytes uint64) {
	t.Helper()
	replace(t, &lookup, func(string) (mount.Volume, error) { return mount.Volume{Free: plan.Margin + bytes}, nil })
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }

// The destination fails, can't keep something, or has something else than was written.
func TestCopy_DestinationFails(t *testing.T) {
	in := func(step, path string, do func(partial string) error) func(*testing.T, Job) {
		return func(t *testing.T, j Job) {
			onStep(t, step, path, func() { must(t, do(j.entry()+"/partial")) })
		}
	}
	keepTime := func(path string, do func() error) error {
		var st unix.Stat_t
		err := unix.Lstat(path, &st)
		return errors.Join(err, do(), unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{st.Atim, st.Mtim}, unix.AT_SYMLINK_NOFOLLOW))
	}
	foreign := map[string]string{"name taken": "z", "folder taken": "dir", "link taken": "link", "extra file": "dir/new", "extra ._ file": "._z", "attributes in ._z": "._z", "replaced by an equal file": "z",
		"other link target": "link", "link for a file": "z", "hard link broken": "dir/hard", "two files became one": "twin2"}
	for name, c := range map[string]struct {
		prepare func(*testing.T, Job)
		want    string
	}{
		"full": {func(t *testing.T, _ Job) {
			replace(t, &into, func(*os.File) io.Writer { return writer(func([]byte) (int, error) { return 0, unix.ENOSPC }) })
		}, "no space"},
		"short write": {func(t *testing.T, _ Job) {
			replace(t, &into, func(f *os.File) io.Writer {
				return writer(func(b []byte) (int, error) { return f.Write(b[:len(b)-1]) })
			})
		}, "short write"},
		"silent short write": {func(t *testing.T, _ Job) {
			replace(t, &into, func(f *os.File) io.Writer {
				return writer(func(b []byte) (int, error) { _, err := f.Write(b[:len(b)-1]); return len(b), err })
			})
		}, "another size"},
		"no room for the marker": {func(t *testing.T, _ Job) {
			lines := 0
			replace(t, &writeLine, func(f *os.File, line string) (int, error) {
				if lines++; lines > 2 {
					n, _ := f.WriteString(line[:len(line)/2])
					return n, unix.ENOSPC
				}
				return f.WriteString(line)
			})
		}, "no space"},
		"no attributes": {func(t *testing.T, _ Job) {
			replace(t, &fsetxattr, func(int, string, []byte, int) error { return unix.ENOTSUP })
		}, "can't keep the attribute"},
		"attributes silently dropped": {func(t *testing.T, _ Job) {
			replace(t, &fsetxattr, func(int, string, []byte, int) error { return nil })
		}, "another extended attribute"},
		"no hard links": {func(t *testing.T, _ Job) {
			replace(t, &linkat, func(int, string, int, string, int) error { return unix.ENOTSUP })
		}, "make a hard link"},
		"no exclusive rename": {func(t *testing.T, j Job) {
			replace(t, &rename, func(int, string, int, string) error { return unix.EINVAL })
			t.Cleanup(func() {
				if exists(j.entry()) {
					t.Error("the staging folder is still there")
				}
			})
		}, "without the risk of replacing"},
		"name taken":   {in("copied", "a", func(p string) error { return write(p+"/z", "") }), "already has this name"},
		"folder taken": {in("copied", "a", func(p string) error { return os.Mkdir(p+"/dir", 0o700) }), "already has this name"},
		"link taken":   {in("copied", "a", func(p string) error { return os.Symlink("a", p+"/link") }), "already has this name"},
		"extra file":   {in("flushed", "", func(p string) error { return write(p+"/dir/new", "") }), "another modification time"},
		"replaced by an equal file": {in("copied", "z", func(p string) error {
			at := time.Unix(1400000000, 987654321)
			return errors.Join(os.Rename(p+"/z", p+"/../../away"), write(p+"/z", "last"), unix.Lsetxattr(p+"/z", attr, []byte("tag"), 0), os.Chtimes(p+"/z", at, at))
		}), "was replaced"},
		"attributes in ._z": {in("copied", "a", func(p string) error { return write(p+"/._z", double+"unrelated") }), "only in the copy"},
		"extra ._ file":     {in("flushed", "", func(p string) error { return keepTime(p, func() error { return write(p+"/._z", "") }) }), "only in the copy"},
		"missing":           {in("flushed", "", func(p string) error { return keepTime(p, func() error { return os.Remove(p + "/z") }) }), "is missing"},
		"other spelling":    {in("flushed", "", func(p string) error { return keepTime(p, func() error { return os.Rename(p+"/z", p+"/Z") }) }), "is missing"},
		"other content": {in("flushed", "", func(p string) error {
			return keepTime(p+"/z", func() error { return write(p+"/z", "LAST") })
		}), "another content"},
		"other content of a hard link": {in("flushed", "", func(p string) error {
			return keepTime(p+"/a", func() error { return write(p+"/a", "FIRST") })
		}), "another content"},
		"changed while it is read back": {in("reread", "z", func(p string) error { return write(p+"/z", "longer") }), "changed"},
		"other time": {in("flushed", "", func(p string) error {
			at := time.Unix(1400000003, 0)
			return os.Chtimes(p+"/z", at, at)
		}), "another modification time"},
		"other attribute": {in("flushed", "", func(p string) error { return unix.Lsetxattr(p+"/z", attr, []byte("new"), 0) }), "another extended attribute"},
		"extra attribute": {in("flushed", "", func(p string) error { return unix.Lsetxattr(p+"/a", attr, []byte("new"), 0) }), "another extended attribute"},
		"other link target": {in("flushed", "", func(p string) error {
			return keepTime(p, func() error { return errors.Join(os.Remove(p+"/link"), os.Symlink("z", p+"/link")) })
		}), "another link target"},
		"link for a file": {in("flushed", "", func(p string) error {
			return keepTime(p, func() error { return errors.Join(os.Remove(p+"/z"), os.Symlink("a", p+"/z")) })
		}), "another kind"},
		"hard link broken": {in("flushed", "", func(p string) error {
			return keepTime(p+"/dir", func() error {
				return errors.Join(os.Remove(p+"/dir/hard"), write(p+"/dir/hard", "first"),
					os.Chtimes(p+"/dir/hard", time.Unix(1400000000, 0), time.Unix(1400000000, 0)))
			})
		}), "no longer a hard link"},
		"two files became one": {func(t *testing.T, j Job) {
			must(t, write(j.Source+"/twin", "same"), write(j.Source+"/twin2", "same"))
			j.age(t)
			in("flushed", "", func(p string) error {
				return keepTime(p, func() error { return errors.Join(os.Remove(p+"/twin2"), os.Link(p+"/twin", p+"/twin2")) })
			})(t, j)
		}, "became the same one"},
		"hard link to outside": {in("flushed", "", func(p string) error { return os.Link(p+"/z", p+"/../../stray") }), "outside"},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			c.prepare(t, j)
			before := snapshot(t, j.Source, true)
			_, err := Copy(t.Context(), j)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if err := Publish(j); err == nil || exists(j.Target) {
				t.Errorf("a failed copy was published: %v", err)
			}
			equal(t, "original", before, snapshot(t, j.Source, true))
			if path := foreign[name]; path != "" {
				path = j.entry() + "/partial/" + path
				if err := Discard(j); err == nil || !exists(path) || !exists(j.entry()+"/partial/a") {
					t.Errorf("Discard with something that Copy didn't make: %v", err)
				}
				must(t, os.Remove(path))
			}
			if name == "other spelling" {
				must(t, os.Rename(j.entry()+"/partial/Z", j.entry()+"/partial/z"))
			}
			j.discarded(t)
		})
	}
}

// What a destination may lose is noted for each file.
func TestCopy_NotesLoss(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	onStep(t, "flushed", "", func() { must(t, os.Chmod(j.entry()+"/partial/dir/b", 0o600)) })
	files, err := Copy(t.Context(), j)
	must(t, err)
	for _, f := range files {
		if strings.Contains(f.Lost, "permissions") != (f.Path == "dir/b") {
			t.Errorf("%q lost %q", f.Path, f.Lost)
		}
	}
}

// Without its owner, a copy can have another group, which must not get more than everyone has.
func TestCopy_OwnerNotKept(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	must(t, os.Chmod(j.Source+"/z", 0o640), os.Chmod(j.Source+"/dir/b", 0o664), os.Chmod(j.Source, 0o550))
	replace(t, &chown, func(*os.File, int, int) error { return unix.EPERM })
	files, err := Copy(t.Context(), j)
	must(t, err)
	for _, f := range files {
		if strings.Contains(f.Lost, "permissions") != slices.Contains([]string{".", "z", "dir/b"}, f.Path) {
			t.Errorf("%q lost %q", f.Path, f.Lost)
		}
	}
	must(t, Publish(j), os.Chmod(j.Target, 0o700), Publish(j)) // as if it was stopped before the last change
	for path, want := range map[string]fs.FileMode{"": 0o500, "/z": 0o600, "/dir/b": 0o644, "/dir": 0o755} {
		if st, err := os.Stat(j.Target + path); err != nil || st.Mode().Perm() != want {
			t.Errorf("%q has the mode %v, want %v (%v)", path, st.Mode(), want, err)
		}
	}
}

func TestCopy_StagingOfAnotherUser(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
		err := unix.Fstatat(dir, name, st, flags)
		if name == j.ID {
			st.Uid++
		}
		return err
	})
	if _, err := Copy(t.Context(), j); err == nil || !strings.Contains(err.Error(), "another user") || exists(j.entry()+"/marker") {
		t.Errorf("err = %v", err)
	}
}

func TestCopy_CancelledAtEveryStep(t *testing.T) {
	steps := 0
	hook = func(string, string) { steps++ }
	t.Cleanup(func() { hook = func(string, string) {} })
	j := newJob(t, plan.Folder)
	j.small(t)
	_, err := Copy(t.Context(), j)
	all := steps
	must(t, err)
	j.discarded(t)
	before := snapshot(t, j.Source, true)
	for i := 1; i <= all; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		steps = 0
		at := ""
		hook = func(step, path string) {
			if steps++; steps == i {
				at = step + " " + path
				cancel()
			} else if steps > i && (step == "opened" || step == "read" || step == "reread") {
				t.Errorf("%s %q came after it was cancelled at %s", step, path, at)
			}
		}
		if _, err := Copy(ctx, j); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled at step %d, %s: %v", i, at, err)
		}
		cancel()
		if err := Publish(j); err == nil {
			t.Errorf("published after it was cancelled at %s", at)
		}
		j.discarded(t)
	}
	equal(t, "original", before, snapshot(t, j.Source, true))
}

func TestCopy_StagedBefore(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	_, err := Copy(t.Context(), j)
	must(t, err)
	before := snapshot(t, j.Root, true)
	if _, err := Copy(t.Context(), j); !errors.Is(err, fs.ErrExist) {
		t.Errorf("err = %v", err)
	}
	equal(t, "staged copy", before, snapshot(t, j.Root, true))
}

// The marker is complete before the first file is there.
func TestCopy_MarkerFirst(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	real := rename
	replace(t, &rename, func(from int, name string, to int, newName string) error {
		if name == newMarker {
			if found, err := os.ReadDir(j.entry() + "/partial"); err != nil || len(found) > 0 {
				t.Errorf("before the marker: %v, %v", found, err)
			}
			text, err := os.ReadFile(j.entry() + "/" + newMarker)
			must(t, err)
			if want := "diskmap move MOVE1 folder\n755\nfile \"a\"\nfolder \"dir\"\nfile \"dir/b\"\nfile \"dir/hard\"\nlink \"link\"\nfile \"z\"\nmade "; !strings.HasPrefix(string(text), want) {
				t.Errorf("the marker is %q", text)
			}
		}
		return real(from, name, to, newName)
	})
	onStep(t, "opened", "a", func() {
		if !exists(j.entry() + "/marker") {
			t.Error("a file came before the marker")
		}
	})
	_, err := Copy(t.Context(), j)
	must(t, err)
}

func TestPublish_Refuses(t *testing.T) {
	occupy := func(path string) func(*testing.T, *Job) {
		return func(t *testing.T, j *Job) {
			must(t, os.MkdirAll(filepath.Dir(filepath.Join(j.Root, path)), 0o755), write(filepath.Join(j.Root, path), "taken"))
		}
	}
	for name, c := range map[string]struct {
		prepare func(*testing.T, *Job)
		want    error
	}{
		"file at the target":   {occupy("archive/old/source"), fs.ErrExist},
		"folder at the target": {func(t *testing.T, j *Job) { must(t, os.MkdirAll(j.Target, 0o755)) }, fs.ErrExist},
		"link at the target": {func(t *testing.T, j *Job) {
			must(t, os.MkdirAll(filepath.Dir(j.Target), 0o755), os.Symlink("nowhere", j.Target))
		}, fs.ErrExist},
		"other case":            {occupy("archive/old/SOURCE"), fs.ErrExist},
		"other case on the way": {occupy("ARCHIVE"), nil},
		"file on the way":       {occupy("archive/old"), nil},
		"link on the way": {func(t *testing.T, j *Job) {
			must(t, os.Mkdir(j.Root+"/real", 0o755), os.Symlink("real", j.Root+"/archive"))
		}, nil},
		"target appears at the last moment": {func(t *testing.T, j *Job) {
			onStep(t, "publish", "", func() { must(t, os.Mkdir(j.Target, 0o755)) })
		}, fs.ErrExist},
		"no exclusive rename": {func(t *testing.T, _ *Job) {
			replace(t, &rename, func(int, string, int, string) error { return unix.ENOTSUP })
		}, unix.ENOTSUP},
		"unknown file in the copy": {func(t *testing.T, j *Job) { must(t, write(j.entry()+"/data/dir/new", "")) }, nil},
		"unknown pipe in the copy": {func(t *testing.T, j *Job) { must(t, unix.Mkfifo(j.entry()+"/data/dir/new", 0o600)) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			_, err := Copy(t.Context(), j)
			must(t, err)
			c.prepare(t, &j)
			source, staged := snapshot(t, j.Source, true), snapshot(t, j.entry(), true)
			root := snapshot(t, j.Root, false)
			err = Publish(j)
			if err == nil || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
			equal(t, "original", source, snapshot(t, j.Source, true))
			equal(t, "staged copy", staged, snapshot(t, j.entry(), true))
			now := snapshot(t, j.Root, false)
			for path, was := range root {
				if !strings.HasPrefix(was, "4") && now[path] != was {
					t.Errorf("%q was %s and is %s", path, was, now[path])
				}
			}
		})
	}
}

// Something at the target must not pass for a copy that was never finished.
func TestPublish_Unfinished(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	ctx, cancel := context.WithCancel(t.Context())
	onStep(t, "copied", "a", cancel)
	if _, err := Copy(ctx, j); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	must(t, os.MkdirAll(filepath.Dir(j.Target), 0o755), os.CopyFS(j.Target, os.DirFS(j.Source)))
	if err := Publish(j); err == nil {
		t.Error("a part of a copy counts as published")
	}
	must(t, os.RemoveAll(j.entry()), os.Mkdir(j.entry(), 0o700))
	if err := Publish(j); err == nil {
		t.Error("a folder without a marker counts as published")
	}
}

func TestPublish_SingleFilesNeverReplace(t *testing.T) {
	j := newJob(t, plan.Files)
	j.small(t)
	must(t, os.Remove(j.Source+"/dir/hard"))
	_, err := Copy(t.Context(), j)
	must(t, err, os.MkdirAll(j.Target, 0o755), write(j.Target+"/Z", "taken"))
	if err := Publish(j); !errors.Is(err, fs.ErrExist) || exists(j.Target+"/a") {
		t.Errorf("a name was taken: %v", err)
	}
	must(t, os.Remove(j.Target+"/Z"))
	onStep(t, "publish", "z", func() { must(t, write(j.Target+"/z", "taken")) })
	if err := Publish(j); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a name was taken at the last moment: %v", err)
	}
	if got, err := os.ReadFile(j.Target + "/z"); err != nil || string(got) != "taken" || !exists(j.entry()+"/data/z") {
		t.Errorf("the target has %q, %v", got, err)
	}
	must(t, os.Remove(j.Target+"/z"), Publish(j))
}

func TestDiscard_Refuses(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, Job) error{
		"unknown file": func(_ *testing.T, j Job) error { return write(j.entry()+"/new", "") },
		"other file with the same name": func(_ *testing.T, j Job) error {
			return errors.Join(os.Rename(j.entry()+"/data/z", j.Root+"/away"), write(j.entry()+"/data/z", "mine"))
		},
		"other file after a deletion": func(_ *testing.T, j Job) error { // its number can be the same
			return errors.Join(os.Remove(j.entry()+"/data/z"), write(j.entry()+"/data/z", "mine"))
		},
		"other folder with the same name": func(_ *testing.T, j Job) error {
			return errors.Join(os.Rename(j.entry()+"/data/dir", j.Root+"/away"), os.Mkdir(j.entry()+"/data/dir", 0o755))
		},
		"other folder for the copy": func(_ *testing.T, j Job) error {
			return errors.Join(os.Rename(j.entry()+"/data", j.Root+"/away"), os.CopyFS(j.entry()+"/data", os.DirFS(j.Root+"/away")))
		},
		"text file with a ._ name":             func(_ *testing.T, j Job) error { return write(j.entry()+"/data/._z", "mine") },
		"file in which macOS keeps attributes": func(_ *testing.T, j Job) error { return write(j.entry()+"/data/._z", double) },
		"no line for a file": func(_ *testing.T, j Job) error {
			text, err := os.ReadFile(j.entry() + "/marker")
			lines := slices.DeleteFunc(strings.SplitAfter(string(text), "\n"), func(l string) bool {
				return strings.HasPrefix(l, "made ") && strings.HasSuffix(l, " \"z\"\n")
			})
			return errors.Join(err, write(j.entry()+"/marker", strings.Join(lines, "")))
		},
		"line for an unlisted file": func(_ *testing.T, j Job) error {
			text, err := os.ReadFile(j.entry() + "/marker")
			return errors.Join(err, write(j.entry()+"/marker", string(text)+"made 1 2 \"new\"\n"))
		},
		"unknown file in data":    func(_ *testing.T, j Job) error { return write(j.entry()+"/data/dir/new", "") },
		"unknown pipe":            func(_ *testing.T, j Job) error { return unix.Mkfifo(j.entry()+"/data/dir/new", 0o600) },
		"unknown pipe at the top": func(_ *testing.T, j Job) error { return unix.Mkfifo(j.entry()+"/new", 0o600) },
		"unknown kind in the marker": func(_ *testing.T, j Job) error {
			text, err := os.ReadFile(j.entry() + "/marker")
			return errors.Join(err, write(j.entry()+"/marker", string(text)+"pipe \"new\"\n"))
		},
		"other kind": func(_ *testing.T, j Job) error {
			return errors.Join(os.Remove(j.entry()+"/data/z"), os.Mkdir(j.entry()+"/data/z", 0o755))
		},
		"marker of another move": func(_ *testing.T, j Job) error {
			text, err := os.ReadFile(j.entry() + "/marker")
			return errors.Join(err, write(j.entry()+"/marker", strings.Replace(string(text), "MOVE1", "MOVE2", 1)))
		},
		"damaged marker": func(_ *testing.T, j Job) error { return write(j.entry()+"/marker", j.title()+"\n755\nfile \"a\n") },
		"damaged mode": func(_ *testing.T, j Job) error {
			text, err := os.ReadFile(j.entry() + "/marker")
			return errors.Join(err, write(j.entry()+"/marker", strings.Replace(string(text), "755", "7x5", 1)))
		},
		"empty marker": func(_ *testing.T, j Job) error { return write(j.entry()+"/marker", "") },
		"no marker":    func(_ *testing.T, j Job) error { return os.Remove(j.entry() + "/marker") },
		"marker is a pipe": func(_ *testing.T, j Job) error {
			return errors.Join(os.Remove(j.entry()+"/marker"), unix.Mkfifo(j.entry()+"/marker", 0o600))
		},
		"marker is a link": func(_ *testing.T, j Job) error {
			return errors.Join(os.Rename(j.entry()+"/marker", j.entry()+"2"), os.Symlink("../MOVE12", j.entry()+"/marker"))
		},
		// Following the link would remove the original.
		"data is a link to the original": func(_ *testing.T, j Job) error {
			return errors.Join(os.RemoveAll(j.entry()+"/data"), os.Symlink(j.Source, j.entry()+"/data"))
		},
		"a folder is a link to the original": func(_ *testing.T, j Job) error {
			return errors.Join(os.RemoveAll(j.entry()+"/data/dir"), os.Symlink(j.Source+"/dir", j.entry()+"/data/dir"))
		},
		"staging folder of the move is a link": func(_ *testing.T, j Job) error {
			return errors.Join(os.Rename(j.entry(), j.Root+"/elsewhere"), os.Symlink(j.Root+"/elsewhere", j.entry()))
		},
		"staging folder is a link": func(_ *testing.T, j Job) error {
			staging := filepath.Dir(j.entry())
			return errors.Join(os.Rename(staging, j.Root+"/elsewhere"), os.Symlink("elsewhere", staging))
		},
		"other volume": func(t *testing.T, _ Job) error {
			replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
				err := unix.Fstatat(dir, name, st, flags)
				if name == "dir" {
					st.Dev++
				}
				return err
			})
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			_, err := Copy(t.Context(), j)
			must(t, err, prepare(t, j))
			source, root := snapshot(t, j.Source, true), snapshot(t, j.Root, true)
			if err := Discard(j); err == nil {
				t.Error("Discard didn't refuse")
			}
			equal(t, "original", source, snapshot(t, j.Source, true))
			equal(t, "root", root, snapshot(t, j.Root, true))
		})
	}
}

// After an interruption at any point, what is left can still be matched and removed.
func TestDiscard_Interrupted(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	must(t, os.Chmod(j.Source+"/dir", 0o500), write(j.Root+"/other", "stays"))
	before := snapshot(t, j.Source, true)
	t.Cleanup(func() { hook = func(string, string) {} })
	for i := 1; ; i++ {
		_, err := Copy(t.Context(), j)
		must(t, err)
		steps := 0
		hook = func(_, path string) {
			if steps++; steps == i {
				if path != marker && !exists(j.entry()+"/marker") {
					t.Errorf("the marker was gone after %d items", i)
				}
				panic("interrupted")
			}
		}
		stopped := func() (stopped bool) {
			defer func() { stopped = recover() != nil }()
			must(t, Discard(j))
			return false
		}()
		hook = func(string, string) {}
		j.discarded(t)
		if !stopped {
			if i < 7 {
				t.Errorf("only %d steps", i)
			}
			break
		}
	}
	equal(t, "original", before, snapshot(t, j.Source, true))
	if !exists(j.Root + "/other") {
		t.Error("something else in the root is gone")
	}
}

// Something takes the place of an item of the copy while Discard works.
func TestDiscard_ReplacedMeanwhile(t *testing.T) {
	for name, c := range map[string]struct{ after, path string }{
		"marker":             {"partial/a", "marker"},
		"folder":             {"partial/dir/b", "partial/dir"},
		"folder of the copy": {"partial/z", "partial"},
		"folder of the move": {"partial/z", ""},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			must(t, write(j.Source+"/a", "a"), os.Mkdir(j.Source+"/dir", 0o755), write(j.Source+"/dir/b", "b"), write(j.Source+"/z", "z"))
			_, err := Copy(t.Context(), j)
			must(t, err)
			path := filepath.Join(j.entry(), c.path)
			onStep(t, "removed", c.after, func() {
				must(t, os.Rename(path, j.Root+"/away"))
				if name == "marker" {
					must(t, write(path, "mine"))
				} else {
					must(t, os.Mkdir(path, 0o755))
				}
			})
			if err := Discard(j); err == nil {
				t.Error("Discard returned nil")
			}
			if !exists(path) {
				t.Error("Discard removed the replacement")
			}
		})
	}
}

// Folders that are open stay open when one above them moves, also to somewhere outside the destination.
func TestDiscard_MovedMeanwhile(t *testing.T) {
	for name, path := range map[string]string{"root": "", "staging folder": stagingName, "folder of the move": stagingName + "/MOVE1",
		"copy": stagingName + "/MOVE1/partial", "folder": stagingName + "/MOVE1/partial/dir"} {
		for _, link := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/link %v", name, link), func(t *testing.T) {
				j := newJob(t, plan.Folder)
				must(t, os.Mkdir(j.Source+"/dir", 0o755), write(j.Source+"/dir/a", "a"), write(j.Source+"/dir/b", "b"), write(j.Source+"/z", "z"))
				_, err := Copy(t.Context(), j)
				must(t, err)
				from, away := filepath.Join(j.Root, path), filepath.Dir(j.Root)+"/away"
				var before map[string]string
				onStep(t, "removed", "partial/dir/a", func() {
					must(t, os.Rename(from, away))
					if link {
						must(t, os.Symlink(away, from))
					}
					before = snapshot(t, away, true)
				})
				if err := Discard(j); err == nil {
					t.Error("Discard returned nil")
				}
				equal(t, "what was moved away", before, snapshot(t, away, true))
				if link {
					must(t, os.Remove(from))
				}
				must(t, os.Rename(away, from))
				j.discarded(t)
			})
		}
	}
}

// The folder moves when only the marker or nothing is left in it.
func TestDiscard_MovedAtTheEnd(t *testing.T) {
	for after, left := range map[string]string{"partial": "/MOVE1/marker", "marker": "/MOVE1"} {
		t.Run(after, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			must(t, write(j.Source+"/a", "a"))
			_, err := Copy(t.Context(), j)
			must(t, err)
			away := filepath.Dir(j.Root) + "/away"
			onStep(t, "removed", after, func() { must(t, os.Rename(j.Root+"/"+stagingName, away)) })
			if err := Discard(j); err == nil || !exists(away+left) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestPublish_StagingMoved(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		away := filepath.Dir(j.Root) + "/away"
		onStep(t, "publish", map[plan.Kind]string{plan.Folder: "source", plan.Files: "z"}[j.Kind], func() {
			must(t, os.Rename(j.Root+"/"+stagingName, away))
		})
		if err := Publish(j); err == nil || !exists(away+"/MOVE1/data/z") {
			t.Errorf("err = %v", err)
		}
		must(t, os.Rename(away, j.Root+"/"+stagingName), Publish(j), Discard(j))
	})
}

// The published folder must be exactly the copy. Later it can be in use.
func TestPublish_ExtraFile(t *testing.T) {
	for _, step := range []string{"publish", "published"} {
		for _, dir := range []string{"", "/dir"} {
			t.Run(step+dir, func(t *testing.T) {
				j := newJob(t, plan.Folder)
				j.small(t)
				_, err := Copy(t.Context(), j)
				must(t, err)
				extra := map[string]string{"publish": j.entry() + "/data", "published": j.Target}[step] + dir + "/extra"
				onStep(t, step, "source", func() { must(t, write(extra, "foreign")) })
				if err := Publish(j); err == nil || !strings.Contains(err.Error(), "extra") {
					t.Errorf("err = %v", err)
				}
				if text, err := os.ReadFile(extra); err != nil || string(text) != "foreign" || exists(j.Target) != (step == "published") {
					t.Errorf("the other file has %q (%v), target: %v", text, err, exists(j.Target))
				}
				if step == "publish" {
					must(t, os.Remove(extra))
				}
				must(t, Publish(j), Discard(j))
			})
		}
	}
}

// The name of the marker leads to something else while Copy adds lines to it.
func TestCopy_MarkerReplaced(t *testing.T) {
	for _, original := range []bool{true, false} {
		t.Run(fmt.Sprintf("with the original %v", original), func(t *testing.T) {
			j := newJob(t, plan.Folder)
			other := j.Source + "/z"
			must(t, write(j.Source+"/a", "a"), write(other, "z"))
			if !original {
				other = j.Root + "/other"
				must(t, write(other, "unrelated"))
			}
			before, err := os.ReadFile(other)
			must(t, err)
			replace(t, &rename, func(from int, name string, to int, newName string) error {
				err := strictRename(from, name, to, newName)
				if newName == marker {
					must(t, os.Rename(j.entry()+"/marker", j.Root+"/away"), os.Link(other, j.entry()+"/marker"))
				}
				return err
			})
			if _, err := Copy(t.Context(), j); err == nil {
				t.Error("Copy returned nil")
			}
			if after, err := os.ReadFile(other); err != nil || string(after) != string(before) {
				t.Errorf("%q became %q (%v)", before, after, err)
			}
			if err := Discard(j); err == nil || !exists(j.entry()+"/marker") {
				t.Errorf("Discard: %v", err)
			}
		})
	}
}

// Copy must not call it a success if the staging folder can't be found later.
func TestCopy_StagingMoved(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	onStep(t, "compared", "", func() { must(t, os.Rename(j.Root+"/"+stagingName, j.Root+"/away")) })
	if _, err := Copy(t.Context(), j); err == nil {
		t.Error("Copy returned nil")
	}
}

// A hard link to a replaced copy would change a file of someone else.
func TestCopy_HardLinkToReplaced(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	other := j.Root + "/other"
	must(t, write(other, "first"))
	onStep(t, "copied", "dir/b", func() {
		must(t, os.Rename(j.entry()+"/partial/a", j.Root+"/away"), os.Link(other, j.entry()+"/partial/a"))
	})
	var st unix.Stat_t
	if _, err := Copy(t.Context(), j); err == nil || !strings.Contains(err.Error(), "was replaced") {
		t.Errorf("err = %v", err)
	}
	if must(t, unix.Lstat(other, &st)); st.Nlink != 2 {
		t.Errorf("the other file has %d names", st.Nlink)
	}
}

func TestCopyAndPublish_LongestName(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		must(t, Discard(j), write(j.Source+"/"+strings.Repeat("n", 255), "x"))
		_, err := Copy(t.Context(), j)
		must(t, err, Publish(j), Discard(j))
	})
}

// A stop before the marker is complete leaves nothing of value.
func TestDiscard_WithoutMarker(t *testing.T) {
	j := newJob(t, plan.Folder)
	for _, text := range []string{"", "diskmap mo", j.title() + "\n755\nfile"} {
		must(t, os.MkdirAll(j.entry()+"/partial", 0o700), write(j.entry()+"/marker.new", text))
		j.discarded(t)
	}
	must(t, os.MkdirAll(j.entry()+"/partial", 0o700), write(j.entry()+"/partial/a", ""))
	if err := Discard(j); err == nil || !exists(j.entry()+"/partial/a") {
		t.Errorf("Discard of data without a marker: %v", err)
	}
	must(t, os.Remove(j.entry()+"/partial/a"), write(j.entry()+"/marker.new", "mine"))
	if err := Discard(j); err == nil || !exists(j.entry()+"/marker.new") {
		t.Errorf("Discard of another file called marker.new: %v", err)
	}
}

// A stop can cut off the last line of the marker, and then the file it was about is unknown.
func TestDiscard_LineCutOff(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	_, err := Copy(t.Context(), j)
	text, readErr := os.ReadFile(j.entry() + "/marker")
	must(t, err, readErr, write(j.entry()+"/marker", string(text[:len(text)-3])))
	if err := Discard(j); err == nil || !strings.Contains(err.Error(), "\"data/z\"") || !exists(j.entry()+"/data/a") {
		t.Errorf("err = %v", err)
	}
	must(t, os.Remove(j.entry()+"/data/z"))
	j.discarded(t)
}

func TestDiscard_AsksFirst(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	_, err := Copy(t.Context(), j)
	must(t, err)
	before := snapshot(t, j.Root, true)
	calls := 0
	refuse := errors.New("refused")
	j.Discarding = func() error { calls++; return refuse }
	if err := Discard(j); !errors.Is(err, refuse) || calls != 1 {
		t.Errorf("err = %v after %d calls", err, calls)
	}
	equal(t, "destination", before, snapshot(t, j.Root, true))

	must(t, write(j.entry()+"/mine", ""))
	if err := Discard(j); err == nil || calls != 1 {
		t.Errorf("err = %v, asked %d times about a folder that it can't remove", err, calls)
	}
	must(t, os.Remove(j.entry()+"/mine"))
	j.Discarding = func() error { calls++; return nil }
	j.discarded(t) // which discards twice, the second time without a staging folder
	if calls != 3 {
		t.Errorf("asked %d times", calls)
	}
}

func TestInspect(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		// is checks where everything is, except for the paths in but.
		is := func(what string, at Place, but map[string]Place) {
			t.Helper()
			before := snapshot(t, j.Root, true)
			old := flushOne
			flushOne = func(*os.File, bool) error { return errors.New("Inspect only reads") }
			where, err := Inspect(j)
			flushOne = old
			must(t, err)
			equal(t, what, before, snapshot(t, j.Root, true))
			paths := []string{"a", "z"} // a files entry has neither links nor folders
			if j.Kind == plan.Folder {
				paths = append(paths, ".", "dir", "dir/b", "link")
			}
			for _, path := range paths {
				want, other := but[path]
				if !other {
					want = at
				}
				if where[path] != want {
					t.Errorf("%s: %q is at %d, want %d", what, path, where[path], want)
				}
			}
		}
		refuses := func(what, want string) {
			t.Helper()
			if where, err := Inspect(j); !errors.As(err, new(Changed)) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, %v", what, where, err)
			}
		}
		away := j.Root + "/away"
		z := j.entry() + "/data/z"
		must(t, os.Chmod(j.entry()+"/data", 0))
		_, err := Inspect(j)
		must(t, os.Chmod(j.entry()+"/data", 0o700))
		if !errors.Is(err, fs.ErrPermission) || errors.As(err, new(Changed)) {
			t.Errorf("not readable: %v", err)
		}
		gone := j
		gone.Ino++
		if _, err := Inspect(gone); err == nil || errors.As(err, new(Changed)) {
			t.Errorf("another drive: %v", err)
		}
		is("nothing published", Staged, nil)
		must(t, os.Symlink("elsewhere", j.Root+"/archive"))
		is("something else on the way", Staged, nil)
		must(t, os.Rename(z, away))
		if j.Kind == plan.Files {
			refuses("a part gone, and a link on the way", "the way to")
		} else { // a folder is published as one, so what is gone from it isn't at the target
			is("a part gone, and a link on the way", Staged, map[string]Place{"z": Nowhere})
		}
		must(t, os.Remove(j.Root+"/archive"))
		is("a staged file gone", Staged, map[string]Place{"z": Nowhere})
		must(t, write(z, "last"))
		refuses("a staged file replaced", "\"data/z\"")
		must(t, os.Rename(away, z), write(j.entry()+"/mine", ""))
		refuses("an unknown file", "\"mine\"")
		must(t, os.Remove(j.entry()+"/mine"), os.Rename(j.entry()+"/data", j.entry()+"/partial"))
		refuses("a copy that is being discarded", "not complete")
		must(t, os.Rename(j.entry()+"/partial", j.entry()+"/data"))
		if j.Kind == plan.Files {
			must(t, os.MkdirAll(j.Target, 0o755), os.Rename(j.entry()+"/data/a", j.Target+"/a"))
			is("a part published", Staged, map[string]Place{"a": Published})
		}
		must(t, Publish(j))
		is("published", Published, nil)
		must(t, os.Rename(j.Target+"/z", away), write(j.Target+"/z", "last"))
		is("a published file replaced", Published, map[string]Place{"z": Nowhere})
		must(t, os.RemoveAll(away), os.Rename(j.Target, away), os.CopyFS(j.Target, os.DirFS(away)))
		is("the target is a copy", Nowhere, nil)
		must(t, os.RemoveAll(j.Target))
		is("no target", Nowhere, nil)
	})
}

// Without its drive, the root is an empty folder with another identity.
func TestJob_Refuses(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, j *Job){
		"other root": func(t *testing.T, j *Job) {
			must(t, os.Rename(j.Root, j.Root+" away"), os.Mkdir(j.Root, 0o755), os.CopyFS(j.Root, os.DirFS(j.Root+" away")))
		},
		"root is a link": func(t *testing.T, j *Job) {
			must(t, os.Rename(j.Root, j.Root+" away"), os.Symlink(j.Root+" away", j.Root))
		},
		"root is missing":        func(t *testing.T, j *Job) { must(t, os.Rename(j.Root, j.Root+" away")) },
		"other device":           func(_ *testing.T, j *Job) { j.Dev++ },
		"no identity":            func(_ *testing.T, j *Job) { j.Dev, j.Ino = 0, 0 },
		"no ID":                  func(_ *testing.T, j *Job) { j.ID = "" },
		"path as ID":             func(_ *testing.T, j *Job) { j.ID = "../x" },
		"no kind":                func(_ *testing.T, j *Job) { j.Kind = "" },
		"relative source":        func(_ *testing.T, j *Job) { j.Source = "source" },
		"target outside":         func(_ *testing.T, j *Job) { j.Target = filepath.Dir(j.Root) + "/x" },
		"target with dots":       func(_ *testing.T, j *Job) { j.Target = j.Root + "/../x" },
		"target is the root":     func(_ *testing.T, j *Job) { j.Target = j.Root },
		"target in staging":      func(_ *testing.T, j *Job) { j.Target = j.Root + "/.Diskmap-Staging/x" },
		"target with a null":     func(_ *testing.T, j *Job) { j.Target += "\x00" },
		"empty path of the root": func(_ *testing.T, j *Job) { j.Root = "" },
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			_, err := Copy(t.Context(), j)
			must(t, err)
			base := filepath.Dir(j.Source)
			change(t, &j)
			before := snapshot(t, base, true)
			other := j
			if j.ID == "MOVE1" {
				other.ID = "MOVE2"
			}
			if _, err := Copy(t.Context(), other); err == nil {
				t.Error("Copy didn't refuse")
			}
			if Publish(j) == nil {
				t.Error("Publish didn't refuse")
			}
			if Discard(j) == nil {
				t.Error("Discard didn't refuse")
			}
			equal(t, "everything", before, snapshot(t, base, true))
		})
	}
}

// both runs a test for each kind, with a copy of a and z, and for a folder also dir/b, that wasn't published.
func both(t *testing.T, do func(t *testing.T, j Job)) {
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		t.Run(string(kind), func(t *testing.T) {
			j := newJob(t, kind)
			j.small(t)
			must(t, os.Remove(j.Source+"/dir/hard"))
			_, err := Copy(t.Context(), j)
			must(t, err)
			do(t, j)
		})
	}
}

// Whatever Discard has left must never pass for a published copy.
func TestPublish_AfterPartOfDiscard(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		must(t, os.MkdirAll(j.Target, 0o755), write(j.Target+"/other", "from someone else"))
		for _, path := range []string{"partial/a", "partial"} {
			hook = func(step, p string) {
				if step == "removed" && p == path {
					panic("interrupted")
				}
			}
			func() {
				defer func() {
					hook = func(string, string) {}
					if recover() == nil {
						t.Fatalf("Discard never removed %s", path)
					}
				}()
				must(t, Discard(j))
			}()
			if err := Publish(j); err == nil {
				t.Errorf("Publish returned nil after %s was removed", path)
			}
			if exists(j.Target + "/z") {
				t.Errorf("a part was published after %s was removed", path)
			}
		}
		j.discarded(t)
	})
}

func TestPublish_Incomplete(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		must(t, os.Rename(j.entry()+"/data/z", j.Root+"/z"))
		if err := Publish(j); err == nil || !strings.Contains(err.Error(), "\"z\" is missing") || exists(j.Target+"/a") {
			t.Errorf("without z: %v", err)
		}
		must(t, os.Rename(j.Root+"/z", j.entry()+"/data/z"), Publish(j))
		away := j.Root + "/away"
		z := func() error { return os.Rename(j.Target+"/z", away) }
		for name, c := range map[string]struct {
			change func() error
			back   string
		}{
			"z is a folder now":     {func() error { return errors.Join(z(), os.Mkdir(j.Target+"/z", 0o755)) }, j.Target + "/z"},
			"z is another file now": {func() error { return errors.Join(z(), write(j.Target+"/z", "last")) }, j.Target + "/z"},
			"z is gone":             {z, j.Target + "/z"},
			"the target is empty":   {func() error { return errors.Join(os.Rename(j.Target, away), os.Mkdir(j.Target, 0o755)) }, j.Target},
			"the target is a copy":  {func() error { return errors.Join(os.Rename(j.Target, away), os.CopyFS(j.Target, os.DirFS(away))) }, j.Target},
			"no target":             {func() error { return os.Rename(j.Target, away) }, j.Target},
		} {
			must(t, c.change())
			before := snapshot(t, j.Root, true)
			if err := Publish(j); err == nil {
				t.Errorf("Publish returned nil, but %s", name)
			}
			equal(t, name, before, snapshot(t, j.Root, true))
			must(t, os.RemoveAll(c.back), os.Rename(away, c.back), Publish(j))
		}
	})
}

// Another folder at the target must keep its permissions, also if it has the same names.
func TestPublish_OtherFolderAtTheTarget(t *testing.T) {
	j := newJob(t, plan.Folder)
	must(t, write(j.Source+"/a", "a"), os.Chmod(j.Source, 0o555))
	_, err := Copy(t.Context(), j)
	must(t, err, Publish(j), os.Chmod(j.Target, 0o755), os.Rename(j.Target, j.Root+"/away"), os.Mkdir(j.Target, 0o755), write(j.Target+"/a", "b"))
	before := snapshot(t, j.Target, true)
	if err := Publish(j); err == nil {
		t.Error("Publish returned nil")
	}
	equal(t, "other folder", before, snapshot(t, j.Target, true))
}

// The first call must notice what is gone, like a retry does.
func TestPublish_FileVanishes(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		last := map[plan.Kind]string{plan.Folder: "source", plan.Files: "z"}[j.Kind]
		for step, path := range map[string]string{"publish": j.entry() + "/data/z", "published": j.Target + "/z"} {
			onStep(t, step, last, func() { must(t, os.Rename(path, j.Root+"/away")) })
			if err := Publish(j); err == nil {
				t.Errorf("Publish returned nil without z, gone at %s", step)
			}
			hook = func(string, string) {}
			to := j.Target + "/z"
			if step == "publish" {
				to = path
			}
			must(t, os.Rename(j.Root+"/away", to), Publish(j), Discard(j), os.RemoveAll(j.Target))
			_, err := Copy(t.Context(), j)
			must(t, err)
		}
	})
}

// A file that takes the place of a staged one must not get to the target.
func TestPublish_StagedReplaced(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		path := j.entry() + "/data" // the folder or the last file
		if j.Kind == plan.Files {
			path += "/z"
		}
		onStep(t, "publish", map[plan.Kind]string{plan.Folder: "source", plan.Files: "z"}[j.Kind], func() {
			must(t, os.Rename(path, j.Root+"/away"))
			if j.Kind == plan.Files {
				must(t, write(path, "mine"))
			} else {
				must(t, os.Mkdir(path, 0o755))
			}
		})
		if err := Publish(j); err == nil || !exists(path) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestPublish_TargetSwapped(t *testing.T) {
	j := newJob(t, plan.Folder)
	must(t, write(j.Source+"/a", "a"), os.Chmod(j.Source, 0o555))
	_, err := Copy(t.Context(), j)
	must(t, err)
	onStep(t, "published", "", func() { must(t, os.Rename(j.Target, j.Root+"/away"), os.Mkdir(j.Target, 0o755)) })
	if err := Publish(j); err == nil {
		t.Error("Publish returned nil")
	}
	if st, err := os.Stat(j.Target); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("the other folder has the mode %v now (%v)", st.Mode(), err)
	}
	must(t, os.Remove(j.Target), os.Rename(j.Root+"/away", j.Target), Publish(j))
}

// A folder on the way takes along what is published into it.
func TestPublish_WayMoves(t *testing.T) {
	for _, step := range []string{"publish", "published"} {
		t.Run(step, func(t *testing.T) {
			both(t, func(t *testing.T, j Job) {
				archive, away := j.Root+"/archive", j.Root+" away"
				source := snapshot(t, j.Source, true)
				path := "" // the first file, or the last one
				if step == "published" {
					path = map[plan.Kind]string{plan.Folder: "source", plan.Files: "z"}[j.Kind]
				}
				onStep(t, step, path, func() { must(t, os.Rename(archive, away)) })
				if err := Publish(j); err == nil || exists(j.Target) {
					t.Errorf("err = %v", err)
				}
				if step == "publish" && !exists(j.entry()+"/data/a") {
					t.Error("it was published although the way had changed")
				}
				if err := Publish(j); err == nil && step == "published" {
					t.Error("the second try returned nil without the folder")
				} else if err == nil {
					must(t, os.RemoveAll(archive))
					return // it made the folders again
				}
				must(t, os.RemoveAll(archive), os.Rename(away, archive), Publish(j))
				equal(t, "original", source, snapshot(t, j.Source, true))
			})
		})
	}
}

// Owner, permissions and times must go to the copy, and not to what has its name by then.
func TestCopy_OutputSwapped(t *testing.T) {
	for _, step := range []string{"opened", "read"} {
		t.Run(step, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			at := time.Unix(1200000000, 0)
			must(t, os.Chtimes(j.Source+"/dir/b", at, at), os.Chmod(j.Source+"/z", 0o600))
			z := j.entry() + "/partial/z"
			onStep(t, step, "z", func() { must(t, os.Rename(z, j.Root+"/away"), os.Link(j.Source+"/dir/b", z)) })
			if _, err := Copy(t.Context(), j); err == nil {
				t.Error("Copy returned nil")
			}
			if st, err := os.Stat(j.Source + "/dir/b"); err != nil || !st.ModTime().Equal(at) || st.Mode().Perm() != 0o644 {
				t.Errorf("the original has the time %v and mode %v now (%v)", st.ModTime(), st.Mode(), err)
			}
			if err := Discard(j); err == nil || !exists(z) {
				t.Errorf("Discard took the link for the copy: %v", err)
			}
		})
	}
}

// Something changes the copy after it was read back.
func TestCopy_ChangesAfterReading(t *testing.T) {
	swap := func(j Job) error {
		p := j.entry() + "/partial"
		return errors.Join(os.Rename(p, j.Root+"/away"), os.CopyFS(p, os.DirFS(j.Root+"/away")))
	}
	for name, c := range map[string]struct {
		step, path string
		do         func(j Job) error
	}{
		"earlier file":            {"reread", "z", func(j Job) error { return write(j.entry()+"/partial/dir/b", "SECOND") }},
		"earlier file at the end": {"checked", "", func(j Job) error { return write(j.entry()+"/partial/dir/b", "SECOND") }},
		"new file":                {"checked", "", func(j Job) error { return write(j.entry()+"/partial/dir/new", "") }},
		"other folder":            {"checked", "", swap},
		"other folder later":      {"compared", "", swap},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, plan.Folder)
			j.small(t)
			onStep(t, c.step, c.path, func() { must(t, c.do(j)) })
			if files, err := Copy(t.Context(), j); err == nil || files != nil {
				t.Errorf("Copy returned %d files and %v", len(files), err)
			}
			if err := Publish(j); err == nil || exists(j.Target) {
				t.Errorf("it was published: %v", err)
			}
			if c.step == "checked" && exists(j.entry()+"/data") {
				t.Error("it was renamed although it had changed")
			}
		})
	}
}

// Discard must not touch a folder that takes the place of one of its own while it works.
func TestDiscard_FolderSwapped(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	_, err := Copy(t.Context(), j)
	must(t, err)
	calls, dir := 0, j.entry()+"/partial/dir"
	replace(t, &fstatat, func(at int, name string, st *unix.Stat_t, flags int) error {
		err := unix.Fstatat(at, name, st, flags)
		if name == "dir" {
			if calls++; calls == 2 { // the first is only the check
				must(t, os.Rename(dir, j.Root+"/away"), os.Mkdir(dir, 0o755))
			}
		}
		return err
	})
	if err := Discard(j); err == nil {
		t.Error("Discard returned nil")
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("the other folder has the mode %v now (%v)", st.Mode(), err)
	}
}

func TestDiscard_AfterPartOfPublish(t *testing.T) {
	j := newJob(t, plan.Files)
	j.small(t)
	must(t, os.Remove(j.Source+"/dir/hard"))
	_, err := Copy(t.Context(), j)
	must(t, err)
	calls := 0
	replace(t, &rename, func(from int, name string, to int, newName string) error {
		if calls++; calls == 2 {
			return unix.EIO
		}
		return strictRename(from, name, to, newName)
	})
	if err := Publish(j); !errors.Is(err, unix.EIO) {
		t.Fatal(err)
	}
	before := snapshot(t, j.Root, true)
	if err := Discard(j); err == nil || !strings.Contains(err.Error(), "already at the target") {
		t.Errorf("err = %v", err)
	}
	equal(t, "root", before, snapshot(t, j.Root, true))
	func() { // it is stopped before it removes the empty folder
		hook = func(step, path string) {
			if step == "published" && path == "z" {
				panic("interrupted")
			}
		}
		defer func() {
			hook = func(string, string) {}
			if recover() == nil {
				t.Fatal("it was not interrupted")
			}
		}()
		must(t, Publish(j))
	}()
	if err := Discard(j); err == nil {
		t.Error("Discard didn't refuse although Publish wasn't through")
	}
	must(t, Publish(j))
	j.discarded(t)
	if !exists(j.Target+"/a") || !exists(j.Target+"/z") {
		t.Error("Discard removed published files")
	}
}

func TestDiscard_TargetUnknown(t *testing.T) {
	j := newJob(t, plan.Files)
	j.small(t)
	must(t, os.Remove(j.Source+"/dir/hard"))
	_, err := Copy(t.Context(), j)
	must(t, err, os.Remove(j.entry()+"/data/z"), os.Symlink("elsewhere", j.Root+"/archive"))
	if err := Discard(j); err == nil || !exists(j.entry()+"/data/a") {
		t.Errorf("Discard can't know if z was published: %v", err)
	}
	must(t, os.Remove(j.Root+"/archive"), os.MkdirAll(j.Target, 0o755))
	refuse := errors.New("refused")
	j.Discarding = func() error { return refuse }
	old := flushOne
	flushOne = func(*os.File, bool) error { return errors.New("nothing is flushed before it asks") }
	err = Discard(j)
	flushOne = old
	if !errors.Is(err, refuse) {
		t.Errorf("err = %v", err)
	}
	j.Discarding = nil
	j.discarded(t)
}

// This only lists. A copy of such sizes must never be tried in a test.
func TestList_HugeSizes(t *testing.T) {
	j := newJob(t, plan.Folder)
	must(t, write(j.Source+"/a", ""), write(j.Source+"/b", ""), write(j.Source+"/c", ""))
	replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
		err := unix.Fstatat(dir, name, st, flags)
		st.Size = 1 << 62
		return err
	})
	dir, l, err := j.list(t.Context())
	must(t, err, dir.Close())
	if l.need != 1<<63-1 || j.room(l.need) == nil {
		t.Errorf("the files need %d bytes", l.need)
	}
}

// The process can be killed between the rename and the change of the permissions.
func TestPublish_ReadOnlyAfterInterruption(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	must(t, os.Chmod(j.Source, 0o555))
	before := snapshot(t, j.Source, false)
	_, err := Copy(t.Context(), j)
	must(t, err)
	func() {
		replace(t, &rename, func(from int, name string, to int, newName string) error {
			return errors.Join(strictRename(from, name, to, newName), unix.EIO)
		})
		if err := Publish(j); !errors.Is(err, unix.EIO) || !exists(j.Target) {
			t.Fatal(err)
		}
	}()
	must(t, Publish(j))
	equal(t, "published copy", before, snapshot(t, j.Target, false))
	must(t, os.Chmod(j.Target, 0o700), Publish(j))
	if st, err := os.Stat(j.Target); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("Publish changed other permissions than its own: %v, %v", st.Mode(), err)
	}
}

// trace logs each step, rename and flush. "drive" is a flush of the whole drive, and @ the staging folder.
func (j Job) trace(t *testing.T) func(do error) string {
	t.Helper()
	var log []string
	hook = func(step, path string) {
		if step != "read" && step != "reread" {
			log = append(log, strings.TrimSpace(step+" "+path))
		}
	}
	t.Cleanup(func() { hook = func(string, string) {} })
	replace(t, &rename, func(from int, name string, to int, newName string) error {
		log = append(log, "rename "+name+" "+newName)
		return strictRename(from, name, to, newName)
	})
	real := flushOne
	replace(t, &flushOne, func(f *os.File, drive bool) error {
		st, err := fstat(f)
		must(t, err)
		where := ""
		must(t, filepath.WalkDir(j.Root, func(path string, _ fs.DirEntry, err error) error {
			var here unix.Stat_t
			if err := errors.Join(err, unix.Lstat(path, &here)); err != nil {
				return err
			}
			if where == "" && idOf(&here) == idOf(&st) {
				where, _ = filepath.Rel(j.Root, path)
			}
			return nil
		}))
		where = strings.Replace(where, stagingName+"/"+j.ID, "@", 1)
		log = append(log, map[bool]string{true: "drive ", false: "flush "}[drive]+where)
		return real(f, drive)
	})
	return func(err error) string {
		must(t, err)
		text := strings.Join(log, "\n")
		log = nil
		return text
	}
}

func inOrder(t *testing.T, what, got string, want ...string) {
	t.Helper()
	if want := strings.Join(want, "\n"); got != want {
		t.Errorf("%s:\n%s\n\nwant:\n%s", what, got, want)
	}
}

func TestFlushes_Folder(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	log := j.trace(t)
	_, err := Copy(t.Context(), j)
	inOrder(t, "Copy", log(err),
		"listed", "flush @/marker.new", "rename marker.new marker", "flush @", "flush .diskmap-staging", "drive .",
		"opened a", "flush @/partial/a", "copied a",
		"opened dir/b", "flush @/partial/dir/b", "copied dir/b", "copied dir/hard", "flush @/partial/dir", "copied dir",
		"copied link", "opened z", "flush @/partial/z", "copied z",
		"flush @/partial", "flush @/marker", "flush @/partial", "drive @", "flushed", "checked", "compared", "rename partial data", "flush @/data", "drive @")
	inOrder(t, "Publish", log(Publish(j)),
		"flush .", "flush archive", "publish source", "rename data source", "published source", "flush archive/old/source", "flush @", "drive archive/old")
	inOrder(t, "second Publish", log(Publish(j)),
		"flush .", "flush archive", "flush archive/old/source", "flush @", "drive archive/old")
	inOrder(t, "Discard", log(Discard(j)), "drive @", "removed marker", "drive .diskmap-staging")
}

func TestFlushes_SingleFiles(t *testing.T) {
	j := newJob(t, plan.Files)
	must(t, write(j.Source+"/a", "a"), write(j.Source+"/b", "b"))
	log := j.trace(t)
	_, err := Copy(t.Context(), j)
	inOrder(t, "Copy", log(err),
		"listed", "flush @/marker.new", "rename marker.new marker", "flush @", "flush .diskmap-staging", "drive .",
		"opened a", "flush @/partial/a", "copied a", "opened b", "flush @/partial/b", "copied b",
		"flush @/marker", "flush @/partial", "drive @", "flushed", "checked", "compared", "rename partial data", "flush @/data", "drive @")
	inOrder(t, "Discard", log(Discard(j)),
		"rename data partial", "drive @", "removed partial/a", "removed partial/b", "removed partial", "drive @", "removed marker", "drive .diskmap-staging")
	_, err = Copy(t.Context(), j)
	_ = log(err)
	inOrder(t, "Publish", log(Publish(j)),
		"flush .", "flush archive", "flush archive/old", "publish a", "rename a a", "published a", "publish b", "rename b b", "published b",
		"flush @/data", "drive archive/old/source", "drive @")
	inOrder(t, "second Publish", log(Publish(j)),
		"flush .", "flush archive", "flush archive/old", "drive archive/old/source")
}

// Each flush that fails must stop the operation, which can then be repeated or discarded.
func TestFlushes_Fail(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		must(t, Discard(j))
		at := 0
		real := flushOne
		replace(t, &flushOne, func(f *os.File, drive bool) error {
			if at--; at == 0 {
				return unix.EIO
			}
			return real(f, drive)
		})
		for name, do := range map[string]func() error{
			"Copy":    func() error { _, err := Copy(t.Context(), j); return err },
			"Publish": func() error { return Publish(j) },
			"Discard": func() error { return Discard(j) },
		} {
			for i := 1; ; i++ {
				at = 0
				must(t, os.RemoveAll(j.Target), os.RemoveAll(j.entry()))
				if name != "Copy" {
					_, err := Copy(t.Context(), j)
					must(t, err)
				}
				at = i
				err := do()
				if at > 0 { // it has fewer flushes
					must(t, err)
					break
				}
				if !errors.Is(err, unix.EIO) {
					t.Errorf("%s with flush %d failing: %v", name, i, err)
				}
				if name == "Publish" {
					must(t, Publish(j))
				}
				must(t, Discard(j))
			}
		}
	})
}

func TestPublish_NewFoldersArePrivate(t *testing.T) {
	both(t, func(t *testing.T, j Job) {
		must(t, os.Mkdir(j.Root+"/archive", 0o755), Publish(j))
		made := []string{j.Root + "/archive/old"}
		if j.Kind == plan.Files {
			made = append(made, j.Target)
		}
		for path, want := range map[string]fs.FileMode{j.Root + "/archive": 0o755, made[0]: 0o700, made[len(made)-1]: 0o700} {
			if st, err := os.Lstat(path); err != nil || st.Mode().Perm() != want {
				t.Errorf("%s: %v, %v, want %o", path, st.Mode(), err, want)
			}
		}
	})
}
