package transfer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// moved returns a job whose copy is at the target, and its record. The source is what small makes, or for
// single files the same without the hard link, and then what more adds.
func moved(t *testing.T, kind plan.Kind, more ...func(s string) error) (Job, []moves.File) {
	t.Helper()
	j := newJob(t, kind)
	j.small(t)
	if kind == plan.Files {
		must(t, os.Remove(j.Source+"/dir/hard"))
	}
	for _, add := range more {
		must(t, add(j.Source))
	}
	replace(t, &flushOne, func(*os.File, bool) error { return nil }) // which takes most of the time
	files, err := Copy(t.Context(), j)
	must(t, err, Publish(j), Discard(j))
	j.Removing = func() error { return nil }
	return j, files
}

func entry(t *testing.T, files []moves.File, path string) *moves.File {
	t.Helper()
	i := slices.IndexFunc(files, func(f moves.File) bool { return f.Path == path })
	if i < 0 {
		t.Fatalf("%q was not recorded", path)
	}
	return &files[i]
}

func status(t *testing.T, path string) *unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	must(t, unix.Lstat(path, &st))
	return &st
}

// overwrite changes the content of a file but not its size or modification time.
func overwrite(t *testing.T, path string) {
	t.Helper()
	st := status(t, path)
	must(t, write(path, strings.Repeat("X", int(st.Size))), retime(path, st.Mtim.Nano()))
}

func retime(path string, mtime int64) error {
	at := unix.NsecToTimespec(mtime)
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW)
}

// left has the paths of all that is still in the source, without the source itself.
func (j Job) left(t *testing.T) []string {
	t.Helper()
	var found []string
	must(t, filepath.WalkDir(j.Source, func(path string, _ fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if rel, _ := filepath.Rel(j.Source, path); rel != "." {
			found = append(found, rel)
		}
		return err
	}))
	return found
}

func (j Job) leaves(t *testing.T, want ...string) {
	t.Helper()
	if got := j.left(t); !slices.Equal(got, want) {
		t.Errorf("the source still has %q, want %q", got, want)
	}
}

func stayed(t *testing.T, got Removed, want ...string) {
	t.Helper()
	slices.Sort(got.Stayed)
	if !slices.Equal(got.Stayed, want) {
		t.Errorf("stayed: %q, want %q", got.Stayed, want)
	}
}

func fails(t *testing.T, err error, want ...string) {
	t.Helper()
	for _, part := range want {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("err = %v, want %q", err, part)
		}
	}
}

func TestRemove_Folder(t *testing.T) {
	j, files := moved(t, plan.Folder, func(s string) error {
		return errors.Join(os.Mkdir(s+"/-none", 0o755), os.MkdirAll(s+"/shut/empty", 0o755), os.Chmod(s+"/shut", 0o555), os.MkdirAll(s+"/locked/inner/deep", 0o755), write(s+"/locked/inner/file", "inner"), write(s+"/-first", "1"),
			os.Symlink("/nowhere", s+"/locked/broken"), os.Chmod(s+"/locked/inner", 0o500), os.Chmod(s+"/locked", 0o555), os.Chmod(s, 0o555))
	})
	must(t, write(j.Target+"/dir/extra", "in use"), retime(j.Target+"/z", status(t, j.Target+"/z").Mtim.Nano()+1e9))
	for i := range files {
		files[i].Dev += 7 // as after a restart
	}
	copied := snapshot(t, j.Root, true)
	calls, proven := 0, map[string]bool{}
	hook = func(step, path string) {
		if step == "reread" {
			proven[path] = true
		} else if step == "removed" && calls == 0 {
			t.Errorf("%q was removed before the callback", path)
		}
	}
	t.Cleanup(func() { hook = func(string, string) {} })
	all := j.left(t)
	j.Removing = func() error {
		calls++
		j.leaves(t, all...)
		// a and dir/hard are one file.
		if len(proven) != 5 {
			t.Errorf("only %v was read back before the callback", proven)
		}
		return nil
	}
	got, err := Remove(t.Context(), j, files, false)
	must(t, err)
	if exists(j.Source) || calls != 1 {
		t.Errorf("the source has %q after %d callbacks", j.left(t), calls)
	}
	if want := int64(5 + 6 + 5 + 4 + 5 + 1 + 1 + 8); got.Files != 8 || got.Missing != 0 || got.Bytes != want {
		t.Errorf("removed %d files with %d bytes, want 8 with %d", got.Files, got.Bytes, want)
	}
	stayed(t, got)
	equal(t, "destination", copied, snapshot(t, j.Root, true))
}

func TestRemove_SingleFiles(t *testing.T) {
	j, files := moved(t, plan.Files, func(s string) error { return os.Chmod(s, 0o555) })
	must(t, os.Chmod(j.Source, 0o755), write(j.Source+"/new", ""), os.Chmod(j.Source, 0o555))
	copied := snapshot(t, j.Root, true)
	got, err := Remove(t.Context(), j, files, false)
	must(t, err)
	j.leaves(t, "dir", "dir/b", "link", "new")
	if got.Files != 2 || got.Bytes != 9 {
		t.Errorf("removed %+v", got)
	}
	if mode := status(t, j.Source).Mode & 0o7777; mode != 0o555 {
		t.Errorf("the source has the permissions %o", mode)
	}
	stayed(t, got)
	equal(t, "destination", copied, snapshot(t, j.Root, true))
}

