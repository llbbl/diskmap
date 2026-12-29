package rusttargets

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/mount"
)

// atLook runs do at the nth look at the device of path, which walkTree and removeTree take of every folder.
func atLook(t *testing.T, path string, n int, do func()) {
	t.Helper()
	before := device
	device = func(p string, info fs.FileInfo) uint64 {
		if p == path {
			if n--; n == 0 {
				do()
			}
		}
		return before(p, info)
	}
	t.Cleanup(func() { device = before })
}

// beforeRemoval runs do when only the last comparison and the removal are left.
func (f *fixture) beforeRemoval(do func()) {
	n := 0
	f.step = func(name string) {
		if name == "logged" {
			if n++; n == 2 {
				do()
			}
		}
	}
}

// Of the looks at a folder in the original, the first is by the last comparison, the second is before anything is
// removed and the third is when the folder is emptied.
func TestApply_ChangeAfterTheComparisonIsKept(t *testing.T) {
	const late = "never copied"
	for name, tc := range map[string]struct {
		folder string
		look   int
		change func(f *fixture, old string)
		kept   string
	}{
		"file added": {"/debug", 2, func(f *fixture, old string) { write(f.t, old+"/debug/late", late) }, "/debug/late"},
		"file added during the removal": {"/debug", 3, func(f *fixture, old string) {
			write(f.t, old+"/debug/late", late)
		}, "/debug/late"},
		"file added to a folder that was listed": {"/debug/deps", 3, func(f *fixture, old string) {
			write(f.t, old+"/debug/late", late)
		}, "/debug/late"},
		"folder replaced": {"/debug", 2, func(f *fixture, old string) {
			must(f.t, os.Rename(old+"/debug", f.base+"/away"))
			write(f.t, old+"/debug/other", late)
		}, "/debug/other"},
		"folder replaced while it is emptied": {"/debug", 3, func(f *fixture, old string) {
			must(f.t, os.Rename(old+"/debug", f.base+"/away"))
			write(f.t, old+"/debug", late)
		}, "/debug"},
		"file of another size": {"/debug", 2, func(f *fixture, old string) {
			must(f.t, os.Remove(old+"/debug/deps/app-123"))
			write(f.t, old+"/debug/deps/app-123", late)
		}, "/debug/deps/app-123"},
		"file became a folder": {"/debug", 2, func(f *fixture, old string) {
			must(f.t, os.Remove(old+"/CACHEDIR.TAG"))
			write(f.t, old+"/CACHEDIR.TAG/file", late)
		}, "/CACHEDIR.TAG/file"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			dest := filepath.Join(f.dest.RustTargets, "app")
			want := f.snapshot(target)
			f.beforeRemoval(func() { atLook(t, old+tc.folder, tc.look, func() { tc.change(f, old) }) })
			check := func(err error, says ...string) {
				t.Helper()
				for _, s := range append(says, old, dest) {
					if err == nil || !strings.Contains(err.Error(), s) {
						t.Fatalf("err = %v, want %q in it", err, s)
					}
				}
				if data, _ := os.ReadFile(old + tc.kept); string(data) != late {
					t.Error("the change was lost")
				}
				f.assertUnchanged("the copy", dest, want)
				f.assertNoSuccess()
			}
			check(f.apply(), "after the copy was made", "both kept", "delete it from the original and run again")
			f.step = func(string) {}
			check(f.apply(), "both were kept")

			// What the message says to do.
			must(t, removeTree(filepath.Join(old, tc.kept), nil))
			if name == "file became a folder" {
				must(t, os.Remove(old+"/CACHEDIR.TAG"))
			}
			must(t, f.apply())
			f.assertMoved(dir, dest, want)
		})
	}
}

// Nothing in the other folder looks different, but it is not the one that was compared.
func TestApply_FolderReplacedByALookalikeIsKept(t *testing.T) {
	f := newFixture(t)
	_, old := paths(f.project("app"))
	deps := old + "/debug/deps"
	f.beforeRemoval(func() {
		atLook(t, old+"/debug", 2, func() {
			must(t, os.Rename(deps, f.base+"/away"), os.Mkdir(deps, 0o755), os.Link(f.base+"/away/app-123", deps+"/app-123"))
		})
	})
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), deps+" was added or changed") {
		t.Errorf("err = %v", err)
	}
	if !exists(deps + "/app-123") {
		t.Error("the other folder was emptied")
	}
	f.assertNoSuccess()
}

func TestApply_RemovalDoesNotFollowALinkThatReplacesAFolder(t *testing.T) {
	for _, look := range []int{2, 3} {
		f := newFixture(t)
		_, old := paths(f.project("app"))
		outside := f.base + "/outside"
		write(t, outside+"/sub/precious", "keep me")
		must(t, os.Chmod(outside, 0o755), os.Chmod(outside+"/sub", 0o755))
		before := f.snapshot(outside)
		f.beforeRemoval(func() {
			atLook(t, old+"/debug", look, func() {
				must(t, os.Rename(old+"/debug", f.base+"/away"), os.Symlink(outside, old+"/debug"))
			})
		})
		if err := f.apply(); err == nil || !strings.Contains(err.Error(), old+"/debug was added or changed") {
			t.Errorf("look %d: err = %v", look, err)
		}
		f.assertUnchanged("the outside folder", outside, before)
		if link, _ := os.Readlink(old + "/debug"); link != outside {
			t.Errorf("look %d: the link was removed", look)
		}
	}
}

