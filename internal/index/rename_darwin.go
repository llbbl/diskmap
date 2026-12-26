package index

import "golang.org/x/sys/unix"

const (
	renameExcl = unix.RENAME_EXCL
	renameSwap = unix.RENAME_SWAP
)

// sysRename returns ENOTSUP if the filesystem doesn't support the flag.
func sysRename(from, to string, flag uint32) error {
	return unix.RenamexNp(from, to, flag)
}