func TestRemove_AddedFileStays(t *testing.T) {
	j, files := moved(t, plan.Folder, func(s string) error {
		return errors.Join(os.MkdirAll(s+"/dir/sub/empty", 0o755), write(s+"/dir/sub/old", ""), os.Chmod(s+"/dir/sub", 0o555))
	})
	sub := j.Source + "/dir/sub"
	must(t, os.Chmod(sub, 0o755), write(sub+"/new", "mine"), os.Chmod(sub, 0o555))
	got, err := Remove(t.Context(), j, files, false)
	must(t, err)
	j.leaves(t, "dir", "dir/sub", "dir/sub/new")
	stayed(t, got, ".", "dir", "dir/sub")
	if mode := status(t, sub).Mode & 0o7777; mode != 0o555 {
		t.Errorf("the folder has the permissions %o", mode)
	}
}

// Each of these is found before anything is removed, and before the callback.
func TestRemove_Refuses(t *testing.T) {
	type change func(t *testing.T, j *Job, files []moves.File)
	// again records what an item has now, so that only the difference that a case is about is left.
	again := func(t *testing.T, j *Job, files []moves.File, path string) *moves.File {
		f, st := entry(t, files, path), status(t, j.Source+"/"+path)
		f.Ino, f.Ctime, f.Mode = st.Ino, st.Ctim.Nano(), uint32(st.Mode)&0o7777
		return f
	}
	for name, c := range map[string]struct {
		kind plan.Kind
		want string
		do   change
	}{
		"original replaced": {want: "it was replaced since", do: func(t *testing.T, j *Job, files []moves.File) {
			z := j.Source + "/z"
			ino := status(t, z).Ino
			must(t, os.Rename(z, filepath.Dir(j.Source)+"/away"), write(z, "last"), retime(z, entry(t, files, "z").Mtime))
			again(t, j, files, "z").Ino = ino
		}},
		"original has another size": {want: `z": it has another size`, do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, write(j.Source+"/z", "longer"), retime(j.Source+"/z", entry(t, files, "z").Mtime))
			again(t, j, files, "z")
		}},
		"original has another time": {want: "another modification time than when", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, retime(j.Source+"/z", entry(t, files, "z").Mtime+1))
			again(t, j, files, "z")
		}},
		"original overwritten": {want: "another change time", do: func(t *testing.T, j *Job, _ []moves.File) {
			overwrite(t, j.Source+"/z")
		}},
		"hard link overwritten": {want: "another change time", do: func(t *testing.T, j *Job, _ []moves.File) {
			overwrite(t, j.Source+"/a")
		}},
		"link leads elsewhere": {want: "another target than when", do: func(t *testing.T, _ *Job, files []moves.File) {
			entry(t, files, "link").Target = "z"
		}},
		"original is a pipe": {want: "another kind than when", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, os.Remove(j.Source+"/z"), unix.Mkfifo(j.Source+"/z", 0o600), retime(j.Source+"/z", entry(t, files, "z").Mtime))
			again(t, j, files, "z").Size = 0
		}},
		"original is missing": {want: "no such file", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Remove(j.Source+"/z"))
		}},
		"other folder": {want: `dir": it was replaced since`, do: func(t *testing.T, j *Job, files []moves.File) {
			dir, away := j.Source+"/dir", filepath.Dir(j.Source)+"/away"
			must(t, os.Rename(dir, away), os.Mkdir(dir, 0o755), os.Rename(away+"/b", dir+"/b"), os.Rename(away+"/hard", dir+"/hard"))
			again(t, j, files, "dir/b")
			again(t, j, files, "a")
			entry(t, files, "dir/hard").Ctime = entry(t, files, "a").Ctime
		}},
		"folder is a link to outside": {want: `dir": it has another kind`, do: func(t *testing.T, j *Job, _ []moves.File) {
			away := filepath.Dir(j.Source) + "/away"
			must(t, os.Rename(j.Source+"/dir", away), os.Symlink(away, j.Source+"/dir"))
		}},
		"source is a link": {want: "it has another kind", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Rename(j.Source, j.Source+" away"), os.Symlink(j.Source+" away", j.Source))
		}},
		"source of files is a link": {kind: plan.Files, want: "the original", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Rename(j.Source, j.Source+" away"), os.Symlink(j.Source+" away", j.Source))
		}},
		"link above the source": {want: "the way to the originals", do: func(t *testing.T, j *Job, _ []moves.File) {
			base := filepath.Dir(j.Source)
			must(t, os.Mkdir(base+"/real", 0o755), os.Rename(j.Source, base+"/real/source"), os.Symlink("real", base+"/way"))
			j.Source = base + "/way/source"
		}},
		"original on another volume": {want: "another volume than the source", do: func(t *testing.T, j *Job, _ []moves.File) {
			elsewhere(t, j.Source+"/z")
		}},
		"copy on another volume": {want: "another volume than the destination", do: func(t *testing.T, j *Job, _ []moves.File) {
			elsewhere(t, j.Target+"/z")
		}},
		"no inode": {want: `can't tell "z"`, do: func(t *testing.T, _ *Job, files []moves.File) {
			entry(t, files, "z").Ino = 0
		}},
		"no change time": {want: `can't tell "dir"`, do: func(t *testing.T, _ *Job, files []moves.File) {
			entry(t, files, "dir").Ctime = 0
		}},
		"several volumes": {want: `"z" on another volume`, do: func(t *testing.T, _ *Job, files []moves.File) {
			entry(t, files, "z").Dev++
		}},
		"no record": {want: "the record has no files", do: func(_ *testing.T, _ *Job, files []moves.File) {
			clear(files) // replaced by an empty list below
		}},
		"path to outside": {want: "not a path below", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, os.Link(j.Source+"/z", filepath.Dir(j.Source)+"/outside"))
			entry(t, files, "z").Path = "../outside"
		}},
		"path that isn't clean": {want: "not a path below", do: func(t *testing.T, _ *Job, files []moves.File) {
			entry(t, files, "dir/b").Path = "dir//b"
		}},
		"way through another volume": {want: `dir/b": "dir" is on another volume`, do: func(t *testing.T, j *Job, _ []moves.File) {
			// Only the open folder shows where it really is.
			elsewhere(t, j.Source, j.Source+"/a", j.Source+"/dir", j.Source+"/dir/b", j.Source+"/link", j.Source+"/z")
		}},
		"permissions of a hard link": {want: "another mode than when", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, os.Chmod(j.Source+"/a", 0o600))
			again(t, j, files, "a").Mode = 0o644
			entry(t, files, "dir/hard").Ctime = entry(t, files, "a").Ctime
		}},
		"copies seem to be one file": {want: `z": it was changed or replaced`, do: func(t *testing.T, j *Job, files []moves.File) {
			// With the same content recorded, only reading it shows that z is another file than dir/b.
			b := *entry(t, files, "dir/b")
			must(t, write(j.Source+"/z", "second"), write(j.Target+"/z", "BAD!!!"))
			must(t, retime(j.Source+"/z", b.Mtime), unix.Lremovexattr(j.Source+"/z", attr))
			z := again(t, j, files, "z")
			z.Size, z.SHA256, z.Mtime = b.Size, b.SHA256, b.Mtime
			first, second, real := *status(t, j.Target+"/dir/b"), status(t, j.Target+"/z").Ino, fstatat
			replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
				err := real(dir, name, st, flags)
				if err == nil && st.Ino == second {
					*st = first
				}
				return err
			})
		}},
		"single file in a folder": {kind: plan.Files, want: "not a file directly", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, os.Mkdir(j.Target+"/dir", 0o755), os.Rename(j.Target+"/z", j.Target+"/dir/z"), os.Rename(j.Source+"/z", j.Source+"/dir/z"))
			entry(t, files, "z").Path = "dir/z"
			again(t, j, files, "dir/z")
		}},
		"single file is a link": {kind: plan.Files, want: "not a file directly", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, os.Remove(j.Target+"/z"), os.Symlink("a", j.Target+"/z"), os.Remove(j.Source+"/z"), os.Symlink("a", j.Source+"/z"))
			f := again(t, j, files, "z")
			f.Kind, f.Target, f.Size, f.Mtime = moves.Link, "a", 1, status(t, j.Source+"/z").Mtim.Nano()
		}},

		"another hash": {want: "the copy", do: func(t *testing.T, _ *Job, files []moves.File) {
			entry(t, files, "z").SHA256[0]++
		}},
		"copy overwritten": {want: `z": it has another content than the original`, do: func(t *testing.T, j *Job, _ []moves.File) {
			overwrite(t, j.Target+"/z")
		}},
		"copy of a single file overwritten": {kind: plan.Files, want: "another content than the original", do: func(t *testing.T, j *Job, _ []moves.File) {
			overwrite(t, j.Target+"/z")
		}},
		"copy has another size": {want: "another size than the original", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, write(j.Target+"/z", "longer"), retime(j.Target+"/z", entry(t, files, "z").Mtime))
		}},
		"copy has another time": {want: "another modification time than the original", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, retime(j.Target+"/z", entry(t, files, "z").Mtime+3e9))
		}},
		"copy is missing": {want: "no such file", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Remove(j.Target+"/z"))
		}},
		"copy is a link": {want: "another kind than the original", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Remove(j.Target+"/z"), os.Symlink(j.Source+"/z", j.Target+"/z"))
		}},
		"copy of a folder is a file": {want: "another kind than the original", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.RemoveAll(j.Target+"/dir"), write(j.Target+"/dir", ""))
		}},
		"copy of a link leads elsewhere": {want: "another target than the original", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Remove(j.Target+"/link"), os.Symlink("z", j.Target+"/link"))
		}},
		"copy is the original": {want: "the original itself", do: func(t *testing.T, j *Job, files []moves.File) {
			must(t, os.Remove(j.Target+"/z"), os.Link(j.Source+"/z", j.Target+"/z"))
			again(t, j, files, "z")
		}},
		"link on the way to the copy": {want: "the way to", do: func(t *testing.T, j *Job, _ []moves.File) {
			must(t, os.Rename(j.Root+"/archive", j.Root+"/away"), os.Symlink("away", j.Root+"/archive"))
		}},
		"other root": {want: `nothing was removed: "`, do: func(_ *testing.T, j *Job, _ []moves.File) { j.Ino++ }},
	} {
		t.Run(name, func(t *testing.T) {
			if c.kind == "" {
				c.kind = plan.Folder
			}
			j, files := moved(t, c.kind)
			c.do(t, &j, files)
			if files[0].Kind == "" {
				files = nil
			}
			j.Removing = func() error { t.Error("the callback ran"); return nil }
			before := snapshot(t, filepath.Dir(j.Source), true)
			got, err := Remove(t.Context(), j, files, false)
			fails(t, err, "nothing was removed", c.want)
			if got.Files != 0 || got.Bytes != 0 {
				t.Errorf("removed %+v", got)
			}
			equal(t, "everything", before, snapshot(t, filepath.Dir(j.Source), true))
		})
	}
}

