package transfer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// Removed is what Remove did. If it also returned an error, Stayed is not complete.
type Removed struct {
	Files int   // with links
	Bytes int64 // for each name of a hard link, like moves.Move
	// Missing is how many recorded files and links were not there when it began. If that is all of them, maybe
	// the drive of the source is not mounted.
	Missing int
	// Away is set if the source folder itself was not there, so nothing showed that its drive is mounted. The
	// record of single files has no source folder, so it is never set for them.
	Away bool
	// Stayed has the paths, as in moves.File, of folders that aren't empty and of each .DS_Store that isn't
	// as it was recorded.
	Stayed []string
}

// original is a recorded item that is still there.
type original struct {
	moves.File
	copy stamp
}

// loose reports whether an item may differ, because Finder removes and rewrites it as it likes.
func loose(f moves.File) bool { return f.Kind == moves.Regular && filepath.Base(f.Path) == ".DS_Store" }

var errWritable = errors.New("the folder was left writable")

type remover struct {
	*copier // dev is that of the source
	job     Job
	names   map[uint64]int              // recorded names of each file or link, by inode
	sums    map[stamp][sha256.Size]byte // of copies that were read
	items   []original
	Removed
}

// Remove removes the originals of a move whose copy is at the target, once it has compared them with files,
// which Copy returned, and read all of the copy again; only if resumed is set may some be missing. If
// something is renamed over an original between the last look at it and its removal, that goes instead. A
// program that has an original open for writing loses what it writes from then on.
func Remove(ctx context.Context, j Job, files []moves.File, resumed bool) (_ Removed, err error) {
	r := &remover{copier: &copier{ctx: ctx, buf: make([]byte, 1<<20), progress: j.Progress, hook: j.hook}, job: j,
		names: map[uint64]int{}, sums: map[stamp][sha256.Size]byte{}}
	started := false
	defer func() {
		if err != nil && started {
			err = fmt.Errorf("remove the originals in %q: stopped after %d of %d files: %w", j.Source, r.Files, r.total(), err)
		} else if err != nil {
			err = fmt.Errorf("remove the originals in %q: nothing was removed: %w", j.Source, err)
		}
	}()
	if j.Removing == nil {
		return r.Removed, errors.New("the job has no callback that records it")
	}
	root, err := j.open()
	if err != nil {
		return r.Removed, err
	}
	shut(root)
	if err := r.look(files, resumed); err != nil {
		return r.Removed, err
	}
	if err := r.prove(); err != nil {
		return r.Removed, err
	}
	if err := ctx.Err(); err != nil {
		return r.Removed, err
	}
	if err := j.Removing(); err != nil {
		return r.Removed, err
	}
	started = true
	if err := r.remove(); err != nil {
		return r.Removed, err
	}
	return r.Removed, r.flush()
}

func (r *remover) total() (n int) {
	for _, o := range r.items {
		if o.Kind != moves.Folder {
			n++
		}
	}
	return n
}

// look compares the originals with the record without reading them, and notes those that are still there.
func (r *remover) look(files []moves.File, resumed bool) error {
	if len(files) == 0 {
		return errors.New("the record has no files")
	}
	for _, f := range files {
		switch {
		case !filepath.IsLocal(f.Path) || filepath.Clean(f.Path) != f.Path:
			return fmt.Errorf("%q is not a path below the source", f.Path)
		case f.Ino == 0 || f.Ctime == 0:
			return fmt.Errorf("the record can't tell %q from another file", f.Path)
		case f.Dev != files[0].Dev:
			return fmt.Errorf("the record has %q on another volume than the rest", f.Path)
		case r.job.Kind == plan.Files && (f.Kind != moves.Regular || strings.Contains(f.Path, "/")):
			return fmt.Errorf("%q is not a file directly in the source", f.Path)
		}
		if f.Kind != moves.Folder {
			r.names[f.Ino]++
		}
	}
	// Only what is below this folder can have been removed before.
	above, name, err := r.origin(".")
	if err != nil {
		return fmt.Errorf("the way to the originals: %w", err)
	}
	defer shut(above)
	st, err := lstatAt(above, name)
	before := errors.Is(err, fs.ErrNotExist) && resumed && r.job.Kind == plan.Folder
	if err != nil && !before {
		return fmt.Errorf("the originals: %w", err)
	}
	r.dev = uint64(st.Dev)

	// The full path sorts the source itself before everything in it.
	full := func(f moves.File) string { return filepath.Join(r.job.Source, f.Path) }
	files = slices.SortedFunc(slices.Values(files), func(a, b moves.File) int { return strings.Compare(full(a), full(b)) })
	for _, f := range files {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		err := r.recorded(f)
		switch {
		case err == nil:
			r.items = append(r.items, original{File: f})
		case errors.Is(err, fs.ErrNotExist) && (resumed || loose(f)):
			if f.Kind != moves.Folder {
				r.Missing++
			} else if f.Path == "." {
				r.Away = true
			}
		case loose(f):
			r.Stayed = append(r.Stayed, f.Path)
		default:
			return r.inOriginal(f, err)
		}
	}
	return nil
}

