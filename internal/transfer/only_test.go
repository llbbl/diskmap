package transfer

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// later are the names of what extras adds to the source.
var later = []string{"later", "later pipe", "later folder", "later in dir"}

// back returns a job that copies the source back to a place directly in the root, with the list of an earlier copy.
func back(t *testing.T, kind plan.Kind, prepare func(source string)) Job {
	t.Helper()
	j := newJob(t, kind)
	j.small(t)
	must(t, write(j.Source+"/twin", "same"), write(j.Source+"/twin2", "same"))
	if kind == plan.Files {
		must(t, os.Remove(j.Source+"/dir/hard"), os.Link(j.Source+"/a", j.Source+"/hard"))
	}
	j.age(t)
	if prepare != nil {
		prepare(j.Source)
	}
	j.Target = j.Root + "/original"
	files, err := Copy(t.Context(), j)
	must(t, err, Discard(j))
	j.Only = files
	return j
}

// extras adds items that aren't in the list, and lets the test fail if one is looked at.
func (j Job) extras(t *testing.T) {
	t.Helper()
	s := j.Source
	must(t, write(s+"/later", "new"), os.Link(s+"/later", s+" outside"), unix.Mkfifo(s+"/later pipe", 0o600),
		os.Mkdir(s+"/later folder", 0o755), write(s+"/later folder/file", "new"), write(s+"/dir/later in dir", "new"))
	replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
		if slices.Contains(later, name) {
			t.Errorf("%q was looked at", name)
		}
		return unix.Fstatat(dir, name, st, flags)
	})
}

func (j Job) recorded(t *testing.T, path string) *moves.File {
	t.Helper()
	i := slices.IndexFunc(j.Only, func(f moves.File) bool { return f.Path == path })
	if i < 0 {
		t.Fatalf("%q isn't in the list", path)
	}
	return &j.Only[i]
}

func paths(files []moves.File) (found []string) {
	for _, f := range files {
		found = append(found, f.Path)
	}
	return found
}

func TestCopyBack_OnlyTheList(t *testing.T) {
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		t.Run(string(kind), func(t *testing.T) {
			j := back(t, kind, nil)
			plain := snapshot(t, j.Source, false)
			j.extras(t)
			if kind == plan.Files {
				must(t, os.Mkdir(j.Target, 0o755), write(j.Target+"/other", "from before"))
			}
			before := snapshot(t, j.Source, true)

			files, err := Copy(t.Context(), j)
			must(t, err)
			if got, want := paths(files), paths(j.Only); !slices.Equal(got, want) {
				t.Errorf("it copied %q, want %q", got, want)
			}
			for i, f := range files {
				if f.SHA256 != j.Only[i].SHA256 || f.Size != j.Only[i].Size {
					t.Errorf("%q has other contents than in the list", f.Path)
				}
			}
			text, err := os.ReadFile(j.entry() + "/marker")
			must(t, err)
			if strings.Contains(string(text), "later") {
				t.Errorf("the marker is %q", text)
			}
			must(t, Publish(j), Publish(j))
			j.discarded(t)

			got := snapshot(t, j.Target, false)
			if kind == plan.Files {
				if text, err := os.ReadFile(j.Target + "/other"); err != nil || string(text) != "from before" {
					t.Errorf("the other file has %q, %v", text, err)
				}
				for _, path := range []string{".", "other"} {
					delete(got, path)
				}
				for _, path := range []string{".", "dir", "dir/b", "link"} {
					delete(plain, path)
				}
			}
			equal(t, "what was copied back", plain, got)
			equal(t, "source", before, snapshot(t, j.Source, true))
		})
	}
}

