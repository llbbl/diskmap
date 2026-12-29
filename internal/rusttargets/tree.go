package rusttargets

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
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
	dev uint64
	ino uint64
}

// refusal is a reason to leave a folder alone that only the user can do something about.
type refusal string

func (r refusal) Error() string { return string(r) }

func otherVolume(path string) error {
	return refusal(path + " is on another volume or subvolume than the folder it is in, so diskmap leaves it alone")
}

func stat(info fs.FileInfo) *syscall.Stat_t { return info.Sys().(*syscall.Stat_t) }

func inodeOf(info fs.FileInfo) inode {
	st := stat(info)
	return inode{uint64(st.Dev), st.Ino}
}

// Tests replace these.
var (
	device = func(_ string, info fs.FileInfo) uint64 { return inodeOf(info).dev }
	// fsync is not File.Sync, which on macOS flushes the whole drive cache every time.
	fsync = func(f *os.File) error { return syscall.Fsync(int(f.Fd())) }
)

// walkTree visits root and everything in it, but refuses a folder that is on another volume than the folder that root is in.
func walkTree(root string, visit func(path string, info fs.FileInfo) error) error {
	above, err := os.Stat(filepath.Dir(root))
	if err != nil {
		return err
	}
	dev := device(filepath.Dir(root), above)
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() && device(path, info) != dev {
			return otherVolume(path)
		}
		return visit(path, info)
	})
}

// listing is what was in a tree at one moment, by path below its top.
type listing struct {
	entries map[string]entry
	folders map[string]inode
}

// entryOf describes an item. Folder sizes and times and symlink modes depend on the filesystem, so only the type and
// mode of a folder and the target of a symlink are compared.
func entryOf(info fs.FileInfo, readlink func() (string, error)) (e entry, err error) {
	e.mode = info.Mode()
	switch {
	case info.IsDir():
	case info.Mode()&fs.ModeSymlink != 0:
		e.mode = fs.ModeSymlink
		e.link, err = readlink()
	default:
		e.size, e.mtime = info.Size(), info.ModTime().UnixNano()
	}
	return e, err
}

func scan(root string) (map[string]entry, totals, error) {
	l, sum, err := list(root)
	return l.entries, sum, err
}

func list(root string) (*listing, totals, error) {
	l := &listing{map[string]entry{}, map[string]inode{}}
	seen := map[inode]bool{}
	var sum totals
	err := walkTree(root, func(path string, info fs.FileInfo) error {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		e, err := entryOf(info, func() (string, error) { return os.Readlink(path) })
		if err != nil {
			return err
		}
		l.entries[rel] = e
		id := inodeOf(info)
		if info.IsDir() {
			l.folders[rel] = id
		} else {
			sum.files++
		}
		if !seen[id] {
			seen[id] = true
			sum.bytes += e.size
			sum.allocated += stat(info).Blocks * 512
		}
		return nil
	})
	return l, sum, err
}

// compare checks that dst is a complete copy of src and returns the totals of src and what it saw there. With
// a log record, src may already be partly removed: dst can hold more, and folders in src
// can have the mode that removeTree gives them. dst must still have as many files as were logged.
func compare(src, dst string, logged *record) (totals, *listing, error) {
	saw, wantSum, err := list(src)
	if err != nil {
		return totals{}, nil, err
	}
	got, gotSum, err := scan(dst)
	if err != nil {
		return totals{}, nil, err
	}
	for rel, w := range saw.entries {
		g, ok := got[rel]
		if !ok {
			return totals{}, nil, fmt.Errorf("verify: %s is missing from the copy", rel)
		}
		if logged != nil && w.mode == fs.ModeDir|removalMode && g.mode.IsDir() {
			continue
		}
		if g != w {
			return totals{}, nil, fmt.Errorf("verify: %s differs from the original (type, mode, size, mtime or link)", rel)
		}
	}
	if logged != nil {
		if gotSum.files < logged.Files {
			return totals{}, nil, fmt.Errorf("verify: the copy has %d files, but %d were logged", gotSum.files, logged.Files)
		}
		return wantSum, saw, nil
	}
	for rel := range got {
		if _, ok := saw.entries[rel]; !ok {
			return totals{}, nil, fmt.Errorf("verify: %s is only in the copy", rel)
		}
	}
	if wantSum.files != gotSum.files || wantSum.bytes != gotSum.bytes {
		return totals{}, nil, fmt.Errorf("verify: totals differ: %d files, %d bytes against %d files, %d bytes",
			wantSum.files, wantSum.bytes, gotSum.files, gotSum.bytes)
	}
	return wantSum, saw, nil
}