func (r *remover) inOriginal(f moves.File, err error) error {
	return fmt.Errorf("the original %q: %w", filepath.Join(r.job.Source, f.Path), err)
}

func (r *remover) inCopy(f moves.File, err error) error {
	return fmt.Errorf("the copy %q: %w", filepath.Join(r.job.Target, f.Path), err)
}

// origin opens the folder that has the original at path, from / and without a link on the way.
func (r *remover) origin(path string) (*os.File, string, error) {
	way := strings.Split(r.job.Source[1:], "/")
	if path == "." {
		last := len(way) - 1
		dir, err := r.job.openWay(way[:last])
		return dir, way[last], err
	}
	dir, err := r.job.openWay(way)
	below := strings.Split(path, "/")
	last := len(below) - 1
	for _, name := range below[:last] {
		if err != nil {
			break
		}
		var next *os.File
		next, err = openFolder(dir, name, r.dev)
		shut(dir)
		dir = next
	}
	return dir, below[last], err
}

// recorded returns an error unless the item at the path of f is still the recorded one.
func (r *remover) recorded(f moves.File) error {
	dir, name, err := r.origin(f.Path)
	if err != nil {
		return err
	}
	defer shut(dir)
	st, err := lstatAt(dir, name)
	if err != nil {
		return err
	}
	return r.same(dir, name, f, &st)
}

// same returns an error unless st, of name in dir, is what was recorded as f.
func (r *remover) same(dir *os.File, name string, f moves.File, st *unix.Stat_t) error {
	differs := func(what string) error { return fmt.Errorf("it has another %s than when it was copied", what) }
	switch {
	case uint64(st.Dev) != r.dev:
		return errors.New("it is on another volume than the source")
	case kindName(kindOf(st)) != f.Kind:
		return differs("kind")
	case st.Ino != f.Ino:
		return errors.New("it was replaced since it was copied")
	case f.Kind == moves.Folder:
		return nil
	case st.Size != f.Size:
		return differs("size")
	case st.Mtim.Nano() != f.Mtime:
		return differs("modification time")
	case uint32(st.Mode)&0o7777 != f.Mode:
		return differs("mode")
	}
	// Removing one name of a hard link changes this time for the others.
	if st.Ctim.Nano() != f.Ctime && uint64(st.Nlink) >= uint64(r.names[f.Ino]) {
		return differs("change time")
	}
	if f.Kind == moves.Link {
		if target, err := readLink(dir, name); err != nil {
			return err
		} else if target != f.Target {
			return differs("target")
		}
	}
	return nil
}

// sum returns the SHA-256 of the open file f, which must still be n after it is read.
func (r *remover) sum(step string, f *os.File, n *node) (sum [sha256.Size]byte, err error) {
	if sum, err = r.hash(step, f, io.Discard, n); err == nil {
		err = n.unchanged(f)
	}
	return sum, err
}

// prove reads the copy of each original that is still there.
func (r *remover) prove() error {
	var proven []original
	for _, o := range r.items {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		var err error
		if o.copy, err = r.proof(o.File); err == nil {
			proven = append(proven, o)
		} else if loose(o.File) {
			r.Stayed = append(r.Stayed, o.Path)
		} else {
			return r.inCopy(o.File, err)
		}
	}
	r.items = proven
	return nil
}

// duplicate opens the folder that has the copy of the original at path.
func (r *remover) duplicate(path string) (*os.File, string, error) {
	way, err := r.job.way()
	if err != nil {
		return nil, "", err
	}
	if path != "." {
		way = append(way, strings.Split(path, "/")...)
	}
	last := len(way) - 1
	dir, err := r.job.reach(way[:last])
	return dir, way[last], err
}

