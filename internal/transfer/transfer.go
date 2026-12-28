// Package transfer copies one entry of a plan to its destination and checks the copy. It opens the
// original only for reading, and never deletes, renames or changes it.
package transfer

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/walk"
)

// Job is one move. All its paths are absolute.
type Job struct {
	ID     string // of the move, only letters and digits
	Source string // a folder, reached without any link
	Kind   plan.Kind
	Root   string // the destination
	// Dev and Ino identify Root as it was when the caller checked that its drive is mounted.
	Dev, Ino uint64
	Target   string // below Root
}

// The staging folder of a move has the marker, and the copy as partial until it is checked, then as data.
const (
	stagingName = ".diskmap-staging"
	marker      = "marker"
	newMarker   = "marker.new"
	partial     = "partial"
	data        = "data"
)

// Tests replace these to change something at a given step, or to imitate other filesystems.
var (
	hook        = func(step, path string) {}
	into        = func(f *os.File) io.Writer { return f }
	placeholder = walk.Placeholder
	lookup      = mount.Lookup
	fstatat     = unix.Fstatat
	fsetxattr   = unix.Fsetxattr
	linkat      = unix.Linkat
	fchownat    = unix.Fchownat
	rename      = renameNew
	flushOne    = func(f *os.File, drive bool) error {
		if drive {
			return f.Sync() // on macOS, this also flushes the cache of the drive itself
		}
		return walk.Retry(func() error { return unix.Fsync(fd(f)) })
	}
)

type fileID struct{ dev, ino uint64 }

func idOf(st *unix.Stat_t) fileID { return fileID{uint64(st.Dev), st.Ino} }

func kindOf(st *unix.Stat_t) uint32 { return uint32(st.Mode) & unix.S_IFMT }

func fd(f *os.File) int { return int(f.Fd()) }

// shut closes a file or folder that was only read, or that was flushed before.
func shut(f *os.File) { _ = f.Close() }

// openAt opens name in the open folder dir. It never follows a link, and doesn't wait for a pipe.
func openAt(dir int, name string, flags int, perm uint32) (*os.File, error) {
	link := flags&linkFlag != 0 // it is opened itself
	if !link {
		flags |= unix.O_NOFOLLOW
	}
	var n int
	if err := walk.Retry(func() (err error) {
		n, err = unix.Openat(dir, name, flags|unix.O_NONBLOCK|unix.O_CLOEXEC, perm)
		return err
	}); err != nil {
		return nil, fmt.Errorf("open %q: %w", name, err)
	}
	if !link { // which macOS refuses for a link
		if err := unix.SetNonblock(n, false); err != nil {
			_ = unix.Close(n)
			return nil, fmt.Errorf("open %q: %w", name, err)
		}
	}
	return os.NewFile(uintptr(n), name), nil
}

// flush writes files and folders to their drive, and with the last one everything written before.
func flush(files ...*os.File) error {
	for i, f := range files {
		if err := flushOne(f, i == len(files)-1); err != nil {
			return fmt.Errorf("flush %q: %w", f.Name(), err)
		}
	}
	return nil
}

func fstat(f *os.File) (st unix.Stat_t, err error) {
	err = walk.Retry(func() error { return unix.Fstat(fd(f), &st) })
	return st, err
}

func lstatAt(dir *os.File, name string) (st unix.Stat_t, err error) {
	err = walk.Retry(func() error { return fstatat(fd(dir), name, &st, unix.AT_SYMLINK_NOFOLLOW) })
	return st, err
}