func TestRemoval_FolderReplacedBeforeItIsOpened(t *testing.T) {
	base := t.TempDir()
	folder := filepath.Join(base, "folder")
	must(t, os.Mkdir(folder, 0o755))
	found, err := os.Lstat(folder)
	must(t, err)
	must(t, os.Rename(folder, folder+"-away"))
	write(t, filepath.Join(folder, "keep"), "in another folder")
	parent, err := os.OpenRoot(base)
	must(t, err)
	defer func() { _ = parent.Close() }()
	var late changed
	if err := (removal{root: folder, dev: inodeOf(found).dev}).folder(parent, folder, found); !errors.As(err, &late) {
		t.Errorf("err = %v", err)
	}
	if !exists(filepath.Join(folder, "keep")) {
		t.Error("the other folder was emptied")
	}
}

// A mount that appears during the last comparison is found only by a check that comes after it.
func TestApply_MountsAreCheckedBetweenComparisonAndRemoval(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	want := f.snapshot(target)
	mounted := false
	f.beforeRemoval(func() { atLook(t, old+"/debug", 1, func() { mounted = true }) })
	f.below = func(path string) ([]mount.Point, error) {
		if mounted && path == old {
			return []mount.Point{{Path: old + "/debug"}}, nil
		}
		return nil, nil
	}
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), "something is mounted at "+old+"/debug") {
		t.Errorf("err = %v", err)
	}
	f.assertUnchanged("the original", old, want)
	f.assertNoSuccess()
}

func TestApply_FoldersAreFlushedChildrenFirstAndFinished(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	source := map[string]fs.FileInfo{}
	must(t, filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			rel, _ := filepath.Rel(target, path)
			source[rel], err = d.Info()
		}
		return err
	}))
	data := filepath.Join(f.staged("app"), stagedData)
	var flushed []string
	before := fsync
	t.Cleanup(func() { fsync = before })
	fsync = func(file *os.File) error {
		info, err := file.Stat()
		must(t, err)
		if rel, err := filepath.Rel(data, file.Name()); err == nil && info.IsDir() {
			if was := source[rel]; was == nil || info.Mode() != was.Mode() || !info.ModTime().Equal(was.ModTime()) {
				t.Errorf("%s was flushed before it had its mode and time", rel)
			}
			flushed = append(flushed, rel)
		}
		return before(file)
	}
	f.step = func(name string) {
		if name != "copied" {
			return
		}
		if !slices.Equal(slices.Sorted(slices.Values(flushed)), slices.Sorted(maps.Keys(source))) {
			t.Errorf("flushed %v", flushed)
		}
		for i, path := range flushed {
			if path != "." && !slices.Contains(flushed[i:], filepath.Dir(path)) {
				t.Errorf("%s was flushed after the folder it is in: %v", path, flushed)
			}
		}
	}
	must(t, f.apply())
	if len(flushed) != 4 {
		t.Errorf("flushed %d folders, want 4", len(flushed))
	}
}

// /dev is a mount of a type that is never allowed on Linux, and a dry run only reads.
func TestRun_ChecksTheFileSystemOnLinux(t *testing.T) {
	f := newFixture(t)
	f.project("app")
	d := f.cfg.Destinations["external"]
	d.Root, d.RustTargets = "/dev", "/dev/diskmap-missing"
	f.cfg.Destinations["external"] = d
	err := Run(f.cfg, []string{f.src}, false, &f.out)
	if refused := err != nil && strings.Contains(err.Error(), "must be ext4, xfs or btrfs"); refused != (runtime.GOOS == "linux") || !refused && err != nil {
		t.Errorf("err = %v", err)
	}
}

// Files, because os.Rename refuses a folder that exists but replaces a file.
func TestRename_NeverReplaces(t *testing.T) {
	f := newFixture(t)
	from, to := filepath.Join(f.ext, "from"), filepath.Join(f.ext, "to")
	write(t, from, "new")
	write(t, to, "old")
	err := f.rename(from, to)
	if data, _ := os.ReadFile(to); !errors.Is(err, fs.ErrExist) || string(data) != "old" || !exists(from) {
		t.Errorf("err = %v, and the file has %q", err, data)
	}
}

func TestApply_WhatCannotBeCheckedIsNotMovable(t *testing.T) {
	broken := errors.New("can't be read")
	real := identity
	for name, breakIt := range map[string]func(f *fixture){
		"no creation time": func(*fixture) { identity = func(string) (uint64, int64, error) { return 0, 0, refusal("no time") } },
		"no identity":      func(*fixture) { identity = func(string) (uint64, int64, error) { return 0, 0, broken } },
		"no mount list":    func(f *fixture) { f.below = func(string) ([]mount.Point, error) { return nil, broken } },
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { identity = real })
			f := newFixture(t)
			f.project("app")
			before := f.snapshot(f.src)
			breakIt(f)
			f.step = func(string) { t.Error("a move was started") }
			if err := f.apply(); err == nil {
				t.Error("the real run went on")
			}
			f.out.Reset()
			must(t, f.run([]string{f.src}, false))
			if out := f.out.String(); !strings.Contains(out, "can't be moved: ") || !strings.Contains(out, "0 target folders to move") {
				t.Errorf("dry run:\n%s", out)
			}
			f.assertUnchanged("the project", f.src, before)
		})
	}
}