// A copy that changes while it is read must not count as read.
func TestRemove_CopyChangesWhileRead(t *testing.T) {
	j, files := moved(t, plan.Folder)
	j.Removing = func() error { t.Error("the callback ran"); return nil }
	reads := 0
	hook = func(step, path string) {
		if step == "reread" && path == "z" {
			if reads++; reads == 2 { // the first one has read all of it
				overwrite(t, j.Target+"/z")
			}
		}
	}
	t.Cleanup(func() { hook = func(string, string) {} })
	before := snapshot(t, j.Source, true)
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, "nothing was removed", `z": it was changed or replaced`)
	equal(t, "original", before, snapshot(t, j.Source, true))
}

func TestRemove_CallbackFails(t *testing.T) {
	j, files := moved(t, plan.Folder)
	before := snapshot(t, filepath.Dir(j.Source), true)
	refuse := errors.New("refused")
	j.Removing = func() error { return refuse }
	_, err := Remove(t.Context(), j, files, false)
	if !errors.Is(err, refuse) {
		t.Errorf("err = %v", err)
	}
	fails(t, err, "nothing was removed")
	equal(t, "everything", before, snapshot(t, filepath.Dir(j.Source), true))
}

func TestRemove_Resumed(t *testing.T) {
	locked := func(s string) error {
		return errors.Join(os.Mkdir(s+"/locked", 0o755), write(s+"/locked/file", "x"), os.Chmod(s+"/locked", 0o555))
	}
	for name, c := range map[string]struct {
		kind    plan.Kind
		do      func(t *testing.T, j Job, files []moves.File)
		want    string // the error
		left    []string
		missing int
	}{
		"some gone": {missing: 3, do: func(t *testing.T, j Job, _ []moves.File) {
			// What has no original any more can also be gone from the archive.
			must(t, os.Remove(j.Source+"/z"), os.Remove(j.Target+"/z"), os.RemoveAll(j.Source+"/dir"))
		}},
		"all gone": {missing: 6, do: func(t *testing.T, j Job, _ []moves.File) {
			must(t, os.Chmod(j.Source+"/locked", 0o755), os.RemoveAll(j.Source))
		}},
		"all but the folder gone": {missing: 6, do: func(t *testing.T, j Job, _ []moves.File) {
			must(t, os.Chmod(j.Source+"/locked", 0o755))
			for _, name := range j.left(t) {
				must(t, os.RemoveAll(j.Source+"/"+name))
			}
		}},
		"files gone": {kind: plan.Files, missing: 1, do: func(t *testing.T, j Job, _ []moves.File) { must(t, os.Remove(j.Source+"/z")) }, left: []string{"dir", "dir/b", "link", "locked", "locked/file"}},
		"another empty folder": {kind: plan.Files, missing: 2, do: func(t *testing.T, j Job, _ []moves.File) {
			must(t, os.Rename(j.Source, j.Source+" away"), os.Mkdir(j.Source, 0o755))
		}},
		"one name of a hard link": {missing: 1, do: func(t *testing.T, j Job, _ []moves.File) { must(t, os.Remove(j.Source+"/a")) }},
		"folder of files is gone": {kind: plan.Files, do: func(t *testing.T, j Job, _ []moves.File) { must(t, os.Rename(j.Source, j.Source+" away")) }, want: "the originals: no such file"},
		"folder above is gone": {do: func(t *testing.T, j Job, _ []moves.File) {
			must(t, os.Rename(filepath.Dir(j.Source), filepath.Dir(j.Source)+" away"))
		}, want: "no such file"},
		"the rest changed": {do: func(t *testing.T, j Job, _ []moves.File) {
			must(t, os.Remove(j.Source+"/a"))
			overwrite(t, j.Source+"/z")
		}, want: "another change time"},
		"the rest is not archived": {do: func(t *testing.T, j Job, _ []moves.File) { must(t, os.Remove(j.Source+"/a"), os.Remove(j.Target+"/z")) }, want: "the copy"},
		"another name was added": {do: func(t *testing.T, j Job, _ []moves.File) {
			must(t, os.Remove(j.Source+"/a"), os.Link(j.Source+"/dir/hard", filepath.Dir(j.Source)+"/other"))
		}, want: "another change time"},
	} {
		t.Run(name, func(t *testing.T) {
			if c.kind == "" {
				c.kind = plan.Folder
			}
			j, files := moved(t, c.kind, locked)
			t.Cleanup(func() { _ = os.Rename(filepath.Dir(j.Source)+" away", filepath.Dir(j.Source)) })
			c.do(t, j, files)
			if _, err := Remove(t.Context(), j, files, false); err == nil {
				t.Fatal("a first run accepts it")
			}
			calls := 0
			j.Removing = func() error { calls++; return nil }
			before := j.left(t)
			got, err := Remove(t.Context(), j, files, true)
			if c.want != "" {
				fails(t, err, "nothing was removed", c.want)
				j.leaves(t, before...)
				return
			}
			must(t, err)
			j.leaves(t, c.left...)
			if all := map[plan.Kind]int{plan.Folder: 6, plan.Files: 2}[c.kind]; got.Missing != c.missing || got.Files != all-c.missing {
				t.Errorf("%+v, want %d missing of %d", got, c.missing, all)
			}
			if got.Away != (name == "all gone") {
				t.Errorf("%+v", got)
			}
			if calls != 1 || exists(j.Source) != (c.kind == plan.Files) {
				t.Errorf("%d callbacks, or the source is not as it should be", calls)
			}
		})
	}
}

