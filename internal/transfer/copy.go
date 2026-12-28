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

// tolerance is how far a time may be off, because some filesystems round it.
const tolerance = 2e9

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

	sum   [sha256.Size]byte
	attrs map[string][sha256.Size]byte
	acl   bool
	lost  []string
}

func kindName(kind uint32) moves.FileKind {
	return map[uint32]moves.FileKind{unix.S_IFREG: moves.Regular, unix.S_IFDIR: moves.Folder, unix.S_IFLNK: moves.Link}[kind]
}

func (n *node) kind() moves.FileKind { return kindName(kindOf(&n.st)) }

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

var errChanged = errors.New("it was changed or replaced during the copy")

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
	ctx   context.Context
	files bool   // only the regular files directly in it
	avoid fileID // a folder that must not be in it
	dev   uint64
	links map[fileID]int // names of each file or link

	top     *node
	regular int
	need    int64 // the room for a copy, with holes in files filled
}

func list(ctx context.Context, dir *os.File, files bool, avoid fileID) (*lister, error) {
	st, err := fstat(dir)
	if err != nil {
		return nil, err
	}
	l := &lister{ctx: ctx, files: files, avoid: avoid, dev: uint64(st.Dev), links: map[fileID]int{}, top: &node{path: ".", st: st}}
	if err := l.add(dir, "", l.top); err != nil {
		return nil, err
	}
	if err := l.read(dir, l.top); err != nil {
		return nil, err
	}
	l.top.each(func(n *node) {
		if found := l.links[idOf(&n.st)]; err == nil && n.kind() != moves.Folder && uint64(n.st.Nlink) != uint64(found) {
			err = fmt.Errorf("%q has another hard link outside of what is copied", n.path)
		}
	})
	return l, err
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
		if n.st, err = lstatAt(dir, name); err != nil {
			return fmt.Errorf("%q: %w", n.path, err)
		}
		if l.files && n.kind() != moves.Regular {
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
	id := idOf(&n.st)
	if l.links[id]++; l.links[id] == 1 {
		l.need += max(n.st.Size, n.st.Blocks*512)
		if l.need < 0 { // it overflowed
			l.need = math.MaxInt64
		}
	}
	return nil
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

// openSource opens every folder on the way, so that none of them can be a link.
func (j Job) openSource() (*os.File, error) {
	at, err := openAt(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(j.Source[1:], "/") {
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
	dir, err := j.openSource()
	if err != nil {
		return nil, nil, err
	}
	l, err := list(ctx, dir, j.Kind == plan.Files, fileID{j.Dev, j.Ino})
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
			files, err = nil, fmt.Errorf("copy %q: %w", j.Source, err)
		}
	}()
	root, err := j.open()
	if err != nil {
		return nil, err
	}
	defer shut(root)
	source, listed, err := j.list(ctx)
	if err != nil {
		return nil, err
	}
	defer shut(source)
	if listed.regular == 0 {
		return nil, errors.New("it has no files, and the record of moves has no place for that")
	}
	if err := j.room(listed.need); err != nil {
		return nil, err
	}
	tree := listed.top
	hook("listed", "")

	entry, err := j.stage(root, tree)
	if err != nil {
		return nil, err
	}
	defer shut(entry)
	top, err := openFolder(entry, partial, j.Dev)
	if err != nil {
		return nil, err
	}
	defer shut(top)
	c := &copier{ctx: ctx, dev: j.Dev, top: top, copied: map[fileID]*node{}, buf: make([]byte, 1<<20)}
	if err := c.folder(source, top, tree); err != nil {
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("the destination already has this name, maybe in another spelling: %w", err)
		}
		return nil, fmt.Errorf("%q: %w", c.failed, err)
	}
	if j.Kind == plan.Folder {
		if err := finish(source, top, entry, partial, tree); err != nil {
			return nil, err
		}
	}
	// Reading back must show what is stored.
	if err := flush(top, entry); err != nil {
		return nil, err
	}
	hook("flushed", "")

	made, err := list(ctx, top, false, fileID{})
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
	hook("checked", "")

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
	// Some systems don't rename a folder that isn't writable. Publish restores the permissions.
	if err := chmod(entry, partial, j.Dev, func(mode uint32) uint32 { return mode | 0o200 }); err != nil {
		return nil, err
	}
	if err := move(entry, partial, entry, data); err != nil {
		return nil, err
	}
	return files, flush(top, entry)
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
	ctx    context.Context
	dev    uint64
	top    *os.File         // of the copy
	copied map[fileID]*node // what has several hard links, by its first name
	buf    []byte
	failed string // the first item with an error
}

func (c *copier) folder(in, out *os.File, n *node) error {
	for _, child := range n.children {
		if err := c.item(in, out, child); err != nil {
			c.failed = cmp.Or(c.failed, child.path)
			return err
		}
		hook("copied", child.path)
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
	if first, ok := c.copied[idOf(&n.st)]; ok {
		n.sum, n.attrs, n.acl = first.sum, first.attrs, first.acl
		return c.hardLink(first, out, n.name)
	}
	if n.st.Nlink > 1 {
		c.copied[idOf(&n.st)] = n
	}
	if n.kind() == moves.Link {
		return link(in, out, n)
	}
	return c.regular(in, out, n)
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
	if err := c.folder(from, to, n); err != nil {
		return err
	}
	return finish(from, to, out, n.name, n)
}

func link(in, out *os.File, n *node) error {
	if err := unix.Symlinkat(n.target, fd(out), n.name); err != nil {
		return err
	}
	if !linkAttributes {
		return finish(nil, nil, out, n.name, n)
	}
	from, err := openAt(fd(in), n.name, unix.O_RDONLY|linkFlag, 0)
	if err != nil {
		return err
	}
	defer shut(from)
	if err := n.unchanged(from); err != nil {
		return err
	}
	to, err := openAt(fd(out), n.name, unix.O_RDONLY|linkFlag, 0)
	if err != nil {
		return err
	}
	defer shut(to)
	return finish(from, to, out, n.name, n)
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
	if err := uncached(to); err != nil {
		return err
	}
	hook("opened", n.path)
	if n.sum, err = c.hash("read", from, into(to), n); err != nil {
		return err
	}
	if err := finish(from, to, out, n.name, n); err != nil {
		return err
	}
	return n.unchanged(from)
}

type reader func([]byte) (int, error)

func (r reader) Read(b []byte) (int, error) { return r(b) }

// hash reads a file as long as it was listed, and also writes it to w. step is for hook.
func (c *copier) hash(step string, f *os.File, w io.Writer, n *node) (sum [sha256.Size]byte, err error) {
	h := sha256.New()
	// One byte more shows that the file grows, without following it forever.
	limited := io.LimitReader(f, n.st.Size+1)
	size, err := io.CopyBuffer(io.MultiWriter(h, w), reader(func(b []byte) (int, error) {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		hook(step, n.path)
		return limited.Read(b)
	}), c.buf)
	if err == nil && size != n.st.Size {
		err = errChanged
	}
	return [sha256.Size]byte(h.Sum(nil)), err
}

func (c *copier) hardLink(first *node, out *os.File, name string) error {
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
	if err := linkat(fd(dir), first.name, fd(out), name, 0); err != nil {
		return fmt.Errorf("make a hard link to %q: %w", first.path, err)
	}
	return nil
}

// finish gives a copy what belongs to it besides its contents, and flushes it. Folders come after
// everything in them, because filling one changes its time. in and out are nil for a link without
// attributes.
func finish(in, out, parent *os.File, name string, n *node) (err error) {
	if in != nil {
		if n.attrs, err = attributes(in, out); err != nil {
			return err
		}
		if n.acl, err = hasACL(in); err != nil {
			return fmt.Errorf("read the ACL: %w", err)
		}
	}
	// A destination may refuse the owner, permissions and creation time. The check notes what is missing.
	mode := uint32(n.st.Mode) & 0o7777
	_, posix := n.attrs["system.posix_acl_access"]
	if fchownat(fd(parent), name, int(n.st.Uid), int(n.st.Gid), unix.AT_SYMLINK_NOFOLLOW) != nil || n.acl || posix {
		mode = narrowed(mode)
	}
	if n.kind() != moves.Link {
		_ = unix.Fchmod(fd(out), mode)
	}
	if err := walk.Retry(func() error {
		return unix.UtimesNanoAt(fd(parent), name, []unix.Timespec{n.st.Atim, n.st.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
	}); err != nil {
		return fmt.Errorf("set the time: %w", err)
	}
	if out == nil {
		return nil
	}
	_ = setCreated(out, n.created)
	if n.kind() == moves.Link {
		return nil // flushed with its folder
	}
	if err := flushOne(out, false); err != nil {
		return fmt.Errorf("flush: %w", err)
	}
	return nil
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
	case want.target != got.target:
		return differs("link target")
	case want.kind() == moves.Regular && want.st.Size != got.st.Size:
		return differs("size")
	}
	var f *os.File
	if want.kind() != moves.Link || linkAttributes {
		flags := 0
		if want.kind() == moves.Link {
			flags = linkFlag
		}
		var err error
		if f, err = openAt(fd(dir), got.name, unix.O_RDONLY|flags, 0); err != nil {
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
	switch want.kind() {
	case moves.Folder:
		return v.folder(want, got, f)
	case moves.Regular:
		if v.read[idOf(&got.st)] {
			return nil
		}
		v.read[idOf(&got.st)] = got.st.Nlink > 1
		if err := uncached(f); err != nil {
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
	a, b := idOf(&want.st), idOf(&got.st)
	if to, ok := v.to[a]; ok && to != b {
		return fmt.Errorf("%q is no longer a hard link", want.path)
	}
	if from, ok := v.from[b]; ok && from != a {
		return fmt.Errorf("%q and another file became the same one", want.path)
	}
	v.to[a], v.from[b] = b, a
	if apart(want.st.Mtim, got.st.Mtim) {
		return fmt.Errorf("%q has another modification time", want.path)
	}
	var lost []string
	if f != nil {
		attrs, err := attributes(f, nil)
		if err != nil {
			return fmt.Errorf("%q: %w", want.path, err)
		}
		for _, attr := range slices.Sorted(maps.Keys(want.attrs)) {
			if sum, ok := attrs[attr]; ok && sum == want.attrs[attr] {
				continue
			} else if mustKeep(attr) {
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
	if want.st.Uid != got.st.Uid || want.st.Gid != got.st.Gid {
		lost = append(lost, "owner")
	}
	if want.kind() != moves.Link && want.st.Mode != got.st.Mode {
		lost = append(lost, "permissions")
	}
	if want.created != (unix.Timespec{}) && apart(want.created, got.created) {
		lost = append(lost, "creation time")
	}
	if want.flags&^got.flags != 0 {
		lost = append(lost, fmt.Sprintf("flags %#x", want.flags&^got.flags))
	}
	want.lost = lost
	return nil
}

func apart(a, b unix.Timespec) bool {
	d := a.Nano() - b.Nano()
	return d > tolerance || d < -tolerance
}
