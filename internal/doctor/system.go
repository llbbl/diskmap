package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/llbbl/diskmap/internal/mount"
)

var volume = mount.Lookup

// system returns the probes that ask the real system.
func system() Probes {
	return Probes{
		Linux:          runtime.GOOS == "linux",
		Timeout:        5 * time.Second,
		List:           list,
		Writable:       writable,
		Volume:         volume,
		Resolve:        resolve,
		SameFile:       sameFile,
		FullDiskAccess: openPrivacyDatabase,
		Readlink:       os.Readlink,
		Follow: func(path string) error {
			_, err := os.Stat(path)
			return err
		},
		Excluded: func(ctx context.Context, paths []string) ([]byte, error) {
			out, err := excludedCommand(ctx, paths).Output()
			if err != nil {
				return nil, fmt.Errorf("tmutil: %w", err)
			}
			return out, nil
		},
	}
}

// excludedCommand needs absolute paths, because the tool would take one with a leading "-" for an option.
func excludedCommand(ctx context.Context, paths []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/usr/bin/tmutil", append([]string{"isexcluded", "-X"}, paths...)...)
	cmd.WaitDelay = time.Second
	return cmd
}

func list(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	const searchOK = 1 // X_OK: without it the names can be read but nothing in dir can be opened
	return syscall.Access(dir, searchOK)
}

func writable(path string) error {
	const writeOK = 2 // W_OK, which package syscall doesn't define
	return syscall.Access(path, writeOK)
}

func resolve(path string) (Location, error) {
	// Lstat, so that a link to a missing folder is an error and not a folder still to be made.
	for {
		_, err := os.Lstat(path)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
			return Location{}, err
		}
		path = filepath.Dir(path)
	}
	// EvalSymlinks would keep the letter case it was given, so equal folders could look different.
	found, err := mount.Canonical(path)
	if err != nil {
		return Location{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return Location{}, err
	}
	st := info.Sys().(*syscall.Stat_t)
	at := Location{Path: found, Device: uint64(st.Dev), Inode: st.Ino}
	if info.Mode().IsRegular() {
		at.Links = uint64(st.Nlink)
	}
	return at, nil
}

func sameFile(a, b string) (bool, error) {
	var infos [2]os.FileInfo
	for i, path := range []string{a, b} {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		infos[i] = info
	}
	return os.SameFile(infos[0], infos[1]), nil
}

// openPrivacyDatabase opens a file that macOS lets an app open only with Full Disk Access. It
// reads nothing. The home folder has one too, but not on every Mac.
func openPrivacyDatabase() error {
	f, err := os.Open("/Library/Application Support/com.apple.TCC/TCC.db")
	if err != nil {
		return err
	}
	return f.Close()
}