func TestRemove_SourceGoesAwayDuringTheLook(t *testing.T) {
	j, files := moved(t, plan.Folder)
	real := fstatat
	replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
		err := real(dir, name, st, flags)
		if name == filepath.Base(j.Source) && exists(j.Source) {
			must(t, os.Rename(j.Source, j.Source+" away"))
		}
		return err
	})
	if got, err := Remove(t.Context(), j, files, true); err == nil && !got.Away {
		t.Errorf("%+v", got)
	}
}

// The change time of a hard link that has lost a name says nothing, so its content has to.
func TestRemove_HardLinkChanges(t *testing.T) {
	j, files := moved(t, plan.Folder)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	onStep(t, "removed", "a", cancel)
	got, err := Remove(ctx, j, files, false)
	if !errors.Is(err, context.Canceled) || got.Files != 1 {
		t.Errorf("removed %+v, err = %v", got, err)
	}
	overwrite(t, j.Source+"/dir/hard")
	got, err = Remove(t.Context(), j, files, true)
	fails(t, err, "stopped after 1 of 4 files", `dir/hard": it has another content than when`)
	if got.Files != 1 {
		t.Errorf("removed %+v", got)
	}
	j.leaves(t, "dir", "dir/hard", "link", "z")
}

// At the time of the step, a is gone and dir/b was compared with its record, but not removed.
func TestRemove_ChangesMeanwhile(t *testing.T) {
	rest := []string{"dir", "dir/b", "dir/hard", "link", "z"}
	for name, c := range map[string]struct {
		step string
		do   func(t *testing.T, j Job)
		want string
		left []string
	}{
		"original overwritten":            {"compared", func(t *testing.T, j Job) { overwrite(t, j.Source+"/dir/b") }, `dir/b": it was changed or replaced`, rest},
		"original overwritten while read": {"read", func(t *testing.T, j Job) { overwrite(t, j.Source+"/dir/b") }, `dir/b": it was changed or replaced`, rest},
		"other folder with the same name": {"compared", func(t *testing.T, j Job) {
			must(t, os.Rename(j.Source+"/dir", j.Source+"/dir away"), os.Mkdir(j.Source+"/dir", 0o755), write(j.Source+"/dir/b", "second"))
		}, "was replaced", []string{"dir", "dir/b", "dir away", "dir away/b", "dir away/hard", "link", "z"}},
		"folder moved away": {"compared", func(t *testing.T, j Job) { must(t, os.Rename(j.Source+"/dir", j.Source+"/moved")) },
			"no such file", []string{"link", "moved", "moved/b", "moved/hard", "z"}},
		"folder moved away for a link": {"compared", func(t *testing.T, j Job) {
			must(t, os.Rename(j.Source+"/dir", j.Source+"/moved"), os.Symlink("moved", j.Source+"/dir"))
		}, `the original`, []string{"dir", "link", "moved", "moved/b", "moved/hard", "z"}},
		"copy overwritten": {"compared", func(t *testing.T, j Job) { overwrite(t, j.Target+"/dir/b") }, `dir/b": it was changed or replaced`, rest},
		"copy removed":     {"compared", func(t *testing.T, j Job) { must(t, os.Remove(j.Target+"/dir/b")) }, "the copy", rest},
		"copy moved away": {"compared", func(t *testing.T, j Job) {
			must(t, os.Rename(j.Target, j.Root+"/moved"), os.Symlink(j.Root+"/moved", j.Target))
		}, "the way to", rest},
		"other root": {"compared", func(t *testing.T, j Job) { must(t, os.Rename(j.Root, j.Root+" away"), os.Mkdir(j.Root, 0o755)) }, "not the folder it was", rest},
	} {
		t.Run(name, func(t *testing.T) {
			j, files := moved(t, plan.Folder)
			var copied map[string]string
			onStep(t, c.step, "dir/b", func() {
				c.do(t, j)
				copied = snapshot(t, j.Root, true)
			})
			got, err := Remove(t.Context(), j, files, false)
			fails(t, err, "stopped after 1 of 5 files", c.want)
			if got.Files != 1 || got.Bytes != 5 {
				t.Errorf("removed %+v", got)
			}
			got2 := j.left(t)
			slices.Sort(got2)
			slices.Sort(c.left)
			if !slices.Equal(got2, c.left) {
				t.Errorf("the source still has %q, want %q", got2, c.left)
			}
			equal(t, "destination", copied, snapshot(t, j.Root, true))
		})
	}
}

