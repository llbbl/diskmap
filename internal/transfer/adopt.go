package transfer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/walk"
)

// Adopt compares the source with what is at Target already, and returns what Copy would for a copy there. It only
// reads, except that it flushes what is there, and needs no ID. The error names the first item that isn't as a copy
// would be.
func Adopt(ctx context.Context, j Job) (files []moves.File, err error) {
	defer func() {
		if err != nil {
			if errors.Is(err, errChanged) {
				err = fmt.Errorf("%w meanwhile", err)
			}
			files, err = nil, fmt.Errorf("compare %q with what is at %q: %w", j.Source, j.Target, err)
		}
	}()
	j.ID = "0" // open wants one, and nothing here is named by it
	root, err := j.open()
	if err != nil {
		return nil, err
	}
	shut(root)
	source, listed, err := j.list(ctx)
	if err != nil {
		return nil, err
	}
	defer shut(source)
	if listed.regular == 0 {
		return nil, errors.New("it has no files, and the record of moves has no place for that")
	}
	if sameVolume(listed.dev, j.Dev) {
		return nil, errors.New("both are on the same volume")
	}
	tree := listed.top
	var from shares
	if from.source, err = shareOf(j.Source); err != nil {
		return nil, err
	}
	if from.target, err = shareOf(j.Root); err != nil {
		return nil, err
	}
	way, err := j.way()
	if err != nil {
		return nil, err
	}
	top, err := j.reach(way)
	if err != nil {
		return nil, err
	}
	defer shut(top)
	if err := j.settle(way); err != nil {
		return nil, fmt.Errorf("the way to the target: %w", err)
	}
	there, err := j.match(ctx, top, tree, from)
	if err != nil {
		return nil, fmt.Errorf("at the destination, %w", err)
	}
	j.hook("listed", "")

	c := &copier{ctx: ctx, dev: j.Dev, copied: map[fileID]*node{}, buf: make([]byte, 1<<20), progress: j.Progress, hook: j.hook}
	if j.Kind == plan.Folder {
		err = tree.describe(source)
	}
	if err == nil {
		err = c.originals(source, tree)
	}
	if err != nil {
		return nil, fmt.Errorf("the original %q: %w", cmp.Or(c.failed, "."), err)
	}
	j.hook("read", "")
	v := &verifier{copier: c, to: map[fileID]fileID{}, from: map[fileID]fileID{}, read: map[fileID]bool{}, foreign: true}
	if j.Kind == plan.Folder {
		err = v.metadata(tree, there, top)
	}
	if err == nil {
		err = v.folder(tree, there, top)
	}
	if err == nil {
		err = flush(top)
	}
	if err != nil {
		return nil, fmt.Errorf("at the destination, %w", err)
	}
	j.hook("checked", "")

	// An item can change after it was read, while the others still are.
	again, now, err := j.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("check the original again: %w", err)
	}
	shut(again)
	if err := same(tree, now.top, j.Kind == plan.Files); err != nil {
		return nil, fmt.Errorf("the original %w", err)
	}
	after, err := j.match(ctx, top, tree, from)
	if err == nil {
		err = same(there, after, j.Kind == plan.Files)
	}
	if err != nil {
		return nil, fmt.Errorf("at the destination, %w", err)
	}
	if err := errors.Join(ctx.Err(), j.reaches(way, top)); err != nil {
		return nil, err
	}
	tree.each(func(n *node) {
		if n.path != "." || j.Kind == plan.Folder {
			files = append(files, n.file())
		}
	})
	return files, nil
}

// settle flushes the folders on the way to the target, as follow does for a copy. One that is spelled differently there
// is refused, although some filesystems open it.
func (j Job) settle(way []string) error {
	for i, name := range way {
		dir, err := j.reach(way[:i])
		if err != nil {
			return err
		}
		found, err := names(dir)
		if err == nil && !slices.Contains(found, name) {
			err = fmt.Errorf("%q %w", filepath.Join(way[:i+1]...), errSpelling)
		}
		if err == nil {
			err = flushOne(dir, false)
		}
		shut(dir)
		if err != nil {
			return err
		}
	}
	return nil
}

