// Package transfer copies one entry of a plan to its destination and checks the copy. It opens the
// original only for reading. Only Remove deletes anything of it, after it has read the copy again.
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
	// Limits must be the same in every call for one move, because they change how its marker is read.
	Limits Limits
	// Only, unless nil, is the list of an earlier move whose copy is the source now: Copy takes just these items, with the
	// permissions, owner, times, link targets and hard links of the list. In what it returns, Lost then compares owner,
	// permissions and creation time with the list, but ACLs, attributes and flags with the source. Whether the contents
	// are still those of the list is for the caller to compare. Publish then makes no folder that is missing on the way.
	Only []moves.File
	// Progress, unless nil, gets how many bytes were just read, from the original or back from the copy.
	// The copy waits for it.
	Progress func(back bool, n int)
	// Discarding, unless nil, is called by Discard once nothing is in its way, before it removes anything.
	// If it fails, everything stays.
	Discarding func() error
	// Removing is the same for Remove, once all originals and copies are proven, but it must not be nil.
	Removing func() error
	// Left, unless nil, gets the reason why Discard leaves a folder at the target that could be from Publish.
	Left func(reason error)
	// Hook, unless nil, gets each step with the path it is about. It is for tests, which change something then.
	Hook func(step, path string)
}

func (j Job) hook(step, path string) {
	if j.Hook != nil {
		j.Hook(step, path)
	}
}

// Staging is the folder of this move at the destination, which exists until Discard.
func (j Job) Staging() string { return filepath.Join(StagingIn(j.Root), j.ID) }

// Checked is where the staging folder has the copy from when it was checked until it is at the target.
func (j Job) Checked() string { return filepath.Join(j.Staging(), data) }

// StagingIn is the folder at a destination that holds the staging folders of all moves.
func StagingIn(root string) string { return filepath.Join(root, stagingName) }

// The staging folder of a move has the marker, and the copy as partial until it is checked, then as data.
const (
	stagingName = ".diskmap-staging"
	marker      = "marker"
	newMarker   = "marker.new"
	partial     = "partial"
	data        = "data"
)

// Tests replace these to imitate other filesystems.
var (
	into        = func(f *os.File) io.Writer { return f }
	placeholder = walk.Placeholder
	lookup      = mount.Lookup
	fstatat     = unix.Fstatat
	fsetxattr   = unix.Fsetxattr
	linkat      = unix.Linkat
	chown       = setOwner
	fchmod      = unix.Fchmod
	noCache     = uncached
	writeLine   = (*os.File).WriteString
	rename      = renameNew
	renameOver  = unix.Renameat
	sameVolume  = func(a, b uint64) bool { return a == b }
	forget      = invalidate
	birth       = details
	flushOne    = func(f *os.File, drive bool) error {
		if drive {
			return f.Sync() // on macOS, this also flushes the cache of the drive itself
		}
		return walk.Retry(func() error { return unix.Fsync(fd(f)) })
	}
)

// NoCache makes reads of f get what the drive holds, as far as the system allows.
func NoCache(f *os.File) error { return noCache(f) }

type fileID struct{ dev, ino uint64 }

func idOf(st *unix.Stat_t) fileID { return fileID{uint64(st.Dev), st.Ino} }

// identity tells what Copy made from anything else that has the same name later.
type identity struct {
	ino  uint64
	born int64
}

func identify(dir *os.File, name string, st *unix.Stat_t) (identity, error) {
	at, err := born(fd(dir), name)
	return identity{st.Ino, at}, err
}

func identityOf(f *os.File) (identity, error) {
	st, err := fstat(f)
	if err != nil {
		return identity{}, err
	}
	return identify(f, "", &st)
}

// leadsTo returns an error unless name in dir is the open item f.
func leadsTo(dir *os.File, name string, f *os.File) error {
	want, err := fstat(f)
	if err != nil {
		return err
	}
	if st, err := lstatAt(dir, name); err != nil {
		return err
	} else if idOf(&st) != idOf(&want) {
		return fmt.Errorf("%q was replaced", name)
	}
	return nil
}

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

