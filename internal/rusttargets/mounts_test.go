package rusttargets

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
)

// otherDevice makes the folders that match look like they are on another volume, for one test.
func otherDevice(t *testing.T, match func(path string) bool) {
	t.Helper()
	before := device
	device = func(path string, info fs.FileInfo) uint64 {
		if match(path) {
			return before(path, info) + 1
		}
		return before(path, info)
	}
	t.Cleanup(func() { device = before })
}

func TestApply_AnotherVolumeInTargetIsRefused(t *testing.T) {
	for _, inside := range []string{"", "/debug/deps"} {
		t.Run("target"+inside, func(t *testing.T) {
			f := newFixture(t)
			target, _ := paths(f.project("app"))
			before := f.snapshot(f.src)
			mounted := true
			otherDevice(t, func(path string) bool { return mounted && path == target+inside })
			f.step = func(string) { t.Error("a move was started") }

			if err := f.apply(); err == nil || !strings.Contains(err.Error(), target+inside+" is on another volume") {
				t.Errorf("err = %v", err)
			}
			must(t, f.run([]string{f.src}, false))
			if out := f.out.String(); !strings.Contains(out, "can't be moved: "+target+inside) || !strings.Contains(out, "0 target folders to move") {
				t.Errorf("dry run:\n%s", out)
			}
			mounted = false
			f.assertUnchanged("the project", f.src, before)
			if exists(f.staged("app")) || exists(filepath.Join(f.dest.RustTargets, "app")) {
				t.Error("something was copied")
			}
		})
	}
}

func TestApply_VolumeMountedDuringMoveKeepsOriginal(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	want := f.snapshot(target)
	mounted, n := false, 0
	otherDevice(t, func(path string) bool { return mounted && path == old+"/debug/deps" })
	f.step = func(name string) {
		if name == "logged" {
			n++
			mounted = n == 2
		}
	}
	err := f.apply()
	mounted = false
	if err == nil || !strings.Contains(err.Error(), "both kept") || strings.Contains(err.Error(), "delete") {
		t.Errorf("err = %v", err)
	}
	f.assertUnchanged("the original", old, want)
	f.assertNoSuccess()

	f.step = func(string) {}
	must(t, f.apply())
	f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
}

