package mount

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// Lookup describes the volume that path is on. It doesn't follow a link at path.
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
	const local = 0x1000 // MNT_LOCAL, which package syscall doesn't define
	v := Volume{
		Mounted:    info.IsDir() && device(info) != device(parent),
		MountPoint: text(st.Mntonname[:]),
		FileSystem: text(st.Fstypename[:]),
		Local:      st.Flags&local != 0,
		Device:     device(info),
		Free:       st.Bavail * uint64(st.Bsize),
		Total:      st.Blocks * uint64(st.Bsize),
	}
	if v.Mounted {
		v.UUID = UUID(path)
	}
	return v, nil
}

// UUID returns the UUID of the volume mounted at root, or "" if it reports none.
func UUID(root string) string {
	name, err := syscall.BytePtrFromString(root)
	if err != nil {
		return ""
	}
	// struct attrlist from sys/attr.h, asking for ATTR_VOL_INFO and ATTR_VOL_UUID.
	attrs := struct {
		count, _                       uint16
		common, volume, dir, file, ext uint32
	}{count: 5, volume: 0x80000000 | 0x00040000}
	var reply [4 + 16]byte // the reply's length, then the UUID
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), 0, 0)
	id := reply[4:]
	if errno != 0 || binary.NativeEndian.Uint32(reply[:4]) != uint32(len(reply)) || bytes.Equal(id, make([]byte, 16)) {
		return ""
	}
	return fmt.Sprintf("%X-%X-%X-%X-%X", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func device(info os.FileInfo) uint64 {
	return uint64(info.Sys().(*syscall.Stat_t).Dev)
}

// text converts a C string from a system struct.
func text(c []int8) string {
	var b []byte
	for _, x := range c {
		if x == 0 {
			break
		}
		b = append(b, byte(x))
	}
	return string(b)
}

// Below always returns none on macOS, even for a path that is missing, because it doesn't look for mounts here. So none
// doesn't mean that there are none, and a caller must compare devices itself.
func Below(string) ([]Point, error) { return nil, nil }

func pathOf(f *os.File) (string, error) {
	var buf [1024]byte // MAXPATHLEN, which F_GETPATH requires
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", errno
	}
	return string(buf[:bytes.IndexByte(buf[:], 0)]), nil
}