func (r *remover) proof(f moves.File) (stamp, error) {
	dir, name, err := r.duplicate(f.Path)
	if err != nil {
		return stamp{}, err
	}
	defer shut(dir)
	st, err := lstatAt(dir, name)
	if err != nil {
		return stamp{}, err
	}
	n, seen := &node{path: f.Path, st: st}, stampOf(&st)
	switch {
	case uint64(st.Dev) != r.job.Dev:
		return seen, errors.New("it is on another volume than the destination")
	case n.kind() != f.Kind:
		return seen, errors.New("it has another kind than the original")
	case idOf(&st) == (fileID{r.dev, f.Ino}):
		return seen, errors.New("it is the original itself")
	}
	if err := r.attributesNow(f, dir, name); err != nil {
		return seen, err
	}
	switch {
	case f.Kind == moves.Folder:
		return seen, nil
	case f.Kind == moves.Link:
		target, err := readLink(dir, name)
		if err == nil && target != f.Target {
			err = errors.New("it has another target than the original")
		}
		return seen, err
	case st.Size != f.Size:
		return seen, errors.New("it has another size than the original")
	case apart(st.Mtim, unix.NsecToTimespec(f.Mtime)):
		return seen, errors.New("it has another modification time than the original")
	}
	sum, ok := r.sums[seen]
	if !ok || st.Nlink < 2 { // some filesystems give two files the same number
		file, err := openItem(dir, name, f.Kind)
		if err != nil {
			return seen, err
		}
		defer shut(file)
		if err := noCache(file); err != nil {
			return seen, err
		}
		if sum, err = r.sum("reread", file, n); err != nil {
			return seen, err
		}
		r.sums[seen] = sum
	}
	if sum != f.SHA256 {
		return seen, errors.New("it has another content than the original")
	}
	return seen, nil
}

// attributesNow compares the extended attributes of the original with those of its copy, name in dir. The
// record doesn't have them.
func (r *remover) attributesNow(f moves.File, dir *os.File, name string) error {
	above, base, err := r.origin(f.Path)
	if err != nil {
		return fmt.Errorf("compare it with the original: %w", err)
	}
	defer shut(above)
	from, err := openItem(above, base, f.Kind)
	if err != nil {
		return fmt.Errorf("compare it with the original: %w", err)
	}
	defer shut(from)
	return sameAttributes(from, dir, name, f.Kind)
}

// sameAttributes returns an error unless the copy, name in dir, has all that Copy had to keep of the open
// original.
func sameAttributes(from, dir *os.File, name string, kind moves.FileKind) error {
	if kind == moves.Link && !linkAttributes {
		return nil
	}
	to, err := openItem(dir, name, kind)
	if err != nil {
		return err
	}
	defer shut(to)
	want, err := attributes(from, nil)
	if err != nil {
		return fmt.Errorf("compare it with the original: %w", err)
	}
	got, err := attributes(to, nil)
	if err != nil {
		return err
	}
	for _, attr := range lostAttributes(want, got) {
		if mustKeep(attr) {
			return fmt.Errorf("it doesn't have the extended attribute %q that the original has now", attr)
		}
	}
	return nil
}

// kept returns an error unless the copy of o is still as it was proven, also for the open original f.
func (r *remover) kept(o original, f *os.File) error {
	dir, name, err := r.duplicate(o.Path)
	if err != nil {
		return err
	}
	defer shut(dir)
	if st, err := lstatAt(dir, name); err != nil {
		return err
	} else if stampOf(&st) != o.copy {
		return errChanged
	}
	return sameAttributes(f, dir, name, o.Kind)
}

