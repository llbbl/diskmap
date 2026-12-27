package walk

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
)

// macOS joins its read-only system volume and this one with firmlinks, so most of what is on
// it, such as /Users, has a second path that doesn't look like a link.
const dataVolume = "/System/Volumes/Data"

// alias returns the other path of the same file, or "" if it has none.
func alias(path string) string {
	other, ok := strings.CutPrefix(path, dataVolume+"/")
	if ok {
		other = "/" + other
	} else {
		other = filepath.Join(dataVolume, path)
	}
	// If path doesn't exist, the closest folder above it decides.
	for a, b := path, other; ; a, b = filepath.Dir(a), filepath.Dir(b) {
		var sa, sb unix.Stat_t
		if err := lstat(a, &sa); err != nil {
			if gone(err) && a != "/" {
				continue
			}
			return ""
		}
		if lstat(b, &sb) == nil && idOf(&sa) == idOf(&sb) {
			return other
		}
		return ""
	}
}

// stored returns the path of a folder in the letter case that is on disk, so that every scan
// of it records the same path.
func stored(path string) string {
	dir, err := openDir(path)
	if err != nil {
		return path
	}
	defer func() { _ = dir.Close() }()
	var buf [1024]byte // MAXPATHLEN, which F_GETPATH requires
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, dir.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	// It can also answer with the folder's other path.
	if found := string(buf[:max(0, bytes.IndexByte(buf[:], 0))]); errno == 0 && strings.EqualFold(found, path) {
		return found
	}
	return path
}

// duplicate reports whether a scan of root also reaches the folder at path by its other
// path. Only the data volume's own path is skipped, so every scan makes the same choice.
func duplicate(root, path string) bool {
	if config.Within(dataVolume, root) || !strings.HasPrefix(path, dataVolume+"/") {
		return false
	}
	other := alias(path)
	return other != "" && config.Within(root, other)
}

// virtual reports whether path is on a filesystem that holds no stored data.
func virtual(path string, _ bool) bool {
	var st unix.Statfs_t
	if retry(func() error { return unix.Statfs(path, &st) }) != nil {
		return false
	}
	name := unix.ByteSliceToString(st.Fstypename[:])
	return name == "devfs" || name == "autofs"
}

// placeholder reports whether listing a folder would first download it from a cloud service.
func placeholder(st *unix.Stat_t) bool { return st.Flags&unix.SF_DATALESS != 0 }

// systemFolders belong to macOS. Some folders in them can't be read even with Full Disk Access.
var systemFolders = []string{"/private", "/System", "/Library", "/Volumes/.timemachine", "/.DocumentRevisions-V100",
	"/.Spotlight-V100", "/.TemporaryItems", "/.Trashes", "/.fseventsd"}

// protected reports whether err is no surprise, because path is in a system folder that keeps users
// out. It is a surprise if the user asked to scan that system folder.
func protected(root, path string, err error) bool {
	if !denied(err) {
		return false
	}
	short := func(path string) string {
		if rest, ok := strings.CutPrefix(path+"/", dataVolume+"/"); ok {
			return filepath.Clean("/" + rest)
		}
		return path
	}
	return slices.ContainsFunc(systemFolders, func(dir string) bool {
		return config.Within(dir, short(path)) && !config.Within(dir, short(root))
	})
}
