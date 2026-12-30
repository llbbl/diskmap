package transfer

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/walk"
)

// Tolerance is the one that a plan compares with.
const Tolerance = plan.Tolerance

// maxSeconds is the last second that a record in nanoseconds can hold.
const maxSeconds = math.MaxInt64/1_000_000_000 - 1

// node is an item as it was listed. What is below details is only known once it was copied.
type node struct {
	path     string // as in moves.File
	name     string
	st       unix.Stat_t
	created  unix.Timespec
	flags    uint32
	target   string // of a link
	children []*node
	recorded *moves.File // from Job.Only, or nil

	sum   [sha256.Size]byte
	attrs map[string][sha256.Size]byte
	acl   bool
	lost  []string
	made  identity // of the copy
}

func kindName(kind uint32) moves.FileKind {
	return map[uint32]moves.FileKind{unix.S_IFREG: moves.Regular, unix.S_IFDIR: moves.Folder, unix.S_IFLNK: moves.Link}[kind]
}

func (n *node) kind() moves.FileKind { return kindName(kindOf(&n.st)) }

// asked is what the copy should have, apart from its size and contents.
func (n *node) asked() moves.File {
	if n.recorded != nil {
		return *n.recorded
	}
	return n.file()
}

// group is the same for all names that should be hard links of each other in the copy.
func (n *node) group() fileID {
	if n.recorded != nil {
		return fileID{n.recorded.Dev, n.recorded.Ino}
	}
	return idOf(&n.st)
}

func (n *node) each(do func(*node)) {
	do(n)
	for _, child := range n.children {
		child.each(do)
	}
}

// stamp is what changes if an item is changed or replaced.
type stamp struct {
	id                 fileID
	mode               uint32
	links              uint64
	size, mtime, ctime int64
}

func stampOf(st *unix.Stat_t) stamp {
	return stamp{idOf(st), uint32(st.Mode), uint64(st.Nlink), st.Size, st.Mtim.Nano(), st.Ctim.Nano()}
}

var errChanged = errors.New("it was changed or replaced")

// unchanged returns an error unless f is what was listed as n.
func (n *node) unchanged(f *os.File) error {
	st, err := fstat(f)
	if err == nil && stampOf(&st) != stampOf(&n.st) {
		err = errChanged
	}
	return err
}

// same returns an error unless both lists are equal. The folder of single files may have changed itself.
func same(a, b *node, files bool) error {
	if !files && stampOf(&a.st) != stampOf(&b.st) || a.target != b.target || idOf(&a.st) != idOf(&b.st) {
		return fmt.Errorf("%q: %w", a.path, errChanged)
	}
	if !slices.EqualFunc(a.children, b.children, func(a, b *node) bool { return a.name == b.name }) {
		return fmt.Errorf("the items in %q: %w", a.path, errChanged)
	}
	for i := range a.children {
		if err := same(a.children[i], b.children[i], false); err != nil {
			return err
		}
	}
	return nil
}

// lister lists a folder without opening any file in it.
type lister struct {
	ctx    context.Context
	files  bool   // only the regular files directly in it
	avoid  fileID // a folder that must not be in it
	dev    uint64
	links  map[fileID]int         // names of each file or link
	only   map[string]*moves.File // what wasn't found yet of Job.Only, by path, or nil
	groups map[fileID]int         // names of each file or link in the copy, if that is from Job.Only
	shares                        // only for match

	top     *node
	regular int
	need    int64 // the room for a copy, with holes in files filled
}