// copyTree copies src to dst, which must not exist, and flushes it to the drive.
func copyTree(src, dst string, afterFile func()) error {
	type folder struct {
		path string
		info fs.FileInfo
	}
	var folders []folder
	copied := map[inode]string{}
	err := walkTree(src, func(path string, info fs.FileInfo) error {
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		switch {
		case info.IsDir():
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
	slices.Reverse(folders)
	for _, f := range folders {
		if err := chmodTimes(f.path, f.info); err != nil {
			return err
		}
	}
	// Apart from the changes, or each flush would also have to write those made since the last one.
	for _, f := range folders {
		if err := syncFolder(f.path); err != nil {
			return err
		}
	}
	// This also empties the cache of the drive on macOS, which fsync does not.
	return index.SyncPath(dst)
}

func syncFolder(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := fsync(f); err != nil {
		return fmt.Errorf("fsync %s: %w", path, err)
	}
	return nil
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
	if err := fsync(out); err != nil {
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

// changed says what was added or changed in a folder after it was last looked at.
type changed string

func (c changed) Error() string { return string(c) }

type removal struct {
	root    string
	dev     uint64
	seen    *listing
	prepare bool // only check everything and make the folders writable
}

// removeTree also removes read-only folders. It removes only what is in seen and still the same, or everything if seen
// is nil. What it finds changed before it deletes anything leaves the tree whole.
func removeTree(root string, seen *listing) error {
	if !exists(root) {
		return nil
	}
	parent, err := os.OpenRoot(filepath.Dir(root))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	above, err := parent.Stat(".")
	if err != nil {
		return err
	}
	r := removal{root: root, dev: device(parent.Name(), above), seen: seen, prepare: true}
	if err := r.item(parent, root); err != nil {
		return err
	}
	r.prepare = false
	return r.item(parent, root)
}

// item handles what is at path, which is in parent. It is checked right before it is removed, but a write through a file
// that a program still has open, or a replacement between the check and the removal, can be lost.
func (r removal) item(parent *os.Root, path string) error {
	name := filepath.Base(path)
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := r.check(parent, path, info); err != nil {
		return err
	}
	if info.IsDir() {
		if err := r.folder(parent, path, info); err != nil {
			return err
		}
	}
	if r.prepare {
		return nil
	}
	if info.IsDir() {
		// Emptying it can take long enough for something else to take its name.
		if now, err := parent.Lstat(name); err != nil {
			return err
		} else if !os.SameFile(info, now) {
			return changed(path + " was added or changed")
		}
	}
	err = parent.Remove(name)
	if errors.Is(err, unix.ENOTEMPTY) {
		return changed("something was added to " + path)
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r removal) check(parent *os.Root, path string, info fs.FileInfo) error {
	if r.seen == nil {
		return nil
	}
	rel, err := filepath.Rel(r.root, path)
	if err != nil {
		return err
	}
	same := false
	if info.IsDir() {
		// Not its mode, which the preparation changes.
		id, found := r.seen.folders[rel]
		same = found && id == inodeOf(info)
	} else {
		e, err := entryOf(info, func() (string, error) { return parent.Readlink(filepath.Base(path)) })
		if err != nil {
			return err
		}
		was, found := r.seen.entries[rel]
		same = found && was == e
	}
	if !same {
		return changed(path + " was added or changed")
	}
	return nil
}

// folder prepares or empties the folder at path. It works on the open folder, so a drive mounted on the path or a link
// that replaces it can't lead it elsewhere.
func (r removal) folder(parent *os.Root, path string, found fs.FileInfo) error {
	dir, err := parent.OpenRoot(filepath.Base(path))
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.Open(".")
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if device(path, info) != r.dev {
		return otherVolume(path)
	}
	if !os.SameFile(found, info) {
		return changed(path + " was added or changed")
	}
	if r.prepare {
		if err := f.Chmod(removalMode); err != nil {
			return fmt.Errorf("make %s writable: %w", path, err)
		}
	}
	names, err := f.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("list %s: %w", path, err)
	}
	for _, name := range names {
		if err := r.item(dir, filepath.Join(path, name)); err != nil {
			return err
		}
	}
	return nil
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