func TestCopyBack_Refuses(t *testing.T) {
	without := func(j *Job, path string) {
		j.Only = slices.DeleteFunc(j.Only, func(f moves.File) bool { return f.Path == path })
	}
	for name, c := range map[string]struct {
		kind    plan.Kind
		prepare func(t *testing.T, j *Job)
		want    string
	}{
		"missing":             {plan.Folder, func(t *testing.T, j *Job) { must(t, os.Remove(j.Source+"/dir/b")) }, `"dir/b" is in the list`},
		"missing single file": {plan.Files, func(t *testing.T, j *Job) { must(t, os.Remove(j.Source+"/z")) }, `"z" is in the list`},
		"other spelling": {plan.Folder, func(t *testing.T, j *Job) {
			must(t, os.Rename(j.Source+"/z", j.Source+"/Z"))
		}, `"z" is in the list`},
		"folder not in the list":     {plan.Folder, func(_ *testing.T, j *Job) { without(j, "dir") }, `"dir/b" is in the list`},
		"top not in the list":        {plan.Folder, func(_ *testing.T, j *Job) { without(j, ".") }, "the folder itself"},
		"hard link not in the list":  {plan.Folder, func(_ *testing.T, j *Job) { without(j, "dir/hard") }, "outside"},
		"empty list":                 {plan.Folder, func(_ *testing.T, j *Job) { j.Only = []moves.File{} }, "the folder itself"},
		"empty list of single files": {plan.Files, func(_ *testing.T, j *Job) { j.Only = []moves.File{} }, "no files"},
		"folder for a file": {plan.Folder, func(t *testing.T, j *Job) {
			must(t, os.Remove(j.Source+"/z"), os.Mkdir(j.Source+"/z", 0o755))
		}, "it is a folder, but a file in the list"},
		"link for a single file": {plan.Files, func(t *testing.T, j *Job) {
			must(t, os.Remove(j.Source+"/z"), os.Symlink("a", j.Source+"/z"))
		}, `"z" is in the list`},
		"below single files": {plan.Files, func(_ *testing.T, j *Job) {
			j.Only = append(j.Only, moves.File{Path: "dir/b", Kind: moves.Regular, Ino: 1})
		}, `"dir/b" is in the list`},
		"path twice": {plan.Folder, func(t *testing.T, j *Job) {
			j.Only = append(j.Only, *j.recorded(t, "z"))
		}, `"z" is twice in the list`},
		"equal files without inodes": {plan.Folder, func(t *testing.T, j *Job) {
			j.recorded(t, "twin").Ino, j.recorded(t, "twin2").Ino = 0, 0
		}, `can't tell "twin"`},
		"no hard links there": {plan.Folder, func(_ *testing.T, j *Job) { j.Limits.NoHardLinks = true }, "no hard links"},
	} {
		t.Run(name, func(t *testing.T) {
			j := back(t, c.kind, nil)
			c.prepare(t, &j)
			before := snapshot(t, j.Source, true)
			if _, err := Copy(t.Context(), j); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if exists(j.entry()) {
				t.Error("it wrote to the destination")
			}
			equal(t, "source", before, snapshot(t, j.Source, true))
		})
	}
}

// The source has lost or changed everything that the list has too.
func TestCopyBack_AsRecorded(t *testing.T) {
	j := back(t, plan.Folder, func(s string) {
		must(t, os.Chmod(s+"/a", 0o640), os.Chmod(s+"/z", 0o444), os.Chmod(s+"/dir", 0o500), os.Chmod(s, 0o555))
	})
	s := j.Source
	plain := snapshot(t, s, false)
	born := j.recorded(t, "z").Created

	must(t, os.Chmod(s, 0o755), os.Chmod(s+"/dir", 0o755), os.Chmod(s+"/z", 0o600),
		// Two names of one file become two files, and the reverse.
		os.Remove(s+"/dir/hard"), write(s+"/dir/hard", "first"), os.Remove(s+"/twin2"), os.Link(s+"/twin", s+"/twin2"),
		os.Remove(s+"/link"), os.Symlink("elsewhere", s+"/link"),
		os.Remove(s+"/z"), write(s+"/z", "last"), unix.Lsetxattr(s+"/z", attr, []byte("tag"), 0))
	before := snapshot(t, s, true)

	files, err := Copy(t.Context(), j)
	must(t, err)
	for _, f := range files {
		if f.Lost != "" && (runtime.GOOS != "linux" || f.Lost != "creation time") {
			t.Errorf("%q lost %q", f.Path, f.Lost)
		}
	}
	must(t, Publish(j))
	j.discarded(t)
	equal(t, "what was copied back", plain, snapshot(t, j.Target, false))
	equal(t, "source", before, snapshot(t, s, true))

	inode := func(path string) uint64 {
		var st unix.Stat_t
		must(t, unix.Lstat(j.Target+"/"+path, &st))
		return st.Ino
	}
	if inode("a") != inode("dir/hard") || inode("twin") == inode("twin2") {
		t.Error("the hard links are not those of the list")
	}
	if runtime.GOOS == "darwin" {
		var st unix.Stat_t
		must(t, unix.Lstat(j.Target+"/z", &st))
		at, _, err := details(0, "", &st)
		if err != nil || at.Nano() != born {
			t.Errorf("it was created at %v, want %v (%v)", at.Nano(), born, err)
		}
	}
}

