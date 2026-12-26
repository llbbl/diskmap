package index

import (
	"errors"

	"golang.org/x/sys/unix"
)

const (
	renameExcl = unix.RENAME_NOREPLACE
	renameSwap = unix.RENAME_EXCHANGE
)

// sysRename returns ENOTSUP if the filesystem doesn't support the flag.
func sysRename(from, to string, flag uint32) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, uint(flag))
	// Linux reports a missing flag as EINVAL, and kernels before 3.15 lack the call.
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return unix.ENOTSUP
	}
	return err
}
