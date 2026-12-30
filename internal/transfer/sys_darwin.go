package transfer

import (
	"encoding/binary"
	"errors"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// linkFlag opens a symlink itself, which has attributes of its own here.
const (
	linkFlag       = unix.O_SYMLINK
	linkAttributes = true
)

// renameNew never replaces anything. It returns ENOTSUP if the filesystem can't promise that.
func renameNew(from int, name string, to int, newName string) error {
	return unix.RenameatxNp(from, name, to, newName, unix.RENAME_EXCL)
}

// uncached keeps reads and writes of an open file out of the cache.
func uncached(f *os.File) error {
	_, err := unix.FcntlInt(f.Fd(), unix.F_NOCACHE, 1)
	return err
}

// openLink opens a symlink itself.
func openLink(dir *os.File, name string) (*os.File, error) {
	return openAt(fd(dir), name, unix.O_RDONLY|linkFlag, 0)
}

// setOwner changes only the open item, whatever its name leads to by now.
func setOwner(f *os.File, uid, gid int) error { return unix.Fchown(fd(f), uid, gid) }

// setTimes changes only the open item, like setOwner.
func setTimes(f *os.File, accessed, modified unix.Timespec) error {
	var buf []byte
	for _, t := range []unix.Timespec{modified, accessed} {
		buf = binary.NativeEndian.AppendUint64(buf, uint64(t.Sec))
		buf = binary.NativeEndian.AppendUint64(buf, uint64(t.Nsec))
	}
	return attrCall(syscall.SYS_FSETATTRLIST, f, attrlist{common: 0x400 | 0x1000}, 0, buf) // ATTR_CMN_MODTIME and ATTR_CMN_ACCTIME
}

// born is always 0, because APFS doesn't use the number of a deleted file again.
func born(int, string) (int64, error) { return 0, nil }

// details returns the creation time and the flags of an item, without those that only say how it is stored.
func details(_ int, _ string, st *unix.Stat_t) (created unix.Timespec, flags uint32, err error) {
	return st.Btim, st.Flags &^ (unix.UF_COMPRESSED | unix.UF_TRACKED | unix.SF_SYNTHETIC), nil
}

// bySystem reports whether macOS sets an attribute itself and keeps programs from writing it.
func bySystem(attr string) bool { return attr == "com.apple.provenance" || attr == "com.apple.macl" }

func mustKeep(string) bool { return true }

// attrlist is the struct from sys/attr.h.
type attrlist struct {
	count, _                       uint16
	common, volume, dir, file, ext uint32
}

func attrCall(call uintptr, f *os.File, list attrlist, options uintptr, buf []byte) error {
	list.count = 5
	_, _, errno := syscall.Syscall6(call, f.Fd(), uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), options, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func setCreated(f *os.File, at unix.Timespec) error {
	buf := binary.NativeEndian.AppendUint64(nil, uint64(at.Sec))
	return attrCall(syscall.SYS_FSETATTRLIST, f, attrlist{common: 0x200}, 0, binary.NativeEndian.AppendUint64(buf, uint64(at.Nsec))) // ATTR_CMN_CRTIME
}

func hasACL(f *os.File) (bool, error) {
	// The length of the reply, where the ACL is and how long, then the ACL. It has at most 128 entries.
	buf := make([]byte, 8192)
	err := attrCall(syscall.SYS_FGETATTRLIST, f, attrlist{common: 0x400000}, 0, buf) // ATTR_CMN_EXTENDED_SECURITY
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	at, size := 4+int(binary.NativeEndian.Uint32(buf[4:])), binary.NativeEndian.Uint32(buf[8:])
	const entries = 36 // where struct kauth_filesec has their number
	if size < entries+4 || at+entries+4 > len(buf) {
		return size != 0, nil
	}
	return binary.NativeEndian.Uint32(buf[at+entries:]) != 1<<32-1, nil // KAUTH_FILESEC_NOACL
}

// cloneID returns the number that a file shares with its clones on the same volume, or 0 if the volume has none.
func cloneID(f *os.File) uint64 {
	buf := make([]byte, 12) // the length of the reply, then the ID
	// ATTR_CMNEXT_CLONEID is only valid with FSOPT_ATTR_CMN_EXTENDED.
	err := attrCall(syscall.SYS_FGETATTRLIST, f, attrlist{ext: 0x100}, 0x20, buf)
	if err != nil || binary.NativeEndian.Uint32(buf) != uint32(len(buf)) {
		return 0
	}
	return binary.NativeEndian.Uint64(buf[4:])
}