func TestRemove_FolderChangesMeanwhile(t *testing.T) {
	j, files := moved(t, plan.Folder)
	onStep(t, "removed", "z", func() {
		must(t, os.Rename(j.Source+"/dir", j.Source+"/moved"), os.Mkdir(j.Source+"/dir", 0o755))
	})
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, "stopped after 5 of 5 files", `dir": it was replaced`)
	j.leaves(t, "dir", "moved")
}

func TestRemove_CancelledAtEveryStep(t *testing.T) {
	inner := func(s string) error {
		return errors.Join(os.Mkdir(s+"/locked", 0o755), write(s+"/locked/file", "x"), write(s+"/locked/more", "y"), os.Chmod(s+"/locked", 0o555))
	}
	for i, last := 1, false; !last; i++ {
		j, files := moved(t, plan.Folder, inner)
		all := j.left(t)
		ctx, cancel := context.WithCancel(t.Context())
		steps, at, asked := 0, "", false
		j.Removing = func() error { asked = true; return nil }
		hook = func(step, path string) {
			if steps++; steps == i {
				at = step + " " + path
				cancel()
			} else if _, file, _ := strings.Cut(at, " "); steps > i && (path != file || step != "compared" && step != "removed") {
				t.Errorf("%s %q came after it was cancelled at %s", step, path, at)
			}
		}
		_, err := Remove(ctx, j, files, false)
		cancel()
		hook = func(string, string) {}
		if last = steps < i; last {
			must(t, err)
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled at step %d, %s: %v", i, at, err)
		}
		if strings.HasPrefix(at, "reread ") && asked {
			t.Errorf("asked after it was cancelled at %s", at)
		} else if !asked {
			j.leaves(t, all...)
		}
		// A file that was compared is removed, even if it was cancelled then.
		if path, ok := strings.CutPrefix(at, "compared "); ok && exists(j.Source+"/"+path) {
			t.Errorf("stopped between a check and the removal of %q", path)
		}
		if mode := status(t, j.Source+"/locked").Mode & 0o7777; mode != 0o555 {
			t.Errorf("cancelled at %s, the folder has the permissions %o", at, mode)
		}
		_, err = Remove(t.Context(), j, files, asked)
		must(t, err)
		if exists(j.Source) {
			t.Errorf("cancelled at %s, then left %q", at, j.left(t))
		}
	}
	t.Cleanup(func() { hook = func(string, string) {} })
}