// stage makes the staging folder of the move and an empty folder in it for the copy, top. The marker
// lists all that will be copied, so that Discard knows what belongs to it, and is on the disk before any
// of it. It stays open for more lines, because its name could lead to another file later.
func (j Job) stage(root *os.File, tree *node) (entry, top, journal *os.File, err error) {
	if err := unix.Mkdirat(fd(root), stagingName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, nil, nil, fmt.Errorf("create the staging folder: %w", err)
	}
	staging, err := openFolder(root, stagingName, j.Dev)
	if err != nil {
		return nil, nil, nil, err
	}
	defer shut(staging)
	if err := unix.Mkdirat(fd(staging), j.ID, 0o700); err != nil {
		return nil, nil, nil, fmt.Errorf("create the staging folder of move %s: %w", j.ID, err)
	}
	if entry, err = openFolder(staging, j.ID, j.Dev); err != nil {
		return nil, nil, nil, err
	}
	opened := []*os.File{entry} // a return with an error clears the results
	defer func() {
		if err != nil {
			for _, f := range opened {
				shut(f)
			}
		}
	}()
	// Another owner of the staging folder could replace the checked copy. The new folder shows how the
	// destination names this user, which can differ from the local ID.
	shared, err := fstat(staging)
	if err != nil {
		return nil, nil, nil, err
	}
	if own, err := lstatAt(staging, j.ID); err != nil {
		return nil, nil, nil, err
	} else if own.Uid != shared.Uid {
		return nil, nil, nil, fmt.Errorf("the folder %s at the destination belongs to another user", stagingName)
	}
	if err := unix.Mkdirat(fd(entry), partial, 0o700); err != nil {
		return nil, nil, nil, err
	}
	if top, err = openFolder(entry, partial, j.Dev); err != nil {
		return nil, nil, nil, err
	}
	opened = append(opened, top)
	id, err := identityOf(top)
	if err != nil {
		return nil, nil, nil, err
	}
	name := newMarker
	if j.Limits.NoExclusiveRename {
		name = marker // a later run sees by its text whether it is complete
	}
	f, err := openAt(fd(entry), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, nil, err
	}
	opened = append(opened, f)
	w := bufio.NewWriter(f)
	_, _ = fmt.Fprintln(w, j.title()) // Flush returns the first error
	_, _ = fmt.Fprintf(w, "%o\n", tree.asked().Mode)
	tree.each(func(n *node) {
		if n != tree {
			_, _ = fmt.Fprintf(w, "%s %+q\n", n.kind(), n.path)
		}
	})
	_, _ = w.WriteString(madeLine(id, "."))
	if err := errors.Join(w.Flush(), flushOne(f, false)); err != nil {
		return nil, nil, nil, fmt.Errorf("write the marker: %w", err)
	}
	if name != marker {
		if err := move(entry, name, entry, marker); err != nil {
			return nil, nil, nil, err
		}
	}
	return entry, top, f, flush(entry, staging, root)
}