var errSpelling = errors.New("has a name there that differs in case or Unicode form")

// store writes an open file of another program to the drive and drops it from the cache, so that reading it shows what
// the drive holds.
func store(f *os.File, size int64) error {
	if err := flushOne(f, false); err != nil {
		return fmt.Errorf("flush: %w", err)
	}
	if size == 0 { // which can't be mapped
		return nil
	}
	if err := forget(f, size); err != nil {
		return fmt.Errorf("drop it from the cache: %w", err)
	}
	return nil
}

// invalidate drops an open file from the cache of macOS, where uncached only covers what is read after it. Without
// MS_SYNC, it could throw away what was written to the file but isn't on the drive.
func invalidate(f *os.File, size int64) (err error) {
	m, err := unix.Mmap(fd(f), 0, int(size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unix.Munmap(m)) }()
	return walk.Retry(func() error { return unix.Msync(m, unix.MS_SYNC|unix.MS_INVALIDATE) })
}

// match lists what is at the target, by the names of the source. What can be told without reading comes first, because
// reading can take hours.
func (j Job) match(ctx context.Context, top *os.File, want *node, from shares) (*node, error) {
	st, err := fstat(top)
	if err != nil {
		return nil, err
	}
	l := &lister{ctx: ctx, files: j.Kind == plan.Files, dev: j.Dev, links: map[fileID]int{}, shares: from, top: &node{path: ".", st: st}}
	if err := l.add(top, "", l.top); err != nil {
		return nil, err
	}
	if !l.files {
		if err := counterpart(want, l.top, from); err != nil {
			return nil, err
		}
	}
	if err := l.match(top, want, l.top); err != nil {
		return nil, err
	}
	return l.top, l.enclosed()
}

func (l *lister) match(dir *os.File, want, in *node) error {
	found, err := names(dir)
	if err != nil {
		return fmt.Errorf("%q: %w", want.path, err)
	}
	there, wanted := map[string]int{}, map[string]bool{}
	for _, name := range found {
		there[plan.NameKey(name)]++
	}
	for _, w := range want.children {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		n, key := &node{path: w.path, name: w.name}, plan.NameKey(w.name)
		switch {
		case there[key] == 0:
			return fmt.Errorf("%q is missing", w.path)
		case wanted[key] || there[key] != 1:
			return fmt.Errorf("%q can't be told from a name that differs only in case or Unicode form", w.path)
		case !slices.Contains(found, w.name):
			return fmt.Errorf("%q %w", w.path, errSpelling)
		}
		wanted[key] = true
		if n.st, err = lstatAt(dir, w.name); err == nil {
			err = l.add(dir, w.name, n)
		}
		if err != nil {
			return fmt.Errorf("%q: %w", w.path, err)
		}
		if err := counterpart(w, n, l.shares); err != nil {
			return err
		}
		in.children = append(in.children, n)
		if n.kind() == moves.Folder {
			if err := l.matchFolder(dir, w, n); err != nil {
				return err
			}
		}
	}
	for _, name := range found {
		if !l.files && !wanted[plan.NameKey(name)] {
			return fmt.Errorf("%q is there, but the original doesn't have it", filepath.Join(want.path, name))
		}
	}
	return nil
}

func (l *lister) matchFolder(dir *os.File, want, n *node) error {
	f, err := openFolder(dir, n.name, l.dev)
	if err != nil {
		return fmt.Errorf("%q: %w", n.path, err)
	}
	defer shut(f)
	if err := n.unchanged(f); err != nil {
		return fmt.Errorf("%q: %w", n.path, err)
	}
	return l.match(f, want, n)
}