// openFolder opens a folder in dir that is on the device dev.
func openFolder(dir *os.File, name string, dev uint64) (*os.File, error) {
	f, err := openAt(fd(dir), name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	st, err := fstat(f)
	if err == nil && uint64(st.Dev) != dev {
		err = fmt.Errorf("%q is on another volume", name)
	}
	if err != nil {
		shut(f)
		return nil, err
	}
	return f, nil
}

func names(dir *os.File) ([]string, error) {
	// A new descriptor, because reading a folder moves the position of the open one.
	f, err := openAt(fd(dir), ".", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer shut(f)
	found, err := f.Readdirnames(-1)
	slices.Sort(found)
	return found, err
}

var validID = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// open checks the job and opens the folder at Root, but only if it is still the same one.
func (j Job) open() (*os.File, error) {
	if !validID.MatchString(j.ID) {
		return nil, fmt.Errorf("%q is no ID of a move", j.ID)
	}
	if j.Kind != plan.Folder && j.Kind != plan.Files {
		return nil, fmt.Errorf("unknown kind %q", j.Kind)
	}
	for _, path := range []string{j.Source, j.Root, j.Target} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
			return nil, fmt.Errorf("%q is not a full, clean path", path)
		}
	}
	way, err := j.way()
	if err != nil {
		return nil, err
	}
	if len(way) == 0 && j.Kind == plan.Folder {
		return nil, errors.New("the target is the destination itself")
	}
	if len(way) > 0 && plan.NameKey(way[0]) == plan.NameKey(stagingName) {
		return nil, errors.New("the target is in the staging folder")
	}
	root, err := openAt(unix.AT_FDCWD, j.Root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	st, err := fstat(root)
	if err == nil && idOf(&st) != (fileID{j.Dev, j.Ino}) {
		err = fmt.Errorf("%q is not the folder it was before; drive not mounted?", j.Root)
	}
	if err != nil {
		shut(root)
		return nil, err
	}
	return root, nil
}

// way has the names that lead from Root to Target.
func (j Job) way() ([]string, error) {
	rel, err := filepath.Rel(j.Root, j.Target)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("the target %q is not inside %q", j.Target, j.Root)
	}
	if rel == "." {
		return nil, nil
	}
	return strings.Split(rel, "/"), nil
}

// stage makes the staging folder of the move. The marker lists all that will be copied, so that Discard
// knows what belongs to it, and is on the disk before any of it.
func (j Job) stage(root *os.File, tree *node) (entry *os.File, err error) {
	if err := unix.Mkdirat(fd(root), stagingName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("create the staging folder: %w", err)
	}
	staging, err := openFolder(root, stagingName, j.Dev)
	if err != nil {
		return nil, err
	}
	defer shut(staging)
	if err := unix.Mkdirat(fd(staging), j.ID, 0o700); err != nil {
		return nil, fmt.Errorf("create the staging folder of move %s: %w", j.ID, err)
	}
	if entry, err = openFolder(staging, j.ID, j.Dev); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			shut(entry)
		}
	}()
	// Another owner of the staging folder could replace the checked copy. The new folder shows how the
	// destination names this user, which can differ from the local ID.
	shared, err := fstat(staging)
	if err != nil {
		return nil, err
	}
	if own, err := lstatAt(staging, j.ID); err != nil {
		return nil, err
	} else if own.Uid != shared.Uid {
		return nil, fmt.Errorf("the folder %s at the destination belongs to another user", stagingName)
	}
	if err := unix.Mkdirat(fd(entry), partial, 0o700); err != nil {
		return nil, err
	}
	f, err := openAt(fd(entry), newMarker, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriter(f)
	_, _ = fmt.Fprintln(w, j.title()) // Flush returns the first error
	_, _ = fmt.Fprintf(w, "%o\n", uint32(tree.st.Mode)&0o7777)
	tree.each(func(n *node) {
		if n != tree {
			_, _ = fmt.Fprintf(w, "%s %+q\n", n.kind(), n.path)
		}
	})
	if err := errors.Join(w.Flush(), flushOne(f, false), f.Close()); err != nil {
		return nil, fmt.Errorf("write the marker: %w", err)
	}
	if err := move(entry, newMarker, entry, marker); err != nil {
		return nil, err
	}
	return entry, flush(entry, staging, root)
}

func (j Job) title() string { return fmt.Sprintf("diskmap move %s %s", j.ID, j.Kind) }

// move renames without ever replacing anything.
func move(from *os.File, name string, to *os.File, newName string) error {
	err := walk.Retry(func() error { return rename(fd(from), name, fd(to), newName) })
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("the destination can't rename without the risk of replacing something: %w", err)
	} else if err != nil {
		return fmt.Errorf("rename to %q: %w", newName, err)
	}
	return nil
}

