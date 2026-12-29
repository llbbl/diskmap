package rusttargets

import (
	"os"

	"golang.org/x/sys/unix"
)

func sysIdentity(path string) (ino uint64, born int64, err error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME, &st); err != nil {
		return 0, 0, &os.PathError{Op: "statx", Path: path, Err: err}
	}
	return identityFrom(path, &st)
}

// identityFrom refuses without a creation time, because the number of a deleted folder is soon used again.
func identityFrom(path string, st *unix.Statx_t) (ino uint64, born int64, err error) {
	born = st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
	if st.Mask&unix.STATX_INO == 0 || st.Mask&unix.STATX_BTIME == 0 || born == 0 {
		return 0, 0, refusal("the file system doesn't say when " + path + " was created, so an interrupted move of it couldn't be recognised")
	}
	return st.Ino, born, nil
}
