package transfer

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/walk"
)

// Linux gives symlinks no user attributes and can't open them for reading.
const (
	linkFlag       = 0
	linkAttributes = false
)

// renameNew never replaces anything. It returns ENOTSUP if the filesystem can't promise that.
func renameNew(from int, name string, to int, newName string) error {
	err := unix.Renameat2(from, name, to, newName, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return unix.ENOTSUP
	}
	return err
}

// uncached drops what the cache has of a file. Only flushed data can be dropped.
func uncached(f *os.File) error { return unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED) }

// details returns the creation time and the flags of an item, zero if the system doesn't know them.
func details(dir int, name string, _ *unix.Stat_t) (created unix.Timespec, flags uint32, err error) {
	var st unix.Statx_t
	err = walk.Retry(func() error {
		return unix.Statx(dir, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_EMPTY_PATH, unix.STATX_BTIME, &st)
	})
	if errors.Is(err, unix.ENOSYS) {
		return created, 0, nil
	}
	if st.Mask&unix.STATX_BTIME != 0 {
		created = unix.NsecToTimespec(st.Btime.Sec*1e9 + int64(st.Btime.Nsec))
	}
	return created, uint32(st.Attributes) & (unix.STATX_ATTR_IMMUTABLE | unix.STATX_ATTR_APPEND | unix.STATX_ATTR_NODUMP), err
}

func bySystem(string) bool { return false }

// mustKeep is false for ACLs, capabilities and security labels, whose loss is only noted.
func mustKeep(attr string) bool { return strings.HasPrefix(attr, "user.") }

// setCreated does nothing, because Linux has no call for it.
func setCreated(*os.File, unix.Timespec) error { return nil }

// hasACL is false, because an ACL is an attribute here.
func hasACL(*os.File) (bool, error) { return false, nil }
