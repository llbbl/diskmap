package doctor

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/llbbl/diskmap/internal/mount"
)

// snapshot records everything about a tree except access times, which any listing may update.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var body []byte
		if info.Mode().IsRegular() {
			if body, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		st := info.Sys().(*syscall.Stat_t)
		got[path] = fmt.Sprint(st.Ino, st.Nlink, info.Mode(), info.Size(), st.Mtimespec, st.Ctimespec, string(body))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRun_ChangesNothing(t *testing.T) {
	base := t.TempDir()
	conf := filepath.Join(base, "conf", "config.toml")
	drive := filepath.Join(base, "drive")
	write(t, filepath.Join(base, "data", "moves.jsonl"), "{}\n")
	write(t, filepath.Join(base, "scan", "sub", "file"), "content")
	write(t, filepath.Join(drive, "file"), "content")
	write(t, conf, fmt.Sprintf("data_dir = %q\n[scan]\nroots = [%q]\n[destinations.ext]\nroot = %q\nrust_targets = %q\n",
		filepath.Join(base, "data"), filepath.Join(base, "scan"), drive, filepath.Join(drive, "new", "rust")))
	t.Setenv("HOME", base)
	t.Setenv("DISKMAP_CONFIG", conf)

	// A temporary folder is never a mount point, so the second run says it is one to reach the later checks.
	connected := system()
	connected.Volume = func(path string) (Volume, error) {
		v, err := volume(path)
		v.Mounted = v.Mounted || path == drive
		return v, err
	}
	for name, tc := range map[string]struct {
		probes Probes
		want   []string
	}{
		"leftover folder": {system(), []string{"is not a connected drive"}},
		"connected drive": {connected, []string{drive + " looks writable", "rust is inside root, on the same volume"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := snapshot(t, base)
			var out bytes.Buffer
			run(&out, tc.probes)
			if after := snapshot(t, base); !maps.Equal(before, after) {
				t.Errorf("the run changed the tree\nbefore: %v\nafter:  %v", before, after)
			}
			for _, want := range append(tc.want, "separate files", filepath.Join(base, "scan")+" can be listed") {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in\n%s", want, &out)
				}
			}
		})
	}
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	empty := filepath.Join(dir, "empty")
	closed := filepath.Join(dir, "closed")
	unsearchable := filepath.Join(dir, "unsearchable")
	write(t, file, "x")
	for path, mode := range map[string]os.FileMode{empty: 0o755, closed: 0, unsearchable: 0o600} {
		if err := os.Mkdir(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]error{
		dir: nil, empty: nil, file: syscall.ENOTDIR, closed: syscall.EACCES, unsearchable: syscall.EACCES, filepath.Join(dir, "nope"): syscall.ENOENT,
	} {
		if err := list(path); !errors.Is(err, want) {
			t.Errorf("list(%s) = %v, want %v", path, err, want)
		}
	}
}

func TestWritable(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := writable(dir); err != nil {
		t.Error(err)
	}
	if err := writable(locked); !errors.Is(err, syscall.EACCES) {
		t.Errorf("read-only folder: %v", err)
	}
}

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

func TestResolve(t *testing.T) {
	base, err := resolve(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base.Path, "Real")
	link := filepath.Join(base.Path, "link")
	broken := filepath.Join(base.Path, "broken")
	err = errors.Join(os.Mkdir(dir, 0o755), os.Symlink(dir, link), os.Symlink(filepath.Join(base.Path, "gone"), broken))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, link, filepath.Join(link, "new", "rust")} {
		if got, err := resolve(path); err != nil || got.Path != dir || got.Device != base.Device {
			t.Errorf("resolve(%s) = %+v, %v, want %s", path, got, err, dir)
		}
	}
	if got, err := resolve(broken); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("broken link: %+v, %v", got, err)
	}
}

func TestSameFile(t *testing.T) {
	dir := t.TempDir()
	file, link, other := filepath.Join(dir, "file"), filepath.Join(dir, "link"), filepath.Join(dir, "other")
	write(t, file, "x")
	write(t, other, "x")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{file: true, link: true, other: false, filepath.Join(dir, "nope"): false} {
		if got, err := sameFile(file, path); err != nil || got != want {
			t.Errorf("sameFile(%s) = %v, %v, want %v", path, got, err, want)
		}
	}
}
