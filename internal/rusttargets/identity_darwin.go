package rusttargets

import "os"

func sysIdentity(path string) (ino uint64, born int64, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, err
	}
	st := stat(info)
	return st.Ino, st.Birthtimespec.Nano(), nil
}