// counterpart returns an error unless n can be the copy of want, and lets the verifier look for n.
func counterpart(want, n *node, from shares) error {
	differs := func(what string) error { return fmt.Errorf("%q has another %s", want.path, what) }
	switch {
	case n.kind() != want.kind():
		return differs("kind")
	case n.target != want.target:
		return differs("link target")
	case n.kind() == moves.Regular && n.st.Size != want.st.Size:
		return differs("size")
	case apart(n.st.Mtim, want.st.Mtim):
		return differs("modification time")
	case itself(&want.st, &n.st):
		return fmt.Errorf("%q is the original itself", want.path)
	}
	want.made.ino = n.st.Ino
	return from.another(want, n)
}

// shares has where the volume of each side is mounted, empty for a local drive.
type shares struct{ source, target string }

func shareOf(path string) (string, error) {
	v, err := lookup(path)
	if err != nil || v.Local {
		return "", err
	}
	return cmp.Or(v.MountPoint, path), nil
}

// another returns an error unless the times prove that the regular file n isn't the original want, which a share can
// lead back to with another device and inode. Only a change time that is neither that of the original nor made up from
// the modification time proves it, and local drives need no proof.
func (s shares) another(want, n *node) error {
	if s == (shares{}) || n.kind() != moves.Regular {
		return nil
	}
	if n.st.Ctim.Nano()-n.st.Mtim.Nano() > Tolerance && apart(n.st.Ctim, want.st.Ctim) && (s.source == "" || apart(want.st.Ctim, want.st.Mtim)) {
		return nil
	}
	return fmt.Errorf("%q could be the original itself: %s is a share, and diskmap can't rule out that it leads back to the originals", want.path, cmp.Or(s.target, s.source))
}

// itself reports whether a file on another device is the original, because its folder is mounted there too. A copy gets
// its own change time, so an equal one shows that even if the share has other inode numbers. It shows nothing if it is
// the modification time too, which some filesystems give for it.
func itself(original, there *unix.Stat_t) bool {
	const rounded = 1000 // nanoseconds, because a share can keep less of a time
	apartBy := func(a, b unix.Timespec) int64 { return max(a.Nano()-b.Nano(), b.Nano()-a.Nano()) }
	return original.Ino == there.Ino && !apart(original.Ctim, there.Ctim) ||
		apartBy(original.Ctim, there.Ctim) < rounded && apartBy(original.Ctim, original.Mtim) >= rounded
}

// originals reads what is below n, for the verifier.
func (c *copier) originals(in *os.File, n *node) error {
	for _, child := range n.children {
		if err := c.original(in, child); err != nil {
			c.failed = cmp.Or(c.failed, child.path)
			return err
		}
	}
	return nil
}

func (c *copier) original(in *os.File, n *node) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if n.kind() != moves.Folder && n.st.Nlink > 1 {
		if first, ok := c.copied[idOf(&n.st)]; ok {
			n.sum, n.attrs, n.acl = first.sum, first.attrs, first.acl
			return nil
		}
		c.copied[idOf(&n.st)] = n
	}
	if n.kind() == moves.Link && !linkAttributes {
		return nil
	}
	f, err := openItem(in, n.name, n.kind())
	if err != nil {
		return err
	}
	defer shut(f)
	if err := n.unchanged(f); err != nil {
		return err
	}
	if err := n.describe(f); err != nil {
		return err
	}
	switch n.kind() {
	case moves.Folder:
		return c.originals(f, n)
	case moves.Regular:
		if err := noCache(f); err != nil {
			return err
		}
		if n.sum, err = c.hash("read", f, io.Discard, n); err != nil {
			return err
		}
	}
	return n.unchanged(f)
}

// describe notes what the open item f has besides its contents.
func (n *node) describe(f *os.File) (err error) {
	if n.attrs, err = attributes(f, nil); err != nil {
		return err
	}
	if n.acl, err = hasACL(f); err != nil {
		return fmt.Errorf("read the ACL: %w", err)
	}
	return nil
}