// madeLine is what the marker gets for each item once it is there. Without it, Discard refuses the item.
func madeLine(id identity, path string) string {
	return fmt.Sprintf("made %d %d %+q\n", id.ino, id.born, path)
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

// restage renames the folder of the copy inside the staging folder of the move. Without an exclusive rename,
// it can replace an empty folder that someone else makes there right after the checks. A file could only be
// replaced if the copy was also swapped for a file in that instant.
func (j Job) restage(entry *os.File, name, newName string) error {
	if !j.Limits.NoExclusiveRename {
		return move(entry, name, entry, newName)
	}
	if err := free(entry, newName); err != nil {
		return err
	}
	if st, err := lstatAt(entry, name); err != nil {
		return fmt.Errorf("%q: %w", name, err)
	} else if kindOf(&st) != unix.S_IFDIR { // only a folder never replaces anything with content
		return fmt.Errorf("%q was replaced", name)
	}
	if err := walk.Retry(func() error { return renameOver(fd(entry), name, fd(entry), newName) }); err != nil {
		return fmt.Errorf("rename to %q: %w", newName, err)
	}
	return nil
}

// item is something that belongs to the move.
type item struct {
	kind moves.FileKind
	id   identity // zero if Copy didn't get to it
}

// staged is the staging folder of a move, with everything that belongs in it.
type staged struct {
	job         Job
	parent, dir *os.File
	way         []step // from the root to the folder that is being changed
	dev         uint64
	marked      bool
	mode        uint32          // of the source
	known       map[string]item // by path
	found       map[string]bool // what walk came across
	held        identity        // of the last holder in the marker
	size, whole int64           // of the marker, and without a last line that was cut off
}

// step is an open folder and where it was found.
type step struct {
	in   *os.File
	name string
	f    *os.File
}

// inPlace returns an error unless the folder that is being changed is still in the staging folder at the
// destination. An open folder stays open when one above it is moved to somewhere else.
func (s *staged) inPlace() error {
	root, err := s.job.open()
	if err != nil {
		return err
	}
	shut(root)
	for _, at := range s.way {
		if err := leadsTo(at.in, at.name, at.f); err != nil {
			return fmt.Errorf("the staging folder was moved: %w", err)
		}
	}
	return nil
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
	s := &staged{job: j, dev: j.Dev, found: map[string]bool{}, known: map[string]item{}}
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
	s.way = []step{{root, stagingName, s.parent}, {s.parent, j.ID, s.dir}}
	text, id, err := readMarker(s.dir, marker)
	if errors.Is(err, fs.ErrNotExist) {
		return s, j.unmarked(s, newMarker)
	} else if err != nil {
		return nil, err
	}
	if j.Limits.NoExclusiveRename && torn(text) {
		return s, j.unmarked(s, marker)
	}
	title, list, _ := strings.Cut(text, "\n")
	mode, list, _ := strings.Cut(list, "\n")
	if title != j.title() {
		return nil, fmt.Errorf("the staging folder has no marker of move %s", j.ID)
	}
	bits, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		return nil, fmt.Errorf("the marker is damaged at %q", mode)
	}
	s.marked, s.mode = true, uint32(bits)
	s.size, s.whole = int64(len(text)), int64(strings.LastIndexByte(text, '\n')+1)
	s.known[marker] = item{moves.Regular, id}
	s.known[partial], s.known[data] = item{kind: moves.Folder}, item{kind: moves.Folder}
	for line := range strings.Lines(list) {
		if !strings.HasSuffix(line, "\n") {
			break // Copy was stopped while it wrote this
		}
		if err := s.read(strings.TrimSuffix(line, "\n")); err != nil {
			return nil, fmt.Errorf("the marker is damaged at %q", line)
		}
	}
	return s, nil
}

// torn reports whether a marker ends before the line for the folder of the copy, the last one that stage writes.
func torn(text string) bool {
	_, made, _ := strings.Cut(text, "\nmade ")
	return !strings.Contains(made, "\n")
}

