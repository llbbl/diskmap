package walk

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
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

// duplicate reports whether a scan of root also reaches the folder at path by its other
// path. Only the data volume's own path is skipped, so every scan makes the same choice.
func duplicate(root, path string) bool {
	return root == "/" && strings.HasPrefix(path, dataVolume+"/") && alias(path) != ""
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
