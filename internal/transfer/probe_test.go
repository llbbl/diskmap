package transfer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
)

func unsupported(int, string, int, string) error { return unix.ENOTSUP }

// probeJob returns a job without an ID, with a file and an older test folder in the staging folder.
func probeJob(t *testing.T) Job {
	t.Helper()
	j := newJob(t, plan.Folder)
	j.ID = ""
	s := StagingIn(j.Root)
	must(t, os.Mkdir(s, 0o700), write(s+"/theirs", "x"), os.Mkdir(s+"/probe-old", 0o700), write(s+"/probe-old/empty", ""))
	return j
}

// rest is everything at the destination but the staging folder itself, whose times change.
func rest(t *testing.T, j Job) map[string]string {
	t.Helper()
	found := snapshot(t, j.Root, true)
	delete(found, stagingName)
	return found
}

// emptied removes the files in a folder.
func emptied(dir int, name string) error {
	f, err := openAt(dir, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer shut(f)
	found, err := names(f)
	for _, name := range found {
		err = errors.Join(err, unix.Unlinkat(fd(f), name, 0))
	}
	return err
}

func isFolder(dir int, name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && kindOf(&st) == unix.S_IFDIR
}

// isOpen reports whether this process has the item open.
func isOpen(dir int, name string) bool {
	var want, st unix.Stat_t
	if unix.Fstatat(dir, name, &want, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return false
	}
	for n := range 256 {
		if unix.Fstat(n, &st) == nil && idOf(&st) == idOf(&want) {
			return true
		}
	}
	return false
}

// create makes a new file with some content.
func create(dir int, name, content string) error {
	f, err := openAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Close())
}

func TestProbe_Limits(t *testing.T) {
	noLinks := func(int, string, int, string, int) error { return unix.ENOTSUP }
	copies := func(_ int, _ string, to int, newName string, _ int) error { return create(to, newName, "") }
	for name, c := range map[string]struct {
		rename  bool // whether the exclusive one works
		linkat  func(int, string, int, string, int) error
		want    Limits
		renames int
	}{
		"everything works":    {true, unix.Linkat, Limits{}, 0},
		"no hard links":       {true, noLinks, Limits{NoHardLinks: true}, 0},
		"a link is a copy":    {true, copies, Limits{NoHardLinks: true}, 0},
		"no exclusive rename": {false, unix.Linkat, Limits{NoExclusiveRename: true}, 4},
		"neither of the two":  {false, noLinks, Limits{NoExclusiveRename: true, NoHardLinks: true}, 4},
	} {
		t.Run(name, func(t *testing.T) {
			j := probeJob(t)
			if !c.rename {
				replace(t, &rename, unsupported)
			}
			replace(t, &linkat, c.linkat)
			renames, flushes := 0, 0
			replace(t, &renameOver, func(from int, name string, to int, newName string) error {
				renames++
				return unix.Renameat(from, name, to, newName)
			})
			flushed := flushOne
			replace(t, &flushOne, func(f *os.File, drive bool) error {
				flushes++
				return flushed(f, drive)
			})
			before := rest(t, j)
			got, err := Probe(j)
			must(t, err)
			if got != c.want {
				t.Errorf("limits %+v, want %+v", got, c.want)
			}
			if renames != c.renames || (flushes > 0) != (c.renames > 0) {
				t.Errorf("%d plain renames, want %d, and %d flushes", renames, c.renames, flushes)
			}
			equal(t, "destination", before, rest(t, j))
		})
	}
}