// unmarked is for a Copy that was stopped before the marker was complete, so before it copied anything.
// name is what the incomplete marker is called.
func (j Job) unmarked(s *staged, name string) error {
	if st, err := lstatAt(s.dir, partial); err == nil {
		id, err := identify(s.dir, partial, &st)
		if err != nil {
			return err
		}
		s.known[partial] = item{moves.Folder, id}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	text, id, err := readMarker(s.dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if title := j.title() + "\n"; !strings.HasPrefix(text, title) && !strings.HasPrefix(title, text) {
		return fmt.Errorf("%q in the staging folder doesn't belong to the move", name)
	}
	s.known[name] = item{moves.Regular, id}
	return nil
}

func readMarker(dir *os.File, name string) (string, identity, error) {
	f, err := openAt(fd(dir), name, unix.O_RDONLY, 0)
	if err != nil {
		return "", identity{}, err
	}
	defer shut(f)
	if st, err := fstat(f); err != nil {
		return "", identity{}, err
	} else if kindOf(&st) != unix.S_IFREG {
		return "", identity{}, errors.New("the marker is not a file")
	}
	text, err := io.ReadAll(f)
	if err != nil {
		return "", identity{}, fmt.Errorf("read the marker: %w", err)
	}
	id, err := identityOf(f)
	return string(text), id, err
}

// read adds what a line of the marker says to known.
func (s *staged) read(line string) error {
	kind, rest, _ := strings.Cut(line, " ")
	var id identity
	if kind == "holder" {
		if _, err := fmt.Sscanf(rest, "%d %d", &id.ino, &id.born); err != nil {
			return err
		} else if holderLine(id) != line+"\n" {
			return errors.New("it has something else in it")
		}
		s.held = id
		return nil
	}
	if kind == "made" {
		var quoted string
		if _, err := fmt.Sscanf(rest, "%d %d %q", &id.ino, &id.born, &quoted); err != nil {
			return err
		}
		rest = strconv.Quote(quoted)
	}
	path, err := strconv.Unquote(rest)
	if err != nil {
		return err
	}
	it := item{kind: moves.FileKind(kind)}
	if kind == "made" {
		var listed bool
		if it, listed = s.known[filepath.Join(partial, path)]; !listed {
			return errors.New("it isn't listed")
		}
		it.id = id
	} else if !slices.Contains([]moves.FileKind{moves.Regular, moves.Folder, moves.Link}, it.kind) {
		return errors.New("unknown kind")
	}
	s.known[filepath.Join(partial, path)], s.known[filepath.Join(data, path)] = it, it
	return nil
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
	for _, path := range s.missing() {
		// Finder removes and rewrites this file as it likes, also in a copy that is half at its target.
		if s.known[data+"/"+path].kind != moves.Regular || filepath.Base(path) != ".DS_Store" {
			return fmt.Errorf("%q is missing from the copy", path)
		}
	}
	return nil
}

// owns reports whether Copy made an item. A name and a kind alone could be someone else's.
func (s *staged) owns(dir *os.File, name, path string, st *unix.Stat_t) (bool, error) {
	it, ok := s.known[path]
	if !ok || it.kind != kindName(kindOf(st)) {
		return false, nil
	}
	id, err := identify(dir, name, st)
	return err == nil && id == it.id, err
}

// still returns an error unless name in dir is the item that belongs at path, and dir is where it was. It
// comes right before a rename or removal, because both can have changed since walk saw it.
func (s *staged) still(dir *os.File, name, path string) error {
	if err := s.inPlace(); err != nil {
		return err
	}
	st, err := lstatAt(dir, name)
	if err != nil {
		return err
	}
	if ours, err := s.owns(dir, name, path, &st); err != nil {
		return err
	} else if !ours {
		return fmt.Errorf("%q was replaced", path)
	}
	return nil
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
		if do == remove {
			if err := s.inPlace(); err != nil {
				return err
			}
		}
		st, err := lstatAt(dir, name)
		if do == remove && errors.Is(err, fs.ErrNotExist) {
			continue // macOS removes a ._ file with its owner
		} else if err != nil {
			return fmt.Errorf("%q: %w", path, err)
		}
		ours, err := s.owns(dir, name, path, &st)
		if err != nil {
			return fmt.Errorf("%q: %w", path, err)
		}
		if uint64(st.Dev) != s.dev || !ours {
			if do == find {
				continue
			}
			return fmt.Errorf("%q doesn't belong to the move, or nothing shows that it does", path)
		}
		if do != remove {
			s.found[path] = true
		}
		flags := 0
		if kindOf(&st) == unix.S_IFDIR {
			flags = unix.AT_REMOVEDIR
			if err := s.below(dir, name, path, st.Ino, do); err != nil {
				return err
			}
		}
		if do != remove || path == marker {
			continue
		}
		if flags != 0 {
			if err := s.still(dir, name, path); err != nil {
				return err
			}
		}
		if err := unix.Unlinkat(fd(dir), name, flags); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %q: %w", path, err)
		}
		s.job.hook("removed", path)
	}
	return nil
}