func TestCopyBack_OwnerAndACL(t *testing.T) {
	j := back(t, plan.Folder, func(s string) {
		must(t, os.Chmod(s+"/z", 0o664), os.Chmod(s+"/twin", 0o664), os.Chmod(s+"/twin2", 0o664))
	})
	j.recorded(t, "z").UID = 4242
	j.recorded(t, "twin").Lost = "owner, ACL"
	asked := 0
	replace(t, &chown, func(f *os.File, uid, gid int) error {
		if uid == 4242 {
			asked++
			return unix.EPERM
		}
		return setOwner(f, uid, gid)
	})
	files, err := Copy(t.Context(), j)
	must(t, err)
	if asked != 1 {
		t.Errorf("the recorded owner was set %d times", asked)
	}
	for _, f := range files {
		if strings.Contains(f.Lost, "owner") != (f.Path == "z") || strings.Contains(f.Lost, "permissions") != (f.Path == "z" || f.Path == "twin") {
			t.Errorf("%q lost %q", f.Path, f.Lost)
		}
	}
	for path, want := range map[string]os.FileMode{"z": 0o644, "twin": 0o644, "twin2": 0o664} {
		if st, err := os.Stat(j.Checked() + "/" + path); err != nil || st.Mode().Perm() != want {
			t.Errorf("%q has the mode %v, want %v (%v)", path, st.Mode(), want, err)
		}
	}
	j.discarded(t)
}

// The mode of a file with a POSIX ACL has the mask in place of the group, so without the ACL the group would get more.
func TestCopyBack_SourceHasPOSIXACL(t *testing.T) {
	for _, attrs := range []map[string][32]byte{nil, {posixACL: {}}} {
		f, err := os.Create(t.TempDir() + "/file")
		must(t, err)
		st, err := fstat(f)
		must(t, err)
		n := &node{path: "file", st: st, attrs: attrs}
		as := n.file()
		as.Mode = 0o660
		n.recorded = &as
		must(t, finish(nil, f, n)) // without a source, it takes the attributes of n
		now, err := fstat(f)
		must(t, err, f.Close())
		if want := map[bool]uint32{true: 0o600, false: 0o660}[attrs != nil]; uint32(now.Mode)&0o7777 != want {
			t.Errorf("with the attributes %v the mode is %o, want %o", attrs, now.Mode, want)
		}
	}
}