func TestProbe_RefusesBrokenRule(t *testing.T) {
	type call = func(from int, name string, to int, newName string) error
	flushFails := func(kind uint32) func(*os.File, bool) error {
		return func(f *os.File, _ bool) error {
			if st, err := fstat(f); err != nil || kindOf(&st) == kind {
				return errors.Join(err, unix.EIO)
			}
			return nil
		}
	}
	for name, c := range map[string]struct {
		rename, over call
		flush        func(*os.File, bool) error
		want         string
	}{
		"exclusive rename replaces": {rename: unix.Renameat, want: "an exclusive rename to a name that is taken must fail, but worked"},
		"exclusive rename fails": {rename: func(int, string, int, string) error { return unix.EIO },
			want: "an exclusive rename of a file: "},
		"exclusive rename is unsupported only for a taken name": {rename: func(from int, name string, to int, newName string) error {
			err := renameNew(from, name, to, newName)
			if errors.Is(err, fs.ErrExist) {
				err = unix.ENOTSUP
			}
			return err
		}, want: "an exclusive rename to a name that is taken must be refused, but failed in another way: "},
		"exclusive rename changes the identity": {rename: func(_ int, _ string, to int, newName string) error {
			return create(to, newName, "")
		}, want: "an exclusive rename of a file: the item has another identity now"},
		"plain rename loses the connection": {over: func(from int, name string, to int, newName string) error {
			err := unix.Renameat(from, name, to, newName)
			if errors.Is(err, fs.ErrExist) {
				err = unix.EIO
			}
			return err
		}, want: "renaming a folder over a folder that is not empty must be refused, but failed in another way: "},
		"plain rename fails": {over: func(int, string, int, string) error { return unix.EIO },
			want: "renaming a folder over an empty folder: "},
		"plain rename needs the empty folder closed": {over: func(from int, name string, to int, newName string) error {
			if isOpen(to, newName) {
				return unix.EBUSY
			}
			return unix.Renameat(from, name, to, newName)
		}, want: "renaming a folder over an empty folder: "},
		"folder replaces a full folder": {over: func(from int, name string, to int, newName string) error {
			err := unix.Renameat(from, name, to, newName)
			if errors.Is(err, fs.ErrExist) {
				err = errors.Join(emptied(to, newName), unix.Renameat(from, name, to, newName))
			}
			return err
		}, want: "renaming a folder over a folder that is not empty must fail, but worked"},
		"full folder emptied by a failing rename": {over: func(from int, name string, to int, newName string) error {
			err := unix.Renameat(from, name, to, newName)
			if errors.Is(err, fs.ErrExist) {
				err = errors.Join(err, emptied(to, newName))
			}
			return err
		}, want: "renaming a folder over a folder that is not empty failed, but changed something"},
		"folder replaces a file": {over: func(from int, name string, to int, newName string) error {
			err := unix.Renameat(from, name, to, newName)
			if errors.Is(err, unix.ENOTDIR) {
				err = errors.Join(unix.Unlinkat(to, newName, 0), unix.Renameat(from, name, to, newName))
			}
			return err
		}, want: "renaming a folder over a file must fail, but worked"},
		"folder loses its file": {over: func(from int, name string, to int, newName string) error {
			return errors.Join(unix.Renameat(from, name, to, newName), emptied(to, newName))
		}, want: "renaming a folder over an empty folder: the file in the folder: "},
		// The old item stays, so that the new one can't get its number.
		"folder gets another identity": {over: func(_ int, _ string, to int, newName string) error {
			return errors.Join(unix.Unlinkat(to, newName, unix.AT_REMOVEDIR), unix.Mkdirat(to, newName, 0o700))
		}, want: "renaming a folder over an empty folder: the item has another identity now"},
		"file gets another identity": {over: func(from int, name string, to int, newName string) error {
			if isFolder(from, name) {
				return unix.Renameat(from, name, to, newName)
			}
			return create(to, newName, "")
		}, want: "renaming a file: the item has another identity now"},
		"file can't be flushed":   {flush: flushFails(unix.S_IFREG), want: "flushing a file: "},
		"folder can't be flushed": {flush: flushFails(unix.S_IFDIR), want: "flushing a folder: "},
	} {
		t.Run(name, func(t *testing.T) {
			j := probeJob(t)
			replace(t, &rename, unsupported)
			if c.rename != nil {
				rename = c.rename
			}
			if c.over != nil {
				replace(t, &renameOver, c.over)
			}
			if c.flush != nil {
				replace(t, &flushOne, c.flush)
			}
			before := rest(t, j)
			got, err := Probe(j)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "clean up") {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if got != (Limits{}) {
				t.Errorf("limits %+v with an error", got)
			}
			equal(t, "destination", before, rest(t, j))
		})
	}
}

func TestProbe_NeedsBirthTime(t *testing.T) {
	j := probeJob(t)
	replace(t, &rename, unsupported)
	replace(t, &birth, noBirth)
	before := rest(t, j)
	if _, err := Probe(j); !errors.Is(err, errNoBirth) {
		t.Errorf("err = %v", err)
	}
	equal(t, "destination", before, rest(t, j))
}