func (s *staged) below(dir *os.File, name, path string, ino uint64, do purpose) error {
	f, err := openFolder(dir, name, s.dev)
	if err != nil {
		return err
	}
	defer shut(f)
	if st, err := fstat(f); err != nil {
		return err
	} else if st.Ino != ino {
		return fmt.Errorf("%q was replaced", path)
	}
	if do == remove {
		if err := unix.Fchmod(fd(f), 0o700); err != nil {
			return fmt.Errorf("make %q writable: %w", path, err)
		}
	}
	if do == remove {
		s.way = append(s.way, step{dir, name, f})
		defer func() { s.way = s.way[:len(s.way)-1] }()
	}
	return s.walk(f, path, do)
}

// Place is where an item of a checked copy is.
type Place int

const (
	Nowhere   Place = iota // or something else has taken its place
	Staged                 // in the folder Checked
	Published              // at the target
)

// Changed is an error about something that is no longer as Copy and Publish left it, or as it was Listed. Every
// other error is about reading, and can pass by itself.
type Changed struct{ error }

func (e Changed) Unwrap() error { return e.error }

// Inspect returns the place of each item of a checked copy by its path below the source, and changes
// nothing. Another item with the same name, size and time doesn't count. It returns an error if the staging
// folder has anything that Copy didn't make.
func Inspect(j Job) (map[string]Place, error) {
	root, err := j.open()
	if err != nil {
		return nil, err
	}
	defer shut(root)
	where, err := j.inspect(root)
	var number unix.Errno
	// These two are for a link or a file where a folder should be.
	if err != nil && (!errors.As(err, &number) || number == unix.ELOOP || number == unix.ENOTDIR) {
		err = Changed{err}
	}
	return where, err
}

