package transfer

import (
	"errors"
	"fmt"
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

// openLink opens a symlink itself, only to change its owner and times.
func openLink(dir *os.File, name string) (*os.File, error) {
	var n int
	if err := walk.Retry(func() (err error) {
		n, err = unix.Openat(fd(dir), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	}); err != nil {
		return nil, fmt.Errorf("open %q: %w", name, err)
	}
	return os.NewFile(uintptr(n), name), nil
}

// setOwner changes only the open item, whatever its name leads to by now.
func setOwner(f *os.File, uid, gid int) error {
	return unix.Fchownat(fd(f), "", uid, gid, unix.AT_EMPTY_PATH)
}

// setTimes changes only the open item, like setOwner. It needs Linux 5.8.
func setTimes(f *os.File, accessed, modified unix.Timespec) error {
	return unix.UtimesNanoAt(fd(f), "", []unix.Timespec{accessed, modified}, unix.AT_EMPTY_PATH)
}

// born returns the creation time, because the number of a deleted file is soon used again. An empty
// name means the open item itself.
func born(dir int, name string) (int64, error) {
	created, _, err := details(dir, name, nil)
	return created.Nano(), err
}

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

// cloneID is always 0, for unknown. Linux has no such number for a file.
func cloneID(*os.File) uint64 { return 0 }
