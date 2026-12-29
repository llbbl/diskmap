package mount

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

var mountinfo = "/proc/self/mountinfo" // tests replace it

// Lookup describes the volume that path is on. It doesn't follow a link at path to tell whether it is mounted.
func Lookup(path string) (Volume, error) {
	var st syscall.Statfs_t
	// This only mounts a drive that is set to be mounted on first use. Its numbers can be those of the disk below.
	if err := syscall.Statfs(path, &st); err != nil {
		return Volume{}, &os.PathError{Op: "statfs", Path: path, Err: err}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return Volume{}, err
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return Volume{}, err
	}
	f, err := os.OpenFile(path, unix.O_PATH, 0) // which needs no permission to read it
	if err != nil {
		return Volume{}, err
	}
	defer func() { _ = f.Close() }() // it was only opened
	at, err := pathOf(f)
	if err != nil {
		return Volume{}, fmt.Errorf("resolve %q: %w", path, err)
	}
	on, err := pointOf(f)
	if err != nil {
		return Volume{}, fmt.Errorf("find the mount of %q: %w", path, err)
	}
	if err := syscall.Fstatfs(int(f.Fd()), &st); err != nil {
		return Volume{}, &os.PathError{Op: "statfs", Path: path, Err: err}
	}
	return Volume{
		// A btrfs subvolume has a device of its own without being mounted, and a bind mount can have that of its parent.
		Mounted:     info.IsDir() && device(info) != device(parent) && on.Path == at,
		MountPoint:  on.Path,
		FileSystem:  on.FileSystem,
		Local:       local(on.FileSystem),
		UUIDUnknown: true,
		Device:      device(info),
		Free:        st.Bavail * uint64(st.Frsize),
		Total:       st.Blocks * uint64(st.Frsize),
	}, nil
}

// Below returns the mounts at or below path, also bind mounts of the same file system and mounts that others hide.
// A missing path is an error here, but not on macOS. What is at path, and the mounts there, can change after the call.
func Below(path string) ([]Point, error) {
	path, err := Canonical(path)
	if err != nil {
		return nil, err
	}
	points, err := readPoints()
	return under(points, path), err
}

// readPoints and the functions below don't wrap errors from /proc, because callers would take a missing file there for
// a missing drive.
func readPoints() ([]Point, error) {
	table, err := settled(func() ([]byte, error) { return os.ReadFile(mountinfo) })
	if err != nil {
		return nil, fmt.Errorf("the list of mounts could not be read: %v", err)
	}
	return parsePoints(string(table))
}

// pointOf goes by the mount ID, because with mounts on top of each other the paths don't tell which one f is on.
func pointOf(f *os.File) (Point, error) {
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", f.Fd()))
	if err != nil {
		return Point{}, fmt.Errorf("the list of mounts could not be read: %v", err)
	}
	id, err := parseID(string(info))
	if err != nil {
		return Point{}, err
	}
	points, err := readPoints()
	if err != nil {
		return Point{}, err
	}
	i := slices.IndexFunc(points, func(p Point) bool { return p.ID == id })
	if i < 0 {
		return Point{}, errors.New("it isn't in the list of mounts")
	}
	return points[i], nil
}

func pathOf(f *os.File) (string, error) {
	path, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return "", fmt.Errorf("/proc could not be read: %v", err)
	}
	// If f was removed or is out of reach, the link has a text that isn't its path.
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if there, err := os.Lstat(path); err != nil {
		return "", err
	} else if !os.SameFile(opened, there) {
		return "", fmt.Errorf("something else is at %q now", path)
	}
	return path, nil
}

func device(info os.FileInfo) uint64 {
	return uint64(info.Sys().(*syscall.Stat_t).Dev)
}