// staged is the staging folder of a move, with everything that belongs in it.
type staged struct {
	parent, dir *os.File
	dev         uint64
	marked      bool
	mode        uint32                    // of the source
	known       map[string]moves.FileKind // by path
	found       map[string]bool           // what walk came across
	doubles     bool                      // also the ._ files in which macOS can keep attributes
}

func (s *staged) close() {
	for _, f := range []*os.File{s.parent, s.dir} {
		if f != nil {
			shut(f)
		}
	}
}

// staged opens what Copy made. The error is fs.ErrNotExist if there is nothing.
func (j Job) staged(root *os.File) (_ *staged, err error) {
	s := &staged{dev: j.Dev, found: map[string]bool{}, known: map[string]moves.FileKind{newMarker: moves.Regular, partial: moves.Folder}}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	if s.parent, err = openFolder(root, stagingName, j.Dev); err != nil {
		return nil, err
	}
	if s.dir, err = openFolder(s.parent, j.ID, j.Dev); err != nil {
		return nil, err
	}
	f, err := openAt(fd(s.dir), marker, unix.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	} else if err != nil {
		return nil, err
	}
	defer shut(f)
	if st, err := fstat(f); err != nil {
		return nil, err
	} else if kindOf(&st) != unix.S_IFREG {
		return nil, errors.New("the marker is not a file")
	}
	text, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read the marker: %w", err)
	}
	title, list, _ := strings.Cut(string(text), "\n")
	mode, list, _ := strings.Cut(list, "\n")
	if title != j.title() {
		return nil, fmt.Errorf("the staging folder has no marker of move %s", j.ID)
	}
	bits, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		return nil, fmt.Errorf("the marker is damaged at %q", mode)
	}
	s.marked, s.mode = true, uint32(bits)
	s.known[marker], s.known[data] = moves.Regular, moves.Folder
	for line := range strings.Lines(list) {
		kind, quoted, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		path, err := strconv.Unquote(quoted)
		if err != nil || !slices.Contains([]string{string(moves.Regular), string(moves.Folder), string(moves.Link)}, kind) {
			return nil, fmt.Errorf("the marker is damaged at %q", line)
		}
		s.known[partial+"/"+path], s.known[data+"/"+path] = moves.FileKind(kind), moves.FileKind(kind)
	}
	return s, nil
}