func list(ctx context.Context, dir *os.File, files bool, avoid fileID, only map[string]*moves.File) (*lister, error) {
	st, err := fstat(dir)
	if err != nil {
		return nil, err
	}
	l := &lister{ctx: ctx, files: files, avoid: avoid, dev: uint64(st.Dev), links: map[fileID]int{}, only: only, groups: map[fileID]int{},
		top: &node{path: ".", st: st}}
	if !files && !l.pick(l.top) {
		return nil, errors.New("the list of the move doesn't have the folder itself")
	}
	if err := l.add(dir, "", l.top); err != nil {
		return nil, err
	}
	if err := l.read(dir, l.top); err != nil {
		return nil, err
	}
	if len(l.only) > 0 {
		return nil, fmt.Errorf("%q is in the list of the move, but it is missing, or the folder that it is in isn't in the list", slices.Min(slices.Collect(maps.Keys(l.only))))
	}
	return l, l.enclosed()
}

// pick reports whether n is to be copied, and notes what Job.Only says about it.
func (l *lister) pick(n *node) bool {
	if l.only == nil {
		return true
	}
	n.recorded = l.only[n.path]
	delete(l.only, n.path)
	return n.recorded != nil
}

// enclosed returns an error if a file has a name that isn't in the list.
func (l *lister) enclosed() (err error) {
	l.top.each(func(n *node) {
		if found := l.links[idOf(&n.st)]; err == nil && n.kind() != moves.Folder && uint64(n.st.Nlink) != uint64(found) {
			err = fmt.Errorf("%q has another hard link outside of what is copied", n.path)
		}
	})
	return err
}

// linked counts the names that share their file or link with another name in the copy.
func (l *lister) linked() (n int) {
	names := l.links
	if l.only != nil {
		names = l.groups
	}
	for _, count := range names {
		if count > 1 {
			n += count
		}
	}
	return n
}

