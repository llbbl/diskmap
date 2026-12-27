package walk

import (
	"os"

	"golang.org/x/sys/unix"
)

// These are for packages that check files as they are now, by the same rules as a scan.

// Alias returns the other path of the same file, or "" if it has none. Only macOS has them.
func Alias(path string) string { return alias(path) }

// Placeholder reports whether the contents would first be downloaded from a cloud service.
func Placeholder(st *unix.Stat_t) bool { return placeholder(st) }

// OpenDir opens a folder, but not a link to one. The path can have any length.
func OpenDir(path string) (*os.File, error) { return openDir(path) }

// Retry repeats a call that a signal interrupted.
func Retry(call func() error) error { return retry(call) }

// Gone reports whether err means that a path leads to nothing.
func Gone(err error) bool { return gone(err) }