// Each case is alone in the folder at the end, because macOS deletes a folder that has only ._ files.
func TestProbe_KeepsWhatOthersPutThere(t *testing.T) {
	const content = "precious"
	for name, put := range map[string]func(dir int, own string) (string, error){
		"file":         func(dir int, _ string) (string, error) { return "new", create(dir, "new", content) },
		"empty file":   func(dir int, _ string) (string, error) { return "new", create(dir, "new", "") },
		"empty folder": func(dir int, _ string) (string, error) { return "new", unix.Mkdirat(dir, "new", 0o700) },
		"._ file":      func(dir int, _ string) (string, error) { return "._notes", create(dir, "._notes", content) },
		"content in a file of the test": func(dir int, own string) (string, error) {
			f, err := openAt(dir, own, unix.O_WRONLY, 0)
			if err != nil {
				return own, err
			}
			_, err = f.WriteString(content)
			return own, errors.Join(err, f.Close())
		},
	} {
		t.Run(name, func(t *testing.T) {
			j := probeJob(t)
			var theirs string
			var was, is unix.Stat_t
			replace(t, &linkat, func(dir int, own string, _ int, _ string, _ int) (err error) {
				theirs, err = put(dir, own)
				must(t, err, unix.Fstatat(dir, theirs, &was, unix.AT_SYMLINK_NOFOLLOW))
				return unix.ENOTSUP
			})
			before := rest(t, j)
			_, err := Probe(j)
			after := rest(t, j)
			for path := range before {
				if after[path] != before[path] {
					t.Errorf("%q changed", path)
				}
			}
			if len(after) != len(before)+2 {
				t.Errorf("%d items, want the %d from before, the folder and what is in it", len(after), len(before))
			}
			left, globErr := filepath.Glob(StagingIn(j.Root) + "/probe-*/" + theirs)
			must(t, globErr)
			if len(left) != 1 {
				t.Fatalf("left: %q", left)
			}
			must(t, unix.Lstat(left[0], &is))
			if is.Ino != was.Ino || is.Size != was.Size {
				t.Error("the item was replaced or changed")
			}
			folder := filepath.Base(filepath.Dir(left[0]))
			for _, want := range []string{theirs, "is not from the test, so it stays", folder, stagingName, "by hand"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q in it", err, want)
				}
			}
		})
	}
}

func TestProbe_CannotMakeItsFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}
	j := probeJob(t)
	must(t, os.Chmod(StagingIn(j.Root), 0o500))
	if _, err := Probe(j); err == nil || !strings.Contains(err.Error(), `The folder "probe-`) {
		t.Errorf("err = %v", err)
	}
}

func TestProbe_RefusesDestination(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, j *Job){
		"staging folder is a link": func(t *testing.T, j *Job) {
			s := StagingIn(j.Root)
			must(t, os.Rename(s, j.Source+"/away"), os.Symlink(j.Source+"/away", s))
		},
		"staging folder is a file": func(t *testing.T, j *Job) {
			s := StagingIn(j.Root)
			must(t, os.RemoveAll(s), write(s, "x"))
		},
		"staging folder of another user": func(t *testing.T, _ *Job) {
			replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
				err := unix.Fstatat(dir, name, st, flags)
				st.Uid++
				return err
			})
		},
		"other root": func(t *testing.T, j *Job) {
			must(t, os.Rename(j.Root, j.Root+" away"), os.Mkdir(j.Root, 0o755))
		},
		"root is a link": func(t *testing.T, j *Job) {
			must(t, os.Rename(j.Root, j.Root+" away"), os.Symlink(j.Root+" away", j.Root))
		},
		"other device": func(_ *testing.T, j *Job) { j.Dev++ },
	} {
		t.Run(name, func(t *testing.T) {
			j := probeJob(t)
			change(t, &j)
			base := filepath.Dir(j.Root)
			names := func() map[string]string {
				found := snapshot(t, base, true)
				delete(found, "root/"+stagingName)
				return found
			}
			before := names()
			if _, err := Probe(j); err == nil {
				t.Error("Probe didn't refuse")
			}
			equal(t, "everything", before, names())
		})
	}
}