func TestRemove_FinderFile(t *testing.T) {
	const name = "dir/.DS_Store"
	for title, c := range map[string]struct {
		do    func(t *testing.T, j Job)
		stays bool
	}{
		"unchanged":     {func(*testing.T, Job) {}, false},
		"missing":       {func(t *testing.T, j Job) { must(t, os.Remove(j.Source+"/"+name)) }, false},
		"changed":       {func(t *testing.T, j Job) { must(t, write(j.Source+"/"+name, "changed")) }, true},
		"copy changed":  {func(t *testing.T, j Job) { overwrite(t, j.Target+"/"+name) }, true},
		"copy missing":  {func(t *testing.T, j Job) { must(t, os.Remove(j.Target+"/"+name)) }, true},
		"changed later": {func(t *testing.T, j Job) { onStep(t, "compared", name, func() { overwrite(t, j.Source+"/"+name) }) }, true},
		"missing later": {func(t *testing.T, j Job) {
			onStep(t, "compared", name, func() { must(t, os.Remove(j.Target+"/"+name)) })
		}, true},
		"folder in place":  {func(t *testing.T, j Job) { must(t, os.Remove(j.Source+"/"+name), os.Mkdir(j.Source+"/"+name, 0o755)) }, true},
		"changed and gone": {func(t *testing.T, j Job) { must(t, os.Remove(j.Source+"/"+name), os.Remove(j.Target+"/"+name)) }, false},
	} {
		t.Run(title, func(t *testing.T) {
			j, files := moved(t, plan.Folder, func(s string) error { return write(s+"/"+name, "finder") })
			c.do(t, j)
			got, err := Remove(t.Context(), j, files, false)
			must(t, err)
			if gone := title == "missing" || title == "changed and gone"; (got.Missing == 1) != gone {
				t.Errorf("%d are missing", got.Missing)
			}
			if !c.stays {
				stayed(t, got)
				if exists(j.Source) {
					t.Errorf("left %q", j.left(t))
				}
				return
			}
			stayed(t, got, ".", "dir", name)
			j.leaves(t, "dir", name)
		})
	}
}

func TestRemove_FolderAboveNotWritable(t *testing.T) {
	j, files := moved(t, plan.Folder)
	above := filepath.Dir(j.Source)
	must(t, os.Chmod(above, 0o555))
	_, err := Remove(t.Context(), j, files, false)
	if !errors.Is(err, fs.ErrPermission) || !exists(j.Source) {
		t.Errorf("err = %v", err)
	}
	if mode := status(t, above).Mode & 0o7777; mode != 0o555 {
		t.Errorf("the folder above has the permissions %o", mode)
	}
	j.leaves(t)
	must(t, os.Chmod(above, 0o755))
	_, err = Remove(t.Context(), j, files, true)
	must(t, err)
}

func TestRemove_Flushes(t *testing.T) {
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		j, files := moved(t, kind)
		must(t, write(j.Source+"/dir/new", ""))
		names := map[fileID]string{}
		for name, path := range map[string]string{"above": filepath.Dir(j.Source), "source": j.Source, "dir": j.Source + "/dir"} {
			st := status(t, path)
			names[idOf(st)] = name
		}
		var log []string
		var fail error
		real := flushOne
		replace(t, &flushOne, func(f *os.File, drive bool) error {
			st, err := fstat(f)
			must(t, err)
			log = append(log, map[bool]string{true: "drive ", false: "flush "}[drive]+names[idOf(&st)])
			if fail != nil && drive {
				return fail
			}
			return real(f, drive)
		})
		fail = unix.EIO
		if _, err := Remove(t.Context(), j, files, false); !errors.Is(err, unix.EIO) {
			t.Errorf("%s: a failed flush: %v", kind, err)
		}
		fail, log = nil, nil
		_, err := Remove(t.Context(), j, files, true)
		must(t, err)
		want := []string{"flush dir", "flush source", "drive above"}
		if kind == plan.Files {
			want = []string{"drive source"}
		}
		if !slices.Equal(log, want) {
			t.Errorf("%s: flushed %q, want %q", kind, log, want)
		}
	}
}

func TestRemove_Progress(t *testing.T) {
	j, files := moved(t, plan.Files)
	read := map[bool]int{}
	j.Progress = func(back bool, n int) { read[back] += n }
	_, err := Remove(t.Context(), j, files, false)
	must(t, err)
	if read[true] != 9 || read[false] != 9 {
		t.Errorf("progress %v", read)
	}
}

