package doctor

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/llbbl/diskmap/internal/mount"
)

func TestVolume(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/dev", link); err != nil {
		t.Fatal(err)
	}
	// /dev is always its own volume on macOS, and it has no UUID.
	if v, err := volume("/dev"); err != nil || !v.Mounted || v.MountPoint != "/dev" || v.FileSystem != "devfs" || v.UUID != "" {
		t.Errorf("/dev: %+v, %v", v, err)
	}
	if v, err := volume(link); err != nil || v.Mounted || v.MountPoint != "/dev" {
		t.Errorf("link to a volume: %+v, %v", v, err)
	}
	if v, err := volume(dir); err != nil || v.Mounted || !v.Local || v.Total == 0 || v.Free == 0 || v.Free > v.Total {
		t.Errorf("plain folder: %+v, %v", v, err)
	}
	if _, err := volume(filepath.Join(dir, "nope")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing folder: %v", err)
	}
}

func TestVolumeUUID_MatchesDiskutil(t *testing.T) {
	out, err := exec.Command("diskutil", "info", "/").Output()
	if err != nil {
		t.Skip("diskutil:", err)
	}
	got := mount.UUID("/")
	if got == "" || !regexp.MustCompile(`Volume UUID:\s+`+got+`\s`).Match(out) {
		t.Errorf("UUID = %q, diskutil says\n%s", got, out)
	}
}

func TestSystem_IsNotLinux(t *testing.T) {
	if system().Linux {
		t.Error("doctor would run the checks for Linux")
	}
}