// missing returns what the marker lists and walk didn't come across, neither in data nor at the target.
func (s *staged) missing() (paths []string) {
	for path := range s.known {
		if path, ok := strings.CutPrefix(path, data+"/"); ok && !s.found[data+"/"+path] {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

func (s *staged) complete() error {
	if gone := s.missing(); len(gone) > 0 {
		return fmt.Errorf("%q is missing from the copy", gone[0])
	}
	return nil
}

func (s *staged) knows(path string, kind uint32) bool {
	// A pipe or socket has no kind, like a path that isn't listed.
	if listed, ok := s.known[path]; ok && listed == kindName(kind) {
		return true
	}
	dir, name := filepath.Split(path)
	of, double := strings.CutPrefix(name, "._")
	return s.doubles && double && kind == unix.S_IFREG && s.known[dir+of] != ""
}

// purpose says what walk does with an item.
type purpose int

const (
	check  purpose = iota // note it in found, and stop at anything that doesn't belong to the move
	find                  // note it in found, and leave out anything else
	remove                // delete it, but not the marker, and stop at anything else
)

// walk goes through everything below dir, which has the path rel in known.
func (s *staged) walk(dir *os.File, rel string, do purpose) error {
	found, err := names(dir)
	if err != nil {
		return err
	}
	for _, name := range found {
		path := filepath.Join(rel, name)
		st, err := lstatAt(dir, name)
		if do == remove && errors.Is(err, fs.ErrNotExist) {
			continue // macOS removes a ._ file with its owner
		} else if err != nil {
			return fmt.Errorf("%q: %w", path, err)
		}
		if uint64(st.Dev) != s.dev || !s.knows(path, kindOf(&st)) {
			if do == find {
				continue
			}
			return fmt.Errorf("%q in the staging folder doesn't belong to the move", path)
		}
		if do != remove {
			s.found[path] = true
		}
		flags := 0
		if kindOf(&st) == unix.S_IFDIR {
			flags = unix.AT_REMOVEDIR
			if err := s.below(dir, name, path, do); err != nil {
				return err
			}
		}
		if do != remove || path == marker {
			continue
		}
		if err := unix.Unlinkat(fd(dir), name, flags); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %q: %w", path, err)
		}
		hook("removed", path)
	}
	return nil
}

func (s *staged) below(dir *os.File, name, path string, do purpose) error {
	f, err := openFolder(dir, name, s.dev)
	if err != nil {
		return err
	}
	defer shut(f)
	if do == remove {
		if err := unix.Fchmod(fd(f), 0o700); err != nil {
			return fmt.Errorf("make %q writable: %w", path, err)
		}
	}
	return s.walk(f, path, do)
}

// Discard removes the staged copy of a move, or what is left of it. It removes nothing if there is
// anything that Copy didn't make, or if a part was published. After Publish, it only cleans up. It can
// be repeated.
func Discard(j Job) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("discard the staged copy of move %s: %w", j.ID, err)
		}
	}()
	root, err := j.open()
	if err != nil {
		return err
	}
	defer shut(root)
	s, err := j.staged(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer s.close()
	s.doubles = true
	if err := s.walk(s.dir, "", check); err != nil {
		return err
	}
	if s.found[data] {
		if err := j.unpublished(root, s); err != nil {
			return err
		}
		// What is only half there must not look like a checked copy.
		if err := move(s.dir, data, s.dir, partial); err != nil {
			return err
		}
		if err := flush(s.dir); err != nil {
			return err
		}
	}
	if err := s.walk(s.dir, "", remove); err != nil {
		return err
	}
	if s.marked {
		// Without the marker, what is left could not be told from someone else's files.
		if err := flush(s.dir); err != nil {
			return err
		}
		if err := unix.Unlinkat(fd(s.dir), marker, 0); err != nil {
			return err
		}
	}
	if err := unix.Unlinkat(fd(s.parent), j.ID, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return flush(s.parent)
}

// unpublished returns an error if single files of the move are at the target already.
func (j Job) unpublished(root *os.File, s *staged) error {
	gone := len(s.missing())
	if j.Kind != plan.Files || gone == 0 {
		return nil
	}
	way, err := j.way()
	if err != nil {
		return err
	}
	to, err := j.follow(root, way, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer shut(to)
	if err := s.walk(to, data, find); err != nil {
		return err
	}
	if len(s.missing()) < gone {
		return fmt.Errorf("a part of it is already at the target %q, so publish the rest first", j.Target)
	}
	return nil
}

// Publish moves the checked copy to its target without replacing anything. Copy must have succeeded.
// If Publish fails or is interrupted, it can be repeated: it goes on where it stopped. It returns nil
// only if everything is at the target. The marker stays until Discard.
func Publish(j Job) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("publish %q: %w", j.Target, err)
		}
	}()
	root, err := j.open()
	if err != nil {
		return err
	}
	defer shut(root)
	s, err := j.staged(root)
	if err != nil {
		return err
	}
	defer s.close()
	if err := s.walk(s.dir, "", check); err != nil {
		return err
	}
	if s.found[partial] || !s.marked {
		return errors.New("the staged copy is not complete")
	}
	way, err := j.way()
	if err != nil {
		return err
	}
	waiting := s.found[data] // or else it is at the target
	if j.Kind == plan.Files {
		to, err := j.follow(root, way, waiting)
		if err != nil {
			return err
		}
		defer shut(to)
		return s.publishFiles(to, waiting)
	}
	if waiting {
		if err := s.complete(); err != nil {
			return err
		}
	}
	last := len(way) - 1
	to, err := j.follow(root, way[:last], waiting)
	if err != nil {
		return err
	}
	defer shut(to)
	return s.publishFolder(to, way[last], waiting)
}

