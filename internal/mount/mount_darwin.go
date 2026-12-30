package mount

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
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
		v.NoRenameExcl, v.NoHardLinks = missing(capabilities(path))
	}
	return v, nil
}

// UUID returns the UUID of the volume mounted at root, or "" if it reports none.
func UUID(root string) string {
	id := volumeAttr(root, unix.ATTR_VOL_UUID, 16)
	if id == nil || bytes.Equal(id, make([]byte, 16)) {
		return ""
	}
	return fmt.Sprintf("%X-%X-%X-%X-%X", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

// VOL_CAP_FMT_HARDLINKS and VOL_CAP_INT_RENAME_EXCL from sys/attr.h, which package unix doesn't define.
const (
	volCapFmtHardLinks  = 0x4
	volCapIntRenameExcl = 0x80000
)

// capabilitiesSize is the size of vol_capabilities_attr_t: four words of capabilities, then four that say which are valid.
const capabilitiesSize = 8 * 4

func capabilities(root string) []byte {
	return volumeAttr(root, unix.ATTR_VOL_CAPABILITIES, capabilitiesSize)
}

// missing reports what a volume says it can't do. Both are false if the reply is incomplete or doesn't say.
func missing(reply []byte) (noRenameExcl, noHardLinks bool) {
	if len(reply) != capabilitiesSize {
		return false, false
	}
	lacks := func(word int, bit uint32) bool {
		has, valid := binary.NativeEndian.Uint32(reply[4*word:]), binary.NativeEndian.Uint32(reply[4*(word+4):])
		return valid&bit != 0 && has&bit == 0
	}
	return lacks(1, volCapIntRenameExcl), lacks(0, volCapFmtHardLinks) // the interfaces word, then the format word
}

// volumeAttr returns an attribute of a fixed size of the volume mounted at root, or nil if the volume doesn't report it.
func volumeAttr(root string, attr uint32, size int) []byte {
	name, err := syscall.BytePtrFromString(root)
	if err != nil {
		return nil
	}
	// struct attrlist from sys/attr.h
	attrs := struct {
		count, _                       uint16
		common, volume, dir, file, ext uint32
	}{count: unix.ATTR_BIT_MAP_COUNT, volume: unix.ATTR_VOL_INFO | attr}
	reply := make([]byte, 4+size) // the reply's length, then the attribute
	_, _, errno := syscall.Syscall6(syscall.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), 0, 0)
	if errno != 0 || binary.NativeEndian.Uint32(reply) != uint32(len(reply)) {
		return nil
	}
	return reply[4:]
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
