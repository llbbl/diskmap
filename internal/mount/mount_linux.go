package mount

import (
	"os"
	"path/filepath"
	"syscall"
)

// Lookup describes the volume that path is on. It doesn't follow a link at path. Linux doesn't
// give the mount point, the type or a UUID this way.
func Lookup(path string) (Volume, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Volume{}, err
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return Volume{}, err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return Volume{}, err
	}
	return Volume{
		Mounted: info.IsDir() && device(info) != device(parent),
		Device:  device(info),
		Free:    st.Bavail * uint64(st.Frsize),
		Total:   st.Blocks * uint64(st.Frsize),
	}, nil
}

func device(info os.FileInfo) uint64 {
	return uint64(info.Sys().(*syscall.Stat_t).Dev)
}
