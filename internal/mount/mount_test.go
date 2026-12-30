package mount

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestLookup(t *testing.T) {
	dir := t.TempDir()
	if v, err := Lookup(dir); err != nil || v.Mounted || v.MountPoint == "" || v.FileSystem == "" || v.Device == 0 || v.Total == 0 || v.Free == 0 || v.Free > v.Total {
		t.Errorf("plain folder: %+v, %v", v, err)
	}
	if v, err := Lookup("/dev"); err != nil || !v.Mounted || v.MountPoint != "/dev" || v.FileSystem == "" || v.UUID != "" {
		t.Errorf("/dev: %+v, %v", v, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/dev", link); err != nil {
		t.Fatal(err)
	}
	if v, err := Lookup(link); err != nil || v.Mounted || v.MountPoint != "/dev" {
		t.Errorf("link to /dev: %+v, %v", v, err)
	}
	if _, err := Lookup(dir + "/none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing folder: %v", err)
	}
}

func TestLookup_LocalVolumeCanRenameWithoutReplacing(t *testing.T) {
	v, err := Lookup(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if v, err = Lookup(v.MountPoint); err != nil {
		t.Fatal(err)
	}
	if !v.Local || v.FileSystem != "apfs" && v.FileSystem != "ext4" {
		t.Skipf("the temp folder is on %s", v.FileSystem)
	}
	if v.NoRenameExcl || v.NoHardLinks {
		t.Errorf("%+v", v)
	}
}

func TestCanonical(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want, link := filepath.Join(base, "a folder"), filepath.Join(base, "link")
	if err := errors.Join(os.MkdirAll(want+"/sub", 0o755), os.Symlink("a folder", link), os.Symlink("none", base+"/broken")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{want: want, link: want, link + "/sub/": want + "/sub", link + "/sub/..": want, "/": "/"} {
		if got, err := Canonical(path); err != nil || got != want {
			t.Errorf("Canonical(%q) = %q, %v, want %q", path, got, err, want)
		}
	}
	for _, path := range []string{base + "/none", base + "/broken"} {
		if got, err := Canonical(path); got != "" || !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Canonical(%q) = %q, %v", path, got, err)
		}
	}
}

func TestBelow_PlainFolder(t *testing.T) {
	if got, err := Below(t.TempDir()); err != nil || len(got) != 0 {
		t.Errorf("%+v, %v", got, err)
	}
}
