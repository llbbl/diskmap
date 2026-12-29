package mount

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// list replaces the list of mounts for one test.
func list(t *testing.T, table string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	before := mountinfo
	mountinfo = path
	t.Cleanup(func() { mountinfo = before })
}

func idOf(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	p, err := pointOf(f)
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func TestLookup_ByMountID(t *testing.T) {
	dir, err := Canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	here, dev := idOf(t, dir), idOf(t, "/dev")
	list(t, fmt.Sprintf(`%d 1 8:1 /data %s rw - ext4 /dev/sda1 rw
%d 1 0:5 / / rw - btrfs /dev/sda2 rw
999999999 1 0:6 / /dev rw - tmpfs tmpfs rw
`, here, dir, dev))
	if v, err := Lookup(dir); err != nil || v.Mounted || v.MountPoint != dir || v.FileSystem != "ext4" || !v.Local || !v.UUIDUnknown {
		t.Errorf("bind mount of the same device: %+v, %v", v, err)
	}
	if v, err := Lookup("/dev"); err != nil || v.Mounted || v.MountPoint != "/" || v.FileSystem != "btrfs" {
		t.Errorf("a device of its own, but not mounted there: %+v, %v", v, err)
	}
}

func TestLookup_UnknownMount(t *testing.T) {
	dir := t.TempDir()
	list(t, table)
	mountinfo += ".none"
	if v, err := Lookup(dir); err == nil || errors.Is(err, fs.ErrNotExist) || v != (Volume{}) {
		t.Errorf("no list: %+v, %v", v, err)
	}
	if _, err := Below(dir); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no list: %v", err)
	}
	list(t, "999999999 1 8:1 / / rw - ext4 /dev/sda1 rw\n")
	if v, err := Lookup(dir); err == nil || v != (Volume{}) {
		t.Errorf("not in the list: %+v, %v", v, err)
	}
}

func TestBelow(t *testing.T) {
	base, err := Canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Mkdir(base+"/source", 0o755), os.Symlink("source", base+"/link")); err != nil {
		t.Fatal(err)
	}
	list(t, fmt.Sprintf(`30 1 8:1 / / rw - ext4 /dev/sda1 rw
31 30 8:1 /home/me/x %[1]s/source/sub rw - ext4 /dev/sda1 rw
32 30 8:1 /home/me/x %[1]s/source2 rw - ext4 /dev/sda1 rw
`, base))
	want := Point{31, base + "/source/sub", "ext4"}
	for _, path := range []string{base + "/source", base + "/link"} {
		if got, err := Below(path); err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("Below(%q) = %+v, %v", path, got, err)
		}
	}
	if _, err := Below(base + "/none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing folder: %v", err)
	}
}

func TestPathOf_RemovedFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if path, err := pathOf(f); err == nil {
		t.Errorf("pathOf = %q", path)
	}
}
