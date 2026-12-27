package doctor

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/llbbl/diskmap/internal/mount"
)

var volume = mount.Lookup

// system returns the probes that ask macOS.
func system() Probes {
	return Probes{
		Timeout:        5 * time.Second,
		List:           list,
		Writable:       writable,
		Volume:         volume,
		Resolve:        resolve,
		SameFile:       sameFile,
		FullDiskAccess: openPrivacyDatabase,
	}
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
	f, err := os.Open(path)
	if err != nil {
		return Location{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Location{}, err
	}
	// EvalSymlinks would keep the letter case it was given, so equal folders could look different.
	var buf [1024]byte // MAXPATHLEN, which F_GETPATH requires
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return Location{}, errno
	}
	return Location{Path: string(buf[:bytes.IndexByte(buf[:], 0)]), Device: device(info)}, nil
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

func device(info os.FileInfo) int32 {
	return info.Sys().(*syscall.Stat_t).Dev
}
