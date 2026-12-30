// Package mount looks up the volume that a path is on. It changes nothing.
package mount

import (
	"fmt"
	"os"
)

// Volume describes the volume a path is on.
type Volume struct {
	Mounted     bool   // the path itself is the top folder of the volume
	MountPoint  string // where the volume is mounted, empty if unknown
	FileSystem  string // empty if unknown
	Local       bool
	UUID        string // empty if the volume doesn't report one
	UUIDUnknown bool   // this system can't read UUIDs, so an empty one doesn't show that it is the same volume
	Device      uint64
	Free, Total uint64

	// What the volume says it can't do: rename without replacing, and hard links. False can also mean unknown, as
	// always on Linux and if Mounted is false.
	NoRenameExcl, NoHardLinks bool
}

// Point is a place where a file system, or a folder of one, is mounted.
type Point struct {
	ID         int
	Path       string
	FileSystem string
}

// Canonical returns the path of an existing file or folder without links, as the system spells it.
// Something else can take that path after the call. If the folder is removed during the call, only Linux is sure to return an error.
func Canonical(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }() // it was only opened
	found, err := pathOf(f)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", path, err)
	}
	return found, nil
}