// The volume appears after the first look at the tree, when the removal has begun.
func TestRemoveTree_NeverEntersAnotherVolume(t *testing.T) {
	root := filepath.Join(t.TempDir(), "old")
	inside := filepath.Join(root, "a", "mounted")
	write(t, filepath.Join(inside, "keep"), "not part of the tree")
	looks := 0
	otherDevice(t, func(path string) bool {
		if path == inside {
			looks++
		}
		return path == inside && looks > 1
	})
	var refused refusal
	if err := removeTree(root, nil); !errors.As(err, &refused) {
		t.Errorf("err = %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(inside, "keep")); string(data) != "not part of the tree" {
		t.Error("a file on the other volume was removed")
	}
}

func TestApply_MountBelowIsRefused(t *testing.T) {
	broken := errors.New("the list of mounts could not be read")
	for name, tc := range map[string]struct {
		dieAt string // an earlier run, so that there is something to check
		at    func(f *fixture, old string) string
		err   error
	}{
		"target":          {at: func(_ *fixture, old string) string { return strings.TrimSuffix(old, oldSuffix) }},
		"interrupted":     {dieAt: "copied", at: func(_ *fixture, old string) string { return old }},
		"staging entry":   {dieAt: "copied", at: func(f *fixture, _ string) string { return f.staged("app") }},
		"copy":            {dieAt: "placed", at: func(f *fixture, _ string) string { return f.dest.RustTargets + "/app" }},
		"linked":          {dieAt: "linked", at: func(_ *fixture, old string) string { return old }},
		"unknown":         {at: func(_ *fixture, old string) string { return strings.TrimSuffix(old, oldSuffix) }, err: broken},
		"unknown, linked": {dieAt: "linked", at: func(_ *fixture, old string) string { return old }, err: broken},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			if tc.dieAt != "" {
				f.dieAt(tc.dieAt, 1)
			}
			at := tc.at(f, old)
			f.below = func(path string) ([]mount.Point, error) {
				if path != at {
					return nil, nil
				} else if tc.err != nil {
					return nil, tc.err
				}
				return []mount.Point{{Path: at + "/debug"}}, nil
			}
			f.step = func(string) { t.Error("the move went on") }
			before := f.snapshot(f.src)
			copied, _, _ := scan(f.dest.RustTargets)
			err := f.apply()
			if tc.err != nil && !errors.Is(err, tc.err) || tc.err == nil && (err == nil || !strings.Contains(err.Error(), "something is mounted at "+at+"/debug")) {
				t.Errorf("err = %v", err)
			}
			f.assertUnchanged("the project", f.src, before)
			if tc.dieAt != "" {
				f.assertUnchanged("the drive", f.dest.RustTargets, copied)
			} else if made, _ := filepath.Glob(f.dest.RustTargets + "/*"); len(made) > 0 {
				t.Errorf("something was copied: %v", made)
			}
			f.assertNoSuccess()

			f.below, f.step = mount.Below, func(string) {}
			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

// The mount appears after the check at the start, so only the one before the removal finds it.
func TestApply_MountBeforeRemovalKeepsOriginal(t *testing.T) {
	for name, tc := range map[string]struct {
		step string
		n    int
		at   func(f *fixture, old string) string
	}{
		"in the original": {"logged", 2, func(_ *fixture, old string) string { return old }},
		"in the copy":     {"logged", 2, func(f *fixture, _ string) string { return f.dest.RustTargets + "/app" }},
		"in staging":      {"logged", 2, func(f *fixture, _ string) string { return f.staged("app") }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			at, n := "", 0
			f.step = func(name string) {
				if name == tc.step {
					if n++; n == tc.n {
						at = tc.at(f, old)
					}
				}
			}
			f.below = func(path string) ([]mount.Point, error) {
				if path == at {
					return []mount.Point{{Path: at + "/debug"}}, nil
				}
				return nil, nil
			}
			if err := f.apply(); err == nil || !strings.Contains(err.Error(), "something is mounted at "+at+"/debug") {
				t.Errorf("err = %v", err)
			}
			f.assertUnchanged("the original", old, want)
			f.assertNoSuccess()

			f.below, f.step = mount.Below, func(string) {}
			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

func TestApply_FailedFlushRestoresOriginal(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	want := f.snapshot(target)
	before := fsync
	t.Cleanup(func() { fsync = before })
	fsync = func(file *os.File) error {
		if filepath.Base(file.Name()) == "deps" {
			return syscall.EIO
		}
		return before(file)
	}
	if err := f.apply(); !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), "restored") {
		t.Errorf("err = %v", err)
	}
	f.assertUnchanged("the original", target, want)
	f.assertNoSuccess()
}

func TestCheckFileSystem(t *testing.T) {
	for _, name := range []string{"ext4", "xfs", "btrfs"} {
		if err := checkFileSystem("/mnt/archive", name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"", "ext3", "tmpfs", "overlay", "nfs4", "cifs", "exfat", "vfat", "fuse.sshfs", "fuseblk"} {
		if err := checkFileSystem("/mnt/archive", name); err == nil || !strings.Contains(err.Error(), `"`+name+`"`) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestApply_NoSafeRenameRestoresOriginal(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	want := f.snapshot(target)
	f.rename = func(from, to string) error { return &os.LinkError{Op: "rename", Old: from, New: to, Err: unix.ENOTSUP} }
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), "without the risk of replacing") || !strings.Contains(err.Error(), "restored") {
		t.Errorf("err = %v", err)
	}
	f.assertUnchanged("the original", target, want)
	if exists(filepath.Join(f.dest.RustTargets, "app")) {
		t.Error("the copy was put in place")
	}
}

type fakeInfo struct {
	fs.FileInfo
	st syscall.Stat_t
}

func (i fakeInfo) Sys() any { return &i.st }

func TestInodeOf_TellsDevicesApart(t *testing.T) {
	if a, b := inodeOf(fakeInfo{st: syscall.Stat_t{Dev: 1, Ino: 256}}), inodeOf(fakeInfo{st: syscall.Stat_t{Dev: 2, Ino: 256}}); a == b {
		t.Errorf("the same number on two devices counts as one file: %v", a)
	}
}
