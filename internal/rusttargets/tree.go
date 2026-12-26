package rusttargets

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// entry is what must be equal between a source and its copy.
type entry struct {
	mode  fs.FileMode
	size  int64
	mtime int64
	link  string
}

type totals struct {
	files     int64
	bytes     int64 // apparent size, hard links counted once
	allocated int64 // disk use, hard links counted once
}

type inode struct {
	dev int32
	ino uint64
}

func stat(info fs.FileInfo) *syscall.Stat_t { return info.Sys().(*syscall.Stat_t) }

func inodeOf(info fs.FileInfo) inode {
	st := stat(info)
	return inode{st.Dev, st.Ino}
}

func scan(root string) (map[string]entry, totals, error) {
	entries := map[string]entry{}
	seen := map[inode]bool{}
	var sum totals
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// Folder sizes and times and symlink modes depend on the filesystem, so only the type and mode
		// of a folder and the target of a symlink are compared.
		e := entry{mode: info.Mode()}
		switch {
		case d.IsDir():
		case info.Mode()&fs.ModeSymlink != 0:
			e.mode = fs.ModeSymlink
			if e.link, err = os.Readlink(path); err != nil {
				return err
			}
		default:
			e.size, e.mtime = info.Size(), info.ModTime().UnixNano()
		}
		entries[rel] = e
		if !d.IsDir() {
			sum.files++
		}
		if id := inodeOf(info); !seen[id] {
			seen[id] = true
			sum.bytes += e.size
			sum.allocated += stat(info).Blocks * 512
		}
		return nil
	})
	return entries, sum, err
}

// compare checks that dst is a complete copy of src and returns the totals of src. With
// a log record, src may already be partly removed: dst can hold more, and folders in src
// can have the mode that removeTree gives them. dst must still have as many files as were logged.
func compare(src, dst string, logged *record) (totals, error) {
	want, wantSum, err := scan(src)
	if err != nil {
		return totals{}, err
	}
	got, gotSum, err := scan(dst)
	if err != nil {
		return totals{}, err
	}
	for rel, w := range want {
		g, ok := got[rel]
		if !ok {
			return totals{}, fmt.Errorf("verify: %s is missing from the copy", rel)
		}
		if logged != nil && w.mode == fs.ModeDir|removalMode && g.mode.IsDir() {
			continue
		}
		if g != w {
			return totals{}, fmt.Errorf("verify: %s differs from the original (type, mode, size, mtime or link)", rel)
		}
	}
	if logged != nil {
		if gotSum.files < logged.Files {
			return totals{}, fmt.Errorf("verify: the copy has %d files, but %d were logged", gotSum.files, logged.Files)
		}
		return wantSum, nil
	}
	for rel := range got {
		if _, ok := want[rel]; !ok {
			return totals{}, fmt.Errorf("verify: %s is only in the copy", rel)
		}
	}
	if wantSum.files != gotSum.files || wantSum.bytes != gotSum.bytes {
		return totals{}, fmt.Errorf("verify: totals differ: %d files, %d bytes against %d files, %d bytes",
			wantSum.files, wantSum.bytes, gotSum.files, gotSum.bytes)
	}
	return wantSum, nil
}

// copyTree copies src to dst, which must not exist, and flushes it to the drive.
func copyTree(src, dst string, afterFile func()) error {
	type folder struct {
		path string
		info fs.FileInfo
	}
	var folders []folder
	copied := map[inode]string{}
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			folders = append(folders, folder{out, info})
			return os.Mkdir(out, 0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, out)
		case !info.Mode().IsRegular():
			return fmt.Errorf("copy %s: unsupported file type %s", path, info.Mode().Type())
		}
		if first, ok := copied[inodeOf(info)]; ok {
			return os.Link(first, out)
		}
		if err := copyFile(path, out, info); err != nil {
			return err
		}
		if stat(info).Nlink > 1 {
			copied[inodeOf(info)] = out
		}
		afterFile()
		return nil
	})
	if err != nil {
		return err
	}
	// Last and children first: filling a folder changes its mtime, and a read-only one can't be filled.
	for i := len(folders) - 1; i >= 0; i-- {
		f := folders[i]
		if err := chmodTimes(f.path, f.info); err != nil {
			return err
		}
	}
	return syncPath(dst)
}

// syncPath flushes a file or a folder's entries. On macOS it also flushes the drive's own
// cache, which the per-file fsync does not.
func syncPath(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func copyFile(src, dst string, info fs.FileInfo) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := chmodTimes(dst, info); err != nil {
		return err
	}
	// Not out.Sync, which flushes the whole drive cache for every file.
	if err := syscall.Fsync(int(out.Fd())); err != nil {
		return fmt.Errorf("fsync %s: %w", dst, err)
	}
	return nil
}

func chmodTimes(path string, info fs.FileInfo) error {
	if err := os.Chmod(path, info.Mode()); err != nil {
		return err
	}
	return os.Chtimes(path, info.ModTime(), info.ModTime())
}

// removalMode is what removeTree sets on every folder before it deletes anything.
const removalMode = 0o700

// removeTree is os.RemoveAll for trees that contain read-only folders.
func removeTree(root string) error {
	if !exists(root) {
		return nil
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(path, removalMode)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(root)
}

// exists treats a path it can't check as existing, so callers err towards not touching it.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return !os.IsNotExist(err)
}

func isDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}