func (r *remover) remove() error {
	for _, o := range r.items {
		if o.Kind == moves.Folder {
			continue
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if err := r.file(o); err == nil {
			r.hook("removed", o.Path)
		} else if loose(o.File) && r.ctx.Err() == nil && !errors.Is(err, errWritable) {
			r.Stayed = append(r.Stayed, o.Path)
		} else {
			return err
		}
	}
	for _, o := range slices.Backward(r.items) {
		if o.Kind != moves.Folder {
			continue
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if err := r.folder(o.File); err != nil {
			return r.inOriginal(o.File, err)
		}
	}
	return nil
}

func (r *remover) file(o original) error {
	f, n, err := r.again(o.File)
	if err != nil {
		return r.inOriginal(o.File, err)
	}
	defer shut(f)
	r.hook("compared", o.Path)
	// Reading the original can take long, so the copy comes after it.
	if err := r.kept(o, f); err != nil {
		return r.inCopy(o.File, err)
	}
	if err := r.unlink(f, n); err != nil {
		return r.inOriginal(o.File, err)
	}
	return nil
}

// again opens an original and compares it with the record, with its content.
func (r *remover) again(f moves.File) (_ *os.File, _ *node, err error) {
	dir, name, err := r.origin(f.Path)
	if err != nil {
		return nil, nil, err
	}
	defer shut(dir)
	file, err := openItem(dir, name, f.Kind)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			shut(file)
		}
	}()
	n := &node{path: f.Path}
	if n.st, err = fstat(file); err != nil {
		return nil, nil, err
	}
	if err := r.same(dir, name, f, &n.st); err != nil {
		return nil, nil, err
	}
	if f.Kind == moves.Link {
		return file, n, nil
	}
	if sum, err := r.sum("read", file, n); err != nil {
		return nil, nil, err
	} else if sum != f.SHA256 {
		return nil, nil, errors.New("it has another content than when it was copied")
	}
	return file, n, nil
}

// unlink removes the open original f. It goes there from / once more, because a folder that was moved away
// takes what is open in it along.
func (r *remover) unlink(f *os.File, n *node) error {
	dir, name, err := r.origin(n.path)
	if err != nil {
		return err
	}
	defer shut(dir)
	// Another folder in this place must not become writable.
	if err := leadsTo(dir, name, f); err != nil {
		return err
	}
	return r.writable(dir, n.path, func() error {
		// Not compared with the record, which can't tell a later change of a hard link that has lost a name.
		if err := n.unchanged(f); err != nil {
			return err
		}
		if err := leadsTo(dir, name, f); err != nil {
			return err
		}
		if err := unix.Unlinkat(fd(dir), name, 0); err != nil {
			return err
		}
		r.Files++
		r.Bytes += n.st.Size
		return nil
	})
}

// folder removes a folder if it is empty.
func (r *remover) folder(f moves.File) error {
	dir, name, err := r.origin(f.Path)
	if err != nil {
		return err
	}
	defer shut(dir)
	st, err := lstatAt(dir, name)
	if err != nil {
		return err
	}
	if err := r.same(dir, name, f, &st); err != nil {
		return err
	}
	full := false
	unlink := func() error {
		err := unix.Unlinkat(fd(dir), name, unix.AT_REMOVEDIR)
		if full = errors.Is(err, fs.ErrExist); full { // which also stands for ENOTEMPTY
			return nil
		}
		return err
	}
	if f.Path == "." { // the folder above the source doesn't belong to the move
		err = unlink()
	} else {
		err = r.writable(dir, f.Path, unlink)
	}
	if err != nil || !full {
		return err
	}
	r.Stayed = append(r.Stayed, f.Path)
	stays, err := openFolder(dir, name, r.dev)
	if err != nil {
		return err
	}
	defer shut(stays)
	return flushOne(stays, false)
}

// writable runs do while the open folder dir, which has the original at path, can be written to. It never
// looks for the folder by its name, which can lead to another one by the time the permissions go back.
func (r *remover) writable(dir *os.File, path string, do func() error) (err error) {
	st, err := fstat(dir)
	mode := uint32(st.Mode) & 0o7777
	if err != nil {
		return err
	}
	if mode&0o200 == 0 {
		if err := fchmod(fd(dir), mode|0o200); err != nil {
			return fmt.Errorf("make its folder writable: %w", err)
		}
		defer func() {
			if back := fchmod(fd(dir), mode); back != nil {
				folder := filepath.Join(r.job.Source, filepath.Dir(path))
				err = errors.Join(err, fmt.Errorf("%w: %q: %w", errWritable, folder, back))
			}
		}()
	}
	return do()
}

// flush makes it last that the names are gone.
func (r *remover) flush() error {
	dir, _, err := r.origin(".")
	if r.job.Kind == plan.Files && err == nil {
		shut(dir)
		dir, err = r.job.openSource()
	}
	if err != nil {
		return err
	}
	defer shut(dir)
	return flush(dir)
}