// The copy is compared with the list. That it is like the source isn't enough.
func TestCopyBack_NotAsRecorded(t *testing.T) {
	listed, now := time.Unix(1400000000, 987654321), time.Unix(1600000000, 0) // the first is from age
	for name, c := range map[string]struct {
		step   string
		change func(partial string) error
		want   string
	}{
		"time of the source": {"flushed", func(p string) error { return os.Chtimes(p+"/z", now, now) },
			`"z" has another modification time`},
		"link target of the source": {"flushed", func(p string) error {
			return errors.Join(os.Remove(p+"/link"), os.Symlink("elsewhere", p+"/link"), os.Chtimes(p, listed, listed))
		}, `"link" has another link target`},
		"former hard link differs":          {"listed", func(string) error { return nil }, "now they differ"},
		"former hard link has an attribute": {"listed", func(string) error { return nil }, "now they differ"},
	} {
		t.Run(name, func(t *testing.T) {
			j := back(t, plan.Folder, nil)
			s := j.Source
			must(t, os.Remove(s+"/link"), os.Symlink("elsewhere", s+"/link"), os.Chtimes(s+"/z", now, now))
			switch name {
			case "former hard link differs":
				must(t, os.Remove(s+"/dir/hard"), write(s+"/dir/hard", "FIRST"))
			case "former hard link has an attribute":
				must(t, os.Remove(s+"/dir/hard"), write(s+"/dir/hard", "first"), unix.Lsetxattr(s+"/dir/hard", attr, []byte("tag"), 0))
			}
			before := snapshot(t, s, true)
			onStep(t, c.step, "", func() { must(t, c.change(j.entry()+"/partial")) })
			if _, err := Copy(t.Context(), j); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if err := Publish(j); err == nil || exists(j.Target) {
				t.Errorf("a failed copy was published: %v", err)
			}
			equal(t, "source", before, snapshot(t, s, true))
			if name == "link target of the source" { // the test made this one
				must(t, os.Remove(j.entry()+"/partial/link"))
			}
			j.discarded(t)
		})
	}
}

// After a stop at any step, Discard removes the copy, or Publish finishes it once it began.
func TestCopyBack_Interrupted(t *testing.T) {
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		t.Run(string(kind), func(t *testing.T) {
			j := back(t, kind, nil)
			// One hard link has to be joined and one split, and the folders have other permissions than in the list.
			s, hard, joining := j.Source, map[plan.Kind]string{plan.Folder: "dir/hard", plan.Files: "hard"}[kind], false
			must(t, os.Remove(s+"/"+hard), write(s+"/"+hard, "first"), os.Remove(s+"/twin2"), os.Link(s+"/twin", s+"/twin2"),
				os.Chmod(s+"/dir", 0o700), os.Chmod(s, 0o700))
			j.extras(t)
			if kind == plan.Files {
				must(t, os.Mkdir(j.Target, 0o755), write(j.Target+"/other", "from before"))
			}
			before, root := snapshot(t, j.Source, true), slices.Sorted(maps.Keys(snapshot(t, j.Root, true)))
			t.Cleanup(func() { hook = func(string, string) {} })
			for i := 1; ; i++ {
				steps, publishing, at := 0, false, ""
				hook = func(step, path string) {
					if steps++; steps == i {
						at = step + " " + path
						panic("interrupted")
					}
				}
				stopped := func() (stopped bool) {
					defer func() { stopped = recover() != nil }()
					_, err := Copy(t.Context(), j)
					must(t, err)
					publishing = true
					must(t, Publish(j))
					return false
				}()
				hook = func(string, string) {}
				joining = joining || at == "read "+hard // which is only read for that
				if publishing {
					must(t, Publish(j))
				} else if exists(j.entry()) {
					if err := Publish(j); err == nil {
						t.Errorf("it was published after a stop at %s", at)
					}
				}
				j.discarded(t)
				if publishing {
					for _, f := range slices.Backward(j.Only) {
						must(t, os.Remove(filepath.Join(j.Target, f.Path)))
					}
				}
				if now := slices.Sorted(maps.Keys(snapshot(t, j.Root, true))); !slices.Equal(now, root) {
					t.Errorf("after a stop at %s the root has %q", at, now)
				}
				if !stopped {
					if i < 20 || !joining {
						t.Errorf("only %d steps, one while joining: %v", i, joining)
					}
					break
				}
			}
			equal(t, "source", before, snapshot(t, j.Source, true))
		})
	}
}