// Not even a file that may differ hides that the run was cancelled.
func TestRemove_CancelledInFinderFile(t *testing.T) {
	j, files := moved(t, plan.Files, func(s string) error {
		return errors.Join(os.Remove(s+"/a"), os.Remove(s+"/z"), write(s+"/.DS_Store", "finder"))
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	onStep(t, "read", ".DS_Store", cancel)
	if _, err := Remove(ctx, j, files, false); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	j.leaves(t, ".DS_Store", "dir", "dir/b", "link")
}

// elsewhere lets items seem to be on another volume as long as they are not open.
func elsewhere(t *testing.T, paths ...string) {
	t.Helper()
	moved, real := map[uint64]bool{}, fstatat
	for _, path := range paths {
		moved[status(t, path).Ino] = true
	}
	replace(t, &fstatat, func(dir int, name string, st *unix.Stat_t, flags int) error {
		err := real(dir, name, st, flags)
		if moved[st.Ino] {
			st.Dev++
		}
		return err
	})
}

func TestRemove_NoCallback(t *testing.T) {
	j, files := moved(t, plan.Folder)
	before := j.left(t)
	j.Removing = nil
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, "nothing was removed", "no callback")
	j.leaves(t, before...)
}

// Copy insists on these, so a copy that has lost one since must not count as proven.
func TestRemove_Attributes(t *testing.T) {
	paths := []string{"z", "dir", "."}
	if linkAttributes {
		paths = append(paths, "link")
	}
	tag := func(s string) (err error) {
		for _, path := range paths {
			err = errors.Join(err, unix.Lsetxattr(s+"/"+path, attr, []byte("tag"), 0))
		}
		return err
	}
	for _, path := range paths {
		for name, c := range map[string]struct {
			do      func(j Job) error
			refuses bool
		}{
			"lost":     {func(j Job) error { return unix.Lremovexattr(j.Target+"/"+path, attr) }, true},
			"changed":  {func(j Job) error { return unix.Lsetxattr(j.Target+"/"+path, attr, []byte("TAG"), 0) }, true},
			"one more": {func(j Job) error { return unix.Lsetxattr(j.Target+"/"+path, attr+".more", []byte("x"), 0) }, false},
		} {
			t.Run(path+" "+name, func(t *testing.T) {
				j, files := moved(t, plan.Folder, tag)
				must(t, c.do(j))
				before := snapshot(t, filepath.Dir(j.Source), true)
				j.Removing = func() error {
					if c.refuses {
						t.Error("the callback ran")
					}
					return nil
				}
				_, err := Remove(t.Context(), j, files, false)
				if !c.refuses {
					must(t, err)
					return
				}
				fails(t, err, "nothing was removed", "the copy", "extended attribute \""+attr+"\"")
				equal(t, "everything", before, snapshot(t, filepath.Dir(j.Source), true))
			})
		}
	}
}

// The change time says nothing about a hard link that has lost a name, but these changes would be lost.
func TestRemove_HardLinkMetadata(t *testing.T) {
	for name, c := range map[string]struct {
		do   func(path string) error
		want string
	}{
		"attribute":   {func(path string) error { return unix.Lsetxattr(path, attr, []byte("new"), 0) }, "extended attribute"},
		"permissions": {func(path string) error { return os.Chmod(path, 0o600) }, "another mode"},
	} {
		t.Run(name, func(t *testing.T) {
			j, files := moved(t, plan.Folder)
			hard := j.Source + "/dir/hard"
			onStep(t, "removed", "a", func() { must(t, c.do(hard)) })
			_, err := Remove(t.Context(), j, files, false)
			fails(t, err, "stopped after 2 of 5 files", c.want)
			j.Removing = func() error { t.Error("the callback ran"); return nil }
			_, err = Remove(t.Context(), j, files, true)
			fails(t, err, "nothing was removed", c.want)
			j.leaves(t, "dir", "dir/hard", "link", "z")
		})
	}
}

// All of these come after the first look at the originals.
func TestRemove_ItemChangesMeanwhile(t *testing.T) {
	again := func(path string, by func() error) error {
		var st unix.Stat_t
		return errors.Join(unix.Lstat(path, &st), os.Rename(path, filepath.Dir(filepath.Dir(path))+"/away"), by(), retime(path, st.Mtim.Nano()))
	}
	for name, c := range map[string]struct {
		step, at, path string
		do             func(path string) error
		want           string
	}{
		"other link": {"removed", "a", "link", func(path string) error {
			return again(path, func() error { return os.Symlink("/mine", path) })
		}, "replaced since"},
		"same link again": {"removed", "a", "link", func(path string) error {
			return again(path, func() error { return os.Symlink("a", path) })
		}, "replaced since"},
		"link compared": {"compared", "link", "link", func(path string) error { return retime(path, 1) }, "changed or replaced"},
		"link replaced after that": {"compared", "link", "link", func(path string) error {
			return again(path, func() error { return os.Symlink("a", path) })
		}, "replaced"},
		"same file again": {"removed", "a", "z", func(path string) error {
			return again(path, func() error { return errors.Join(write(path, "last"), unix.Lsetxattr(path, attr, []byte("tag"), 0)) })
		}, "replaced since"},
		"attribute": {"removed", "a", "z", func(path string) error {
			return unix.Lsetxattr(path, attr, []byte("new"), 0)
		}, "another change time"},
	} {
		t.Run(name, func(t *testing.T) {
			j, files := moved(t, plan.Folder)
			var before unix.Stat_t
			onStep(t, c.step, c.at, func() {
				must(t, c.do(j.Source+"/"+c.path))
				before = *status(t, j.Source+"/"+c.path)
			})
			_, err := Remove(t.Context(), j, files, false)
			fails(t, err, "stopped after", c.path+`": `, c.want)
			if !exists(j.Source+"/"+c.path) || status(t, j.Source+"/"+c.path).Ino != before.Ino {
				t.Errorf("%q was removed", c.path)
			}
		})
	}
}

// A changed copy can't pass because another name of it was read before.
func TestRemove_HardLinkedCopyChanges(t *testing.T) {
	j, files := moved(t, plan.Folder)
	j.Removing = func() error { t.Error("the callback ran"); return nil }
	onStep(t, "reread", "dir/b", func() { overwrite(t, j.Target+"/dir/hard") })
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, "nothing was removed", `dir/hard": it has another content than the original`)
}