func (l *lister) read(dir *os.File, in *node) error {
	found, err := names(dir)
	if err != nil {
		return fmt.Errorf("%q: %w", in.path, err)
	}
	for _, name := range found {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		n := &node{path: filepath.Join(in.path, name), name: name}
		if !l.pick(n) {
			continue
		}
		if n.st, err = lstatAt(dir, name); err != nil {
			return fmt.Errorf("%q: %w", n.path, err)
		}
		if l.files && n.kind() != moves.Regular {
			if n.recorded != nil {
				return fmt.Errorf("%q is in the list of single files, but it isn't one", n.path)
			}
			continue
		}
		if err := l.add(dir, name, n); err != nil {
			return fmt.Errorf("%q: %w", n.path, err)
		}
		in.children = append(in.children, n)
		if n.kind() == moves.Folder {
			if err := l.enter(dir, n); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l *lister) enter(dir *os.File, n *node) error {
	f, err := openFolder(dir, n.name, l.dev)
	if err != nil {
		return fmt.Errorf("%q: %w", n.path, err)
	}
	defer shut(f)
	if err := n.unchanged(f); err != nil {
		return fmt.Errorf("%q: %w", n.path, err)
	}
	return l.read(f, n)
}

// add checks an item and completes its details.
func (l *lister) add(dir *os.File, name string, n *node) (err error) {
	switch {
	case placeholder(&n.st):
		return errors.New("it is in the cloud, and a copy would download it")
	case uint64(n.st.Dev) != l.dev:
		return errors.New("it is on another volume")
	case idOf(&n.st) == l.avoid:
		return errors.New("it is the destination")
	case n.kind() == "":
		return errors.New("it is a socket, pipe or device")
	case n.recorded != nil && n.recorded.Kind != n.kind():
		return fmt.Errorf("it is a %s, but a %s in the list of the move", n.kind(), n.recorded.Kind)
	}
	if n.created, n.flags, err = details(fd(dir), name, &n.st); err != nil {
		return err
	}
	for _, t := range []unix.Timespec{n.st.Mtim, n.created} {
		if sec, _ := t.Unix(); sec < -maxSeconds || sec > maxSeconds {
			return errors.New("its time can't be recorded")
		}
	}
	if n.kind() == moves.Link {
		if n.target, err = readLink(dir, name); err != nil {
			return err
		} else if n.target == "" {
			return errors.New("it is a link without a target")
		}
	}
	if n.kind() == moves.Folder {
		return nil
	}
	if n.kind() == moves.Regular {
		l.regular++
	}
	id, names := idOf(&n.st), l.links
	names[id]++
	if n.recorded != nil {
		id, names = n.group(), l.groups
		names[id]++
	}
	if names[id] == 1 {
		l.need += max(n.st.Size, n.st.Blocks*512)
		if l.need < 0 { // it overflowed
			l.need = math.MaxInt64
		}
	}
	return nil
}

// openItem opens a file, a folder or a link itself.
func openItem(dir *os.File, name string, kind moves.FileKind) (*os.File, error) {
	if kind == moves.Link {
		return openLink(dir, name)
	}
	return openAt(fd(dir), name, unix.O_RDONLY, 0)
}

func readLink(dir *os.File, name string) (string, error) {
	for size := 1024; ; size *= 2 {
		buf := make([]byte, size)
		var n int
		if err := walk.Retry(func() (err error) {
			n, err = unix.Readlinkat(fd(dir), name, buf)
			return err
		}); err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
}

func (j Job) openSource() (*os.File, error) { return j.openWay(strings.Split(j.Source[1:], "/")) }

// openWay opens every folder on the way from /, so that none of them can be a link.
func (j Job) openWay(way []string) (*os.File, error) {
	at, err := openAt(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	for _, name := range way {
		next, err := openAt(fd(at), name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		shut(at)
		if err != nil {
			return nil, err
		}
		at = next
		st, err := fstat(at)
		if err == nil && idOf(&st) == (fileID{j.Dev, j.Ino}) {
			err = errors.New("it is in the destination")
		}
		if err != nil {
			shut(at)
			return nil, err
		}
	}
	return at, nil
}

func (j Job) list(ctx context.Context) (*os.File, *lister, error) {
	var only map[string]*moves.File
	if j.Only != nil {
		only = make(map[string]*moves.File, len(j.Only))
		for i := range j.Only {
			f := &j.Only[i]
			if only[f.Path] != nil {
				return nil, nil, fmt.Errorf("%q is twice in the list of the move", f.Path)
			} else if f.Ino == 0 { // which would make all such files hard links of each other
				return nil, nil, fmt.Errorf("the list of the move can't tell %q from another file", f.Path)
			}
			only[f.Path] = f
		}
	}
	dir, err := j.openSource()
	if err != nil {
		return nil, nil, err
	}
	l, err := list(ctx, dir, j.Kind == plan.Files, fileID{j.Dev, j.Ino}, only)
	if err != nil {
		shut(dir)
		return nil, nil, err
	}
	return dir, l, nil
}

// room returns an error unless need fits with plan.Margin to spare.
func (j Job) room(need int64) error {
	volume, err := lookup(j.Root)
	if err != nil {
		return err
	}
	if free := int64(min(volume.Free, math.MaxInt64)); need > free-plan.Margin {
		return fmt.Errorf("not enough room at the destination: %s free, but it needs %s, and %s must be left", text.Size(free), text.Size(need), text.Size(plan.Margin))
	}
	return nil
}

// Copy copies the source into the staging folder below Root, reads the copy back, and returns what the
// source has. If it fails, what it made stays until Discard. A program that has a file mapped into
// memory can change it without new times until it closes it, so whoever removes originals must read them
// again.
func Copy(ctx context.Context, j Job) (files []moves.File, err error) {
	defer func() {
		if err != nil {
			if errors.Is(err, errChanged) {
				err = fmt.Errorf("%w during the copy", err)
			}
			files, err = nil, fmt.Errorf("copy %q: %w", j.Source, err)
		}
	}()
	root, err := j.open()
	if err != nil {
		return nil, err
	}
	defer shut(root)
	if j.Limits.NoExclusiveRename && j.Kind == plan.Files {
		return nil, errSingleFiles
	}
	source, listed, err := j.list(ctx)
	if err != nil {
		return nil, err
	}
	defer shut(source)
	if listed.regular == 0 {
		return nil, errors.New("it has no files, and the record of moves has no place for that")
	}
	if n := listed.linked(); n > 0 && j.Limits.NoHardLinks {
		return nil, fmt.Errorf("the destination has no hard links, and %d files of this folder are hard links of each other", n)
	}
	if err := j.room(listed.need); err != nil {
		return nil, err
	}
	tree := listed.top
	j.hook("listed", "")

	entry, top, journal, err := j.stage(root, tree)
	if err != nil {
		return nil, err
	}
	defer shut(entry)
	defer shut(top)
	defer shut(journal)
	c := &copier{ctx: ctx, dev: j.Dev, top: top, journal: journal, copied: map[fileID]*node{}, buf: make([]byte, 1<<20),
		progress: j.Progress, hook: j.hook}
	if err := c.folder(source, top, tree); err != nil {
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("the destination already has this name, maybe in another spelling: %w", err)
		}
		return nil, fmt.Errorf("%q: %w", c.failed, err)
	}
	if j.Kind == plan.Folder {
		if err := finish(source, top, tree); err != nil {
			return nil, err
		}
	}
	// Reading back must show what is stored.
	if err := flush(journal, top, entry); err != nil {
		return nil, err
	}
	j.hook("flushed", "")

	made, err := list(ctx, top, false, fileID{}, nil)
	if err != nil {
		return nil, fmt.Errorf("check the copy: %w", err)
	}
	v := &verifier{copier: c, to: map[fileID]fileID{}, from: map[fileID]fileID{}, read: map[fileID]bool{}}
	if j.Kind == plan.Folder {
		err = v.metadata(tree, made.top, top)
	}
	if err == nil {
		err = v.folder(tree, made.top, top)
	}
	if err != nil {
		return nil, fmt.Errorf("check the copy: %w", err)
	}
	j.hook("checked", "")

	again, now, err := j.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("check the original again: %w", err)
	}
	shut(again)
	if err := same(tree, now.top, j.Kind == plan.Files); err != nil {
		return nil, err
	}
	tree.each(func(n *node) {
		if n.path != "." || j.Kind == plan.Folder {
			files = append(files, n.file())
		}
	})
	// An item can change after it was read back, while the others still are.
	after, err := list(ctx, top, false, fileID{}, nil)
	if err == nil {
		err = same(made.top, after.top, false)
	}
	if err != nil {
		return nil, fmt.Errorf("check the copy again: %w", err)
	}
	j.hook("compared", "")
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Some systems don't rename a folder that isn't writable. Publish restores the permissions.
	if mode := uint32(after.top.st.Mode) & 0o7777; mode&0o200 == 0 {
		if err := unix.Fchmod(fd(top), mode|0o200); err != nil {
			return nil, fmt.Errorf("make the copy writable: %w", err)
		}
	}
	if err := j.restage(entry, partial, data); err != nil {
		return nil, err
	}
	if err := flush(top, entry); err != nil {
		return nil, err
	}
	// Nobody could find or remove the copy if one of these had been replaced.
	return files, errors.Join(leadsTo(entry, data, top), leadsTo(entry, marker, journal), j.reaches([]string{stagingName, j.ID}, entry))
}

func (n *node) file() moves.File {
	f := moves.File{Path: n.path, Kind: n.kind(), SHA256: n.sum, Mtime: n.st.Mtim.Nano(), Mode: uint32(n.st.Mode) & 0o7777,
		UID: n.st.Uid, GID: n.st.Gid, Created: n.created.Nano(), Target: n.target, Dev: uint64(n.st.Dev), Ino: n.st.Ino,
		Ctime: n.st.Ctim.Nano(), Lost: strings.Join(n.lost, ", ")}
	if f.Kind != moves.Folder {
		f.Size = n.st.Size
	}
	return f
}

type copier struct {
	ctx     context.Context
	dev     uint64
	top     *os.File         // of the copy
	journal *os.File         // the marker, open for more lines
	copied  map[fileID]*node // what has several hard links, by its first name
	buf     []byte
	failed  string // the first item with an error

	progress func(back bool, n int)
	hook     func(step, path string)
}

func (c *copier) folder(in, out *os.File, n *node) error {
	for _, child := range n.children {
		if err := c.item(in, out, child); err != nil {
			c.failed = cmp.Or(c.failed, child.path)
			return err
		}
		c.hook("copied", child.path)
	}
	return nil
}

func (c *copier) item(in, out *os.File, n *node) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if n.kind() == moves.Folder {
		return c.subfolder(in, out, n)
	}
	if first, ok := c.copied[n.group()]; ok {
		if idOf(&first.st) != idOf(&n.st) {
			if err := c.alike(in, first, n); err != nil {
				return err
			}
		}
		n.sum, n.attrs, n.acl, n.made = first.sum, first.attrs, first.acl, first.made
		return c.hardLink(first, out, n)
	}
	if n.st.Nlink > 1 || n.recorded != nil {
		c.copied[n.group()] = n
	}
	if n.kind() == moves.Link {
		return c.link(in, out, n)
	}
	return c.regular(in, out, n)
}

// alike reads n and returns an error if it can't become a hard link of first, which is another file in the source.
func (c *copier) alike(in *os.File, first, n *node) error {
	alone := *c
	alone.copied = map[fileID]*node{} // or else original would take n for one that was read
	if err := alone.original(in, n); err != nil {
		return err
	}
	if n.kind() != first.kind() || n.sum != first.sum || !maps.Equal(n.attrs, first.attrs) {
		return fmt.Errorf("it was a hard link of %q, but now they differ", first.path)
	}
	return nil
}

func (c *copier) subfolder(in, out *os.File, n *node) error {
	from, err := openAt(fd(in), n.name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer shut(from)
	if err := n.unchanged(from); err != nil {
		return err
	}
	if err := unix.Mkdirat(fd(out), n.name, 0o700); err != nil {
		return err
	}
	to, err := openFolder(out, n.name, c.dev)
	if err != nil {
		return err
	}
	defer shut(to)
	if err := c.note(out, n, to); err != nil {
		return err
	}
	if err := c.folder(from, to, n); err != nil {
		return err
	}
	return finish(from, to, n)
}

// note writes to the marker that Copy made the open item f. It only just did, so f must be empty and
// have no other name, or else it was replaced since.
func (c *copier) note(dir *os.File, n *node, f *os.File) error {
	st, err := fstat(f)
	if err != nil {
		return err
	}
	empty := st.Nlink == 1 && (n.kind() == moves.Link || st.Size == 0)
	if n.kind() == moves.Folder {
		found, err := names(f)
		if err != nil {
			return err
		}
		empty = len(found) == 0
	}
	if kindOf(&st) != kindOf(&n.st) || !empty {
		return errors.New("it was replaced at the destination")
	}
	if n.made, err = identify(f, "", &st); err != nil {
		return err
	}
	return c.noted(dir, n)
}

func (c *copier) noted(dir *os.File, n *node) error {
	_, err := writeLine(c.journal, madeLine(n.made, n.path))
	if err == nil {
		return nil
	}
	// Discard would refuse it, and there is nothing in it yet.
	if st, statErr := lstatAt(dir, n.name); statErr == nil && st.Ino == n.made.ino {
		flags := 0
		if n.kind() == moves.Folder {
			flags = unix.AT_REMOVEDIR
		}
		_ = unix.Unlinkat(fd(dir), n.name, flags)
	}
	return fmt.Errorf("write to the marker: %w", err)
}

func (c *copier) link(in, out *os.File, n *node) error {
	if err := unix.Symlinkat(n.asked().Target, fd(out), n.name); err != nil {
		return err
	}
	to, err := openLink(out, n.name)
	if err != nil {
		return err
	}
	defer shut(to)
	if err := c.note(out, n, to); err != nil {
		return err
	}
	if !linkAttributes {
		return finish(nil, to, n)
	}
	from, err := openLink(in, n.name)
	if err != nil {
		return err
	}
	defer shut(from)
	if err := n.unchanged(from); err != nil {
		return err
	}
	return finish(from, to, n)
}

func (c *copier) regular(in, out *os.File, n *node) (err error) {
	from, err := openAt(fd(in), n.name, unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer shut(from)
	if err := n.unchanged(from); err != nil {
		return err
	}
	to, err := openAt(fd(out), n.name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, to.Close()) }()
	if err := c.note(out, n, to); err != nil {
		return err
	}
	if err := noCache(to); err != nil {
		return err
	}
	c.hook("opened", n.path)
	if n.sum, err = c.hash("read", from, into(to), n); err != nil {
		return err
	}
	if err := finish(from, to, n); err != nil {
		return err
	}
	return n.unchanged(from)
}

type reader func([]byte) (int, error)

func (r reader) Read(b []byte) (int, error) { return r(b) }

// hash reads a file as long as it was listed, and also writes it to w. step is for hook and progress.
func (c *copier) hash(step string, f *os.File, w io.Writer, n *node) (sum [sha256.Size]byte, err error) {
	h := sha256.New()
	// One byte more shows that the file grows, without following it forever.
	limited := io.LimitReader(f, n.st.Size+1)
	size, err := io.CopyBuffer(io.MultiWriter(h, w), reader(func(b []byte) (int, error) {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		c.hook(step, n.path)
		n, err := limited.Read(b)
		if c.progress != nil {
			c.progress(step == "reread", n)
		}
		return n, err
	}), c.buf)
	if err == nil && size != n.st.Size {
		err = errChanged
	}
	return [sha256.Size]byte(h.Sum(nil)), err
}

func (c *copier) hardLink(first *node, out *os.File, n *node) error {
	dir, err := openFolder(c.top, ".", c.dev)
	if err != nil {
		return err
	}
	way := strings.Split(first.path, "/")
	for _, name := range way[:len(way)-1] {
		next, err := openFolder(dir, name, c.dev)
		shut(dir)
		if err != nil {
			return err
		}
		dir = next
	}
	defer shut(dir)
	if st, err := lstatAt(dir, first.name); err != nil {
		return err
	} else if st.Ino != first.made.ino {
		return fmt.Errorf("%q was replaced at the destination", first.path)
	}
	if err := linkat(fd(dir), first.name, fd(out), n.name, 0); err != nil {
		return fmt.Errorf("make a hard link to %q: %w", first.path, err)
	}
	return c.noted(out, n)
}

// finish gives a copy what belongs to it besides its contents, and flushes it. Folders come after
// everything in them, because filling one changes its time. All of it goes through the open copy, because
// its name could lead to another file by now. in is nil for a link without attributes.
func finish(in, out *os.File, n *node) (err error) {
	if in != nil {
		if n.attrs, err = attributes(in, out); err != nil {
			return err
		}
		if n.acl, err = hasACL(in); err != nil {
			return fmt.Errorf("read the ACL: %w", err)
		}
	}
	// A destination may refuse the owner, permissions and creation time. The check notes what is missing.
	as := n.asked()
	mode := as.Mode
	if chown(out, int(as.UID), int(as.GID)) != nil || n.losesACL() {
		mode = narrowed(mode)
	}
	if n.kind() != moves.Link {
		_ = unix.Fchmod(fd(out), mode)
	}
	if err := walk.Retry(func() error { return setTimes(out, n.st.Atim, unix.NsecToTimespec(as.Mtime)) }); err != nil {
		return fmt.Errorf("set the time: %w", err)
	}
	_ = setCreated(out, unix.NsecToTimespec(as.Created))
	if n.kind() == moves.Link {
		return nil // flushed with its folder
	}
	if err := flushOne(out, false); err != nil {
		return fmt.Errorf("flush: %w", err)
	}
	return nil
}

const posixACL = "system.posix_acl_access"

// losesACL reports whether the permissions can belong to an ACL that the copy won't have. The ACL of a recorded item is
// in Lost if the source didn't keep it. A POSIX ACL that the source has can be the recorded one or newer, and counts
// either way.
func (n *node) losesACL() bool {
	if _, posix := n.attrs[posixACL]; posix || n.recorded == nil {
		return posix || n.acl
	}
	lost := strings.Split(n.recorded.Lost, ", ")
	return slices.Contains(lost, "ACL") || slices.Contains(lost, posixACL)
}

// narrowed returns the permissions for a copy that may get another owner or group, or loses an ACL. The
// group can do no more than everyone, and nothing runs as another user.
func narrowed(mode uint32) uint32 {
	return mode &^ (unix.S_ISUID | unix.S_ISGID | 0o070&^(mode&0o007<<3))
}

// attributes returns a hash of each extended attribute of in, and copies them to out unless it is nil.
func attributes(in, out *os.File) (map[string][sha256.Size]byte, error) {
	found, err := value(func(buf []byte) (int, error) { return unix.Flistxattr(fd(in), buf) })
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("list the extended attributes: %w", err)
	}
	var sums map[string][sha256.Size]byte
	for attr := range bytes.SplitSeq(found, []byte{0}) {
		attr := string(attr)
		if attr == "" || bySystem(attr) {
			continue
		}
		content, err := value(func(buf []byte) (int, error) { return unix.Fgetxattr(fd(in), attr, buf) })
		if err != nil {
			return nil, fmt.Errorf("read the attribute %q: %w", attr, err)
		}
		if sums == nil {
			sums = map[string][sha256.Size]byte{}
		}
		sums[attr] = sha256.Sum256(content)
		if out == nil || !mustKeep(attr) {
			continue
		}
		if err := walk.Retry(func() error { return fsetxattr(fd(out), attr, content, 0) }); err != nil {
			return nil, fmt.Errorf("the destination can't keep the attribute %q: %w", attr, err)
		}
	}
	return sums, nil
}

// value asks for the size of something and then for its contents.
func value(get func([]byte) (int, error)) ([]byte, error) {
	var n int
	ask := func(buf []byte) error {
		return walk.Retry(func() (err error) {
			n, err = get(buf)
			return err
		})
	}
	if err := ask(nil); err != nil || n == 0 {
		return nil, err
	}
	buf := make([]byte, n)
	err := ask(buf)
	return buf[:max(n, 0)], err
}

// verifier compares the copy with what was read from the source.
type verifier struct {
	*copier
	to, from map[fileID]fileID // which copy belongs to which original, and the reverse
	read     map[fileID]bool   // copies with several names that were read
	foreign  bool              // another program made the copy, so it may not be on the drive yet
}

func (v *verifier) folder(want, got *node, dir *os.File) error {
	made := map[string]*node{}
	for _, n := range got.children {
		made[n.name] = n
	}
	for _, w := range want.children {
		g, ok := made[w.name]
		if !ok {
			return fmt.Errorf("%q is missing, or has another spelling there", w.path)
		}
		delete(made, w.name)
		if err := v.item(w, g, dir); err != nil {
			return err
		}
	}
	for _, g := range made {
		return fmt.Errorf("%q is only in the copy", g.path)
	}
	return nil
}

func (v *verifier) item(want, got *node, dir *os.File) error {
	if err := v.ctx.Err(); err != nil {
		return err
	}
	differs := func(what string) error { return fmt.Errorf("%q has another %s", want.path, what) }
	switch {
	case want.kind() != got.kind():
		return differs("kind")
	case want.asked().Target != got.target:
		return differs("link target")
	case want.kind() == moves.Regular && want.st.Size != got.st.Size:
		return differs("size")
	}
	var f *os.File
	if want.kind() != moves.Link || linkAttributes {
		var err error
		if f, err = openItem(dir, got.name, want.kind()); err != nil {
			return err
		}
		defer shut(f)
		if err := got.unchanged(f); err != nil {
			return fmt.Errorf("%q: %w", want.path, err)
		}
	}
	if err := v.metadata(want, got, f); err != nil {
		return err
	}
	if got.st.Ino != want.made.ino {
		return fmt.Errorf("%q was replaced", want.path)
	}
	switch want.kind() {
	case moves.Folder:
		if err := v.folder(want, got, f); err != nil || !v.foreign {
			return err
		}
		if err := flushOne(f, false); err != nil {
			return fmt.Errorf("%q: flush: %w", want.path, err)
		}
	case moves.Regular:
		if v.read[idOf(&got.st)] {
			return nil
		}
		v.read[idOf(&got.st)] = got.st.Nlink > 1
		if v.foreign {
			if err := store(f, got.st.Size); err != nil {
				return fmt.Errorf("%q: %w", want.path, err)
			}
		}
		if err := noCache(f); err != nil {
			return err
		}
		sum, err := v.hash("reread", f, io.Discard, got)
		if err != nil {
			return fmt.Errorf("%q: %w", want.path, err)
		}
		if sum != want.sum {
			return differs("content")
		}
	}
	return nil
}

// metadata compares everything but the contents. f is the open copy, or nil for a link without attributes.
func (v *verifier) metadata(want, got *node, f *os.File) error {
	as := want.asked()
	a, b := want.group(), idOf(&got.st)
	if to, ok := v.to[a]; ok && to != b {
		return fmt.Errorf("%q is no longer a hard link", want.path)
	}
	if from, ok := v.from[b]; ok && from != a {
		return fmt.Errorf("%q and another file became the same one", want.path)
	}
	v.to[a], v.from[b] = b, a
	if apart(unix.NsecToTimespec(as.Mtime), got.st.Mtim) {
		return fmt.Errorf("%q has another modification time", want.path)
	}
	var lost []string
	if f != nil {
		attrs, err := attributes(f, nil)
		if err != nil {
			return fmt.Errorf("%q: %w", want.path, err)
		}
		for _, attr := range lostAttributes(want.attrs, attrs) {
			if mustKeep(attr) {
				return fmt.Errorf("%q has another extended attribute %q", want.path, attr)
			}
			lost = append(lost, attr)
		}
		for attr := range attrs {
			if _, ok := want.attrs[attr]; !ok && mustKeep(attr) {
				return fmt.Errorf("%q has another extended attribute %q", want.path, attr)
			}
		}
	}
	if want.acl {
		lost = append(lost, "ACL") // never copied, because its users and groups can differ there
	}
	if as.UID != got.st.Uid || as.GID != got.st.Gid {
		lost = append(lost, "owner")
	}
	if want.kind() != moves.Link && as.Mode != uint32(got.st.Mode)&0o7777 {
		lost = append(lost, "permissions")
	}
	if as.Created != 0 && apart(unix.NsecToTimespec(as.Created), got.created) {
		lost = append(lost, "creation time")
	}
	if want.flags&^got.flags != 0 {
		lost = append(lost, fmt.Sprintf("flags %#x", want.flags&^got.flags))
	}
	want.lost = lost
	return nil
}

// lostAttributes returns the names of those that got doesn't have, or not with the same value.
func lostAttributes(want, got map[string][sha256.Size]byte) (lost []string) {
	for _, attr := range slices.Sorted(maps.Keys(want)) {
		if sum, ok := got[attr]; !ok || sum != want[attr] {
			lost = append(lost, attr)
		}
	}
	return lost
}

func apart(a, b unix.Timespec) bool { return plan.Apart(a, b) }