// follow opens the folder that way leads to from root, and creates what is missing if asked to. It
// flushes the folders above it, because an earlier try may have been stopped before that.
func (j Job) follow(root *os.File, way []string, create bool) (*os.File, error) {
	at, err := openFolder(root, ".", j.Dev)
	if err != nil {
		return nil, err
	}
	for _, name := range way {
		next, err := openFolder(at, name, j.Dev)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err = free(at, name); err == nil {
				err = unix.Mkdirat(fd(at), name, 0o755)
			}
			if err == nil {
				next, err = openFolder(at, name, j.Dev)
			}
		}
		if err == nil {
			if err = flushOne(at, false); err != nil {
				shut(next)
			}
		}
		shut(at)
		if err != nil {
			return nil, fmt.Errorf("the way to the target: %w", err)
		}
		at = next
	}
	return at, nil
}

// free returns an error if dir has one of the names, or one that differs only in case or Unicode form.
func free(dir *os.File, wanted ...string) error {
	present, err := names(dir)
	if err != nil {
		return err
	}
	taken := make(map[string]string, len(present))
	for _, name := range present {
		taken[plan.NameKey(name)] = name
	}
	for _, name := range wanted {
		if _, err := lstatAt(dir, name); err == nil {
			return fmt.Errorf("%q: %w", name, fs.ErrExist)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%q: %w", name, err)
		}
		if other, found := taken[plan.NameKey(name)]; found {
			return fmt.Errorf("%q differs from %q only in case or Unicode form: %w", name, other, fs.ErrExist)
		}
	}
	return nil
}

func (s *staged) publishFolder(to *os.File, name string, waiting bool) error {
	if waiting {
		if err := free(to, name); err != nil {
			return err
		}
		// A folder that isn't writable can't get another parent.
		if err := s.chmod(s.dir, data, func(mode uint32) uint32 { return mode | 0o200 }); err != nil {
			return err
		}
		hook("publish", name)
		if err := move(s.dir, data, to, name); err != nil {
			return err
		}
	}
	at, err := openFolder(to, name, s.dev)
	if err != nil {
		return err
	}
	defer shut(at)
	if !waiting {
		if err := s.walk(at, data, find); err != nil {
			return err
		}
		if err := s.complete(); err != nil {
			return err
		}
	}
	// An earlier try may have been stopped before this.
	if err := s.chmod(to, name, func(mode uint32) uint32 {
		if was := mode & 0o777 &^ 0o200; mode&0o200 != 0 && (was == s.mode&0o777 || was == narrowed(s.mode)&0o777) {
			return mode &^ 0o200
		}
		return mode
	}); err != nil {
		return err
	}
	return flush(at, s.dir, to)
}

// chmod changes the permissions of a folder in dir if change returns others.
func (s *staged) chmod(dir *os.File, name string, change func(uint32) uint32) error {
	f, err := openFolder(dir, name, s.dev)
	if err != nil {
		return err
	}
	defer shut(f)
	st, err := fstat(f)
	if err != nil {
		return err
	}
	mode := uint32(st.Mode) & 0o7777
	if now := change(mode); now != mode {
		if err := unix.Fchmod(fd(f), now); err != nil {
			return fmt.Errorf("change the permissions of %q: %w", name, err)
		}
	}
	return nil
}

func (s *staged) publishFiles(to *os.File, waiting bool) error {
	if !waiting {
		return errors.Join(s.walk(to, data, find), s.complete(), flush(to))
	}
	from, err := openFolder(s.dir, data, s.dev)
	if err != nil {
		return err
	}
	defer shut(from)
	files, err := names(from)
	if err != nil {
		return err
	}
	if err := free(to, files...); err != nil {
		return err
	}
	// The others must have been published before.
	if err := errors.Join(s.walk(to, data, find), s.complete()); err != nil {
		return err
	}
	for _, name := range files {
		hook("publish", name)
		if err := move(from, name, to, name); err != nil {
			return err
		}
	}
	if err := flush(from, to); err != nil {
		return err
	}
	if err := unix.Unlinkat(fd(s.dir), data, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return flush(s.dir)
}