func (j Job) inspect(root *os.File) (where map[string]Place, err error) {
	s, err := j.staged(root)
	if err != nil {
		return nil, err
	}
	defer s.close()
	for _, it := range s.known {
		if it.id == (identity{}) { // which a checked copy has for each item
			return nil, errors.New("the marker of the staging folder is damaged")
		}
	}
	if err := s.walk(s.dir, "", check); err != nil {
		return nil, err
	}
	if s.found[partial] {
		return nil, errors.New("the staged copy is not complete")
	}
	where = map[string]Place{}
	note := func(at Place) {
		for path := range s.found {
			if rel, err := filepath.Rel(data, path); err == nil && filepath.IsLocal(rel) && where[rel] == Nowhere {
				where[rel] = at
			}
		}
	}
	note(Staged)
	// With all of it staged, what is on the way to the target says nothing about the copy.
	if s.found[data] && (j.Kind == plan.Folder || len(s.missing()) == 0) {
		return where, nil
	}
	way, err := j.way()
	if err != nil {
		return nil, err
	}
	to, err := j.reach(way)
	if errors.Is(err, fs.ErrNotExist) {
		return where, nil
	} else if err != nil {
		return nil, err
	}
	defer shut(to)
	if j.Kind == plan.Folder {
		if id, err := identityOf(to); err != nil {
			return nil, err
		} else if id != s.known[data].id {
			return where, nil
		}
		s.found[data] = true
	}
	if err := s.walk(to, data, find); err != nil {
		return nil, err
	}
	note(Published)
	return where, nil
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
	discarding := j.Discarding
	if discarding == nil {
		discarding = func() error { return nil }
	}
	s, err := j.staged(root)
	if errors.Is(err, fs.ErrNotExist) {
		return discarding()
	} else if err != nil {
		return Unrecognized{err}
	}
	defer s.close()
	if err := s.walk(s.dir, "", check); err != nil {
		return Unrecognized{err}
	}
	if s.found[data] {
		if err := j.unpublished(s); err != nil {
			return err
		}
		if _, err := j.dropHolder(s, false); err != nil {
			return err
		}
	}
	if err := discarding(); err != nil {
		return err
	}
	if s.found[data] {
		if left, err := j.dropHolder(s, true); err != nil {
			return err
		} else if left != nil && j.Left != nil {
			j.Left(left)
		}
		if err := s.still(s.dir, data, data); err != nil {
			return err
		}
		// What is only half there must not look like a checked copy.
		if err := j.restage(s.dir, data, partial); err != nil {
			return err
		}
		if err := flush(s.dir); err != nil {
			return err
		}
	}
	if err := s.walk(s.dir, "", remove); err != nil {
		return err
	}
	if _, ok := s.known[marker]; ok { // complete or torn
		// Without the marker, what is left could not be told from someone else's files.
		if err := flush(s.dir); err != nil {
			return err
		}
		if err := s.still(s.dir, marker, marker); err != nil {
			return err
		}
		if err := unix.Unlinkat(fd(s.dir), marker, 0); err != nil {
			return err
		}
		j.hook("removed", marker)
	}
	if err := s.inPlace(); err != nil {
		return err
	}
	if err := unix.Unlinkat(fd(s.parent), j.ID, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return flush(s.parent)
}

// Unrecognized is for a staging folder that Discard doesn't recognize, which can also be its own after a power loss. What
// it wraps leaves out the advice, which is wrong where that folder can have the last good copy.
type Unrecognized struct{ error }

func (e Unrecognized) Error() string {
	return e.error.Error() + ". You can delete that folder by hand if nothing in it is yours and you don't need this copy any more"
}

func (e Unrecognized) Unwrap() error { return e.error }

// unpublished returns an error if single files of the move are at the target already.
func (j Job) unpublished(s *staged) error {
	gone := len(s.missing())
	if j.Kind != plan.Files || gone == 0 {
		return nil
	}
	way, err := j.way()
	if err != nil {
		return err
	}
	to, err := j.reach(way)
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

// Publish moves the checked copy to its target without replacing anything but its own empty folder there, which it
// only needs without an exclusive rename. Copy must have succeeded.
// If Publish fails or is interrupted, it can be repeated: it goes on where it stopped. It returns nil
// only if everything is at the target, except for a regular .DS_Store that is gone. The marker stays until
// Discard. A folder must hold nothing else when it is published, but a repeated call accepts other files
// there, because it can be in use by then.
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
	create := waiting && j.Only == nil
	if j.Kind == plan.Files {
		if waiting && j.Limits.NoExclusiveRename { // before follow makes the folders on the way
			return errSingleFiles
		}
		to, err := j.follow(root, way, create)
		if err != nil {
			return err
		}
		defer shut(to)
		return j.publishFiles(s, to, way, waiting)
	}
	last := len(way) - 1
	to, err := j.follow(root, way[:last], create)
	if err != nil {
		return err
	}
	defer shut(to)
	return j.publishFolder(s, to, way, waiting)
}

var errSingleFiles = errors.New("the destination can't rename without the risk of replacing something, so there is no safe way to put single files in place there")

// follow opens the folder that way leads to from root, and creates what is missing if asked to. It
// flushes the folders above it, because an earlier try may have been stopped before that. New folders are
// private, because a file can rely on a private folder above its source.
func (j Job) follow(root *os.File, way []string, create bool) (*os.File, error) {
	at, err := openFolder(root, ".", j.Dev)
	if err != nil {
		return nil, err
	}
	for _, name := range way {
		next, err := openFolder(at, name, j.Dev)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err = free(at, name); err == nil {
				err = unix.Mkdirat(fd(at), name, 0o700)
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

// reach opens the folder that way leads to from Root. Unlike follow, it only reads.
func (j Job) reach(way []string) (*os.File, error) {
	at, err := j.open()
	for _, name := range way {
		if err != nil {
			break
		}
		var next *os.File
		next, err = openFolder(at, name, j.Dev)
		shut(at)
		at = next
	}
	if err != nil {
		return nil, fmt.Errorf("the way to %q: %w", filepath.Join(way...), err)
	}
	return at, nil
}

// reaches returns an error unless way still leads from Root to the open folder to. A folder that is
// renamed or moved away takes what is open in it along.
func (j Job) reaches(way []string, to *os.File) error {
	at, err := j.reach(way)
	if err != nil {
		return err
	}
	defer shut(at)
	return leadsTo(at, ".", to)
}

func (j Job) publishFolder(s *staged, to *os.File, way []string, waiting bool) error {
	name, way := way[len(way)-1], way[:len(way)-1]
	if waiting {
		var holder *os.File
		if j.Limits.NoExclusiveRename {
			var err error
			if holder, err = s.holder(to, name); err != nil {
				return err
			}
		}
		if holder != nil {
			defer shut(holder)
		} else if err := free(to, name); err != nil {
			return err
		}
		j.hook("publish", name)
		s.found = map[string]bool{}
		if err := errors.Join(s.walk(s.dir, "", check), s.complete()); err != nil {
			return err
		}
		if err := j.reaches(way, to); err != nil {
			return err
		}
		if err := s.still(s.dir, data, data); err != nil {
			return err
		}
		if j.Limits.NoExclusiveRename {
			if err := j.replaceHolder(s, to, way, name, holder); err != nil {
				return err
			}
		} else if err := move(s.dir, data, to, name); err != nil {
			return err
		}
		j.hook("published", name)
	}
	at, err := openFolder(to, name, s.dev)
	if err != nil {
		return err
	}
	defer shut(at)
	if id, err := identityOf(at); err != nil {
		return err
	} else if id != s.known[data].id {
		return errors.New("the folder at the target is not the copy")
	}
	// What was there before the rename says nothing about now.
	s.found = map[string]bool{}
	others := find
	if waiting {
		others = check
	}
	if err := errors.Join(s.walk(at, data, others), s.complete()); err != nil {
		return err
	}
	if err := s.restore(at); err != nil {
		return err
	}
	if err := flush(at, s.dir, to); err != nil {
		return err
	}
	return errors.Join(j.reaches(way, to), leadsTo(to, name, at))
}

// restore takes back that the staged folder was writable. An earlier try may have been stopped before.
func (s *staged) restore(f *os.File) error {
	st, err := fstat(f)
	if err != nil {
		return err
	}
	mode := uint32(st.Mode) & 0o7777
	if was := mode & 0o777 &^ 0o200; mode&0o200 == 0 || was != s.mode&0o777 && was != narrowed(s.mode)&0o777 {
		return nil
	}
	if err := unix.Fchmod(fd(f), mode&^0o200); err != nil {
		return fmt.Errorf("change the permissions: %w", err)
	}
	return nil
}

func (j Job) publishFiles(s *staged, to *os.File, way []string, waiting bool) error {
	if !waiting {
		return errors.Join(s.walk(to, data, find), s.complete(), flush(to), j.reaches(way, to))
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
	s.way = append(s.way, step{s.dir, data, from})
	// The others must have been published before.
	if err := errors.Join(s.walk(to, data, find), s.complete()); err != nil {
		return err
	}
	for _, name := range files {
		j.hook("publish", name)
		if err := j.reaches(way, to); err != nil {
			return err
		}
		if err := s.still(from, name, filepath.Join(data, name)); err != nil {
			return err
		}
		if err := move(from, name, to, name); err != nil {
			return err
		}
		j.hook("published", name)
	}
	if err := flush(from, to); err != nil {
		return err
	}
	s.found = map[string]bool{}
	if err := errors.Join(s.walk(to, data, find), s.complete(), j.reaches(way, to)); err != nil {
		return err
	}
	s.way = s.way[:len(s.way)-1]
	if err := s.still(s.dir, data, data); err != nil {
		return err
	}
	if err := unix.Unlinkat(fd(s.dir), data, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return flush(s.dir)
}