func TestRemove_ReadsWhatIsStored(t *testing.T) {
	j, files := moved(t, plan.Folder)
	var found []uint64
	real := noCache
	replace(t, &noCache, func(f *os.File) error {
		st, err := fstat(f)
		found = append(found, st.Ino)
		return errors.Join(err, real(f))
	})
	want := []uint64{status(t, j.Target+"/a").Ino, status(t, j.Target+"/dir/b").Ino, status(t, j.Target+"/z").Ino}
	_, err := Remove(t.Context(), j, files, false)
	must(t, err)
	if !slices.Equal(found, want) {
		t.Errorf("read %v without the cache, want %v", found, want)
	}
}

// After it is cancelled, not one more item is looked at before the callback.
func TestRemove_CancelledWhileLooking(t *testing.T) {
	j, files := moved(t, plan.Folder)
	real := fstatat
	replace(t, &fstatat, real)
	for i, asked := 1, false; !asked; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		fstatat = func(dir int, name string, st *unix.Stat_t, flags int) error {
			if calls++; calls == i {
				cancel()
			}
			return real(dir, name, st, flags)
		}
		refuse := errors.New("refused")
		j.Removing = func() error { asked = true; return refuse }
		_, err := Remove(ctx, j, files, false)
		cancel()
		if !asked && (!errors.Is(err, context.Canceled) || calls != i) {
			t.Errorf("cancelled at %d, but then it looked %d times: %v", i, calls, err)
		}
	}
}

func readOnly(s string) error {
	return errors.Join(os.Mkdir(s+"/locked", 0o755), write(s+"/locked/file", "x"), os.Chmod(s+"/locked", 0o555))
}

// after runs do once, right after the given look at name that follows the comparison of path.
func after(t *testing.T, path, name string, look int, do func()) {
	t.Helper()
	compared, looks, real := false, 0, fstatat
	onStep(t, "compared", path, func() { compared = true })
	replace(t, &fstatat, func(dir int, at string, st *unix.Stat_t, flags int) error {
		err := real(dir, at, st, flags)
		if compared && at == name {
			if looks++; looks == look {
				do()
			}
		}
		return err
	})
}

// The first look after the comparison is at the copy. Then come one at the original before its folder becomes
// writable, and one after that.
func TestRemove_ReadOnlyFolderMoves(t *testing.T) {
	j, files := moved(t, plan.Folder, readOnly)
	away := filepath.Dir(j.Source) + "/away"
	after(t, "locked/file", "file", 3, func() {
		if mode := status(t, j.Source+"/locked").Mode & 0o7777; mode != 0o755 {
			t.Errorf("the folder has the permissions %o when its file goes", mode)
		}
		must(t, os.Rename(j.Source+"/locked", away), os.Mkdir(j.Source+"/locked", 0o755))
	})
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, `locked": it was replaced`)
	if mode := status(t, away).Mode & 0o7777; mode != 0o555 {
		t.Errorf("the folder that was moved away has the permissions %o", mode)
	}
}

func TestRemove_FileReplacedBeforeItGoes(t *testing.T) {
	j, files := moved(t, plan.Folder, readOnly)
	path := j.Source + "/locked/file"
	after(t, "locked/file", "file", 2, func() {
		must(t, os.Chmod(j.Source+"/locked", 0o755), os.Rename(path, j.Source+"/locked/ours"), write(path, "x"), os.Chmod(j.Source+"/locked", 0o555))
	})
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, `locked/file": `, "replaced")
	if !exists(path) || !exists(j.Source+"/locked/ours") {
		t.Errorf("left %q", j.left(t))
	}
}

func TestRemove_OtherReadOnlyFolder(t *testing.T) {
	j, files := moved(t, plan.Folder, readOnly)
	locked, theirs := j.Source+"/locked", filepath.Dir(j.Source)+"/theirs"
	must(t, os.Mkdir(theirs, 0o755), write(theirs+"/file", "x"))
	var before unix.Stat_t
	onStep(t, "compared", "locked/file", func() {
		must(t, os.Chmod(locked, 0o755), os.Rename(locked, theirs+" away"), os.Rename(theirs, locked), os.Chmod(locked, 0o555))
		before = *status(t, locked)
	})
	_, err := Remove(t.Context(), j, files, false)
	fails(t, err, "was replaced")
	if st := status(t, locked); st.Ctim != before.Ctim || st.Mode != before.Mode {
		t.Error("the permissions of a folder that isn't ours were changed")
	}
}

func TestRemove_PermissionsCannotGoBack(t *testing.T) {
	for name, c := range map[string]struct {
		file  string // the only one in the folder
		new   bool
		files int
	}{
		"file":                 {"file", false, 1},
		"Finder file":          {".DS_Store", false, 1},
		"folder in it":         {"", false, 0},
		"folder in it is full": {"", true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			j, files := moved(t, plan.Folder, func(s string) error {
				err := errors.Join(os.Remove(s+"/a"), os.RemoveAll(s+"/dir"), os.Remove(s+"/link"), os.MkdirAll(s+"/locked/sub", 0o755))
				if c.file != "" {
					err = errors.Join(err, write(s+"/locked/"+c.file, "x"))
				}
				return errors.Join(err, os.Chmod(s+"/locked", 0o555))
			})
			if c.new {
				must(t, write(j.Source+"/locked/sub/new", ""))
			}
			replace(t, &fchmod, func(fd int, mode uint32) error {
				if mode&0o200 == 0 {
					return unix.EIO
				}
				return unix.Fchmod(fd, mode)
			})
			got, err := Remove(t.Context(), j, files, false)
			if !errors.Is(err, unix.EIO) {
				t.Errorf("err = %v", err)
			}
			fails(t, err, "the folder was left writable: \""+j.Source+"/locked\"")
			if c.file != "" && (got.Files != c.files || exists(j.Source+"/locked/"+c.file) || len(got.Stayed) != 0) {
				t.Errorf("%+v, left %q", got, j.left(t))
			}
		})
	}
}
