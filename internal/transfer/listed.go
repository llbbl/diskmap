package transfer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/walk"
)

// Listed is a regular file as a scan listed it.
type Listed struct {
	Root, Path  string // Path is below the folder Root
	Dev         uint64 // of the volume that must have all of Path, or 0 for any
	Size, Mtime int64  // Mtime in seconds, as an index has it
}

// Reading is a listed file that is open to be read.
type Reading struct {
	dir, file *os.File
	n         *node
}

// Open returns Changed if the file is no longer as it was listed. It follows no link at or below Root, and
// returns InCloud instead of opening what would be downloaded.
func (l Listed) Open() (_ *Reading, err error) {
	dir, err := openAt(unix.AT_FDCWD, l.Root, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, noLonger(l.Root, err)
	}
	defer func() {
		if err != nil {
			shut(dir)
		}
	}()
	way := strings.Split(l.Path, "/")
	last := len(way) - 1
	for _, name := range way[:last] {
		if _, err := l.look(dir, name, moves.Folder); err != nil {
			return nil, err
		}
		next, err := openAt(fd(dir), name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			return nil, noLonger(name, err)
		}
		shut(dir)
		dir = next
	}
	n, err := l.look(dir, way[last], moves.Regular)
	if err != nil {
		return nil, err
	}
	if modified, _ := n.st.Mtim.Unix(); n.st.Size != l.Size || modified != l.Mtime {
		return nil, Changed{fmt.Errorf("%q has another size or time than in the scan", n.name)}
	}
	file, err := openAt(fd(dir), n.name, unix.O_RDONLY, 0)
	if err != nil {
		return nil, noLonger(n.name, err)
	}
	r := &Reading{dir, file, n}
	now, err := fstat(file)
	if err == nil {
		err = r.still(&now)
	}
	// A file can be evicted to the cloud after the first look without its size or time moving.
	if err == nil && placeholder(&now) {
		err = inCloud(n.name)
	}
	if err != nil {
		shut(file)
		return nil, err
	}
	return r, nil
}

// look checks an item before it is opened.
func (l Listed) look(dir *os.File, name string, kind moves.FileKind) (*node, error) {
	st, err := lstatAt(dir, name)
	n := &node{path: l.Path, name: name, st: st}
	switch {
	case err != nil:
		return nil, noLonger(name, fmt.Errorf("look at %q: %w", name, err))
	case n.kind() != kind:
		return nil, Changed{fmt.Errorf("%q was replaced by something else", name)}
	case l.Dev != 0 && uint64(st.Dev) != l.Dev:
		return nil, Changed{fmt.Errorf("%q is on another volume now", name)}
	case placeholder(&st):
		return nil, inCloud(name)
	}
	return n, nil
}

// InCloud is an error about a file, or a folder on the way to it, that is not downloaded.
type InCloud struct{ error }

func inCloud(name string) error {
	return InCloud{fmt.Errorf("%q is in the cloud, and reading it would download it", name)}
}

// noLonger tells an item that is gone, or a link by now, from one that can't be read.
func noLonger(name string, err error) error {
	if walk.Gone(err) || errors.Is(err, unix.ELOOP) {
		return Changed{fmt.Errorf("%q is no longer there", name)}
	}
	return err
}

// still ignores the time of the last status change, which attributes and hard links move too.
func (r *Reading) still(now *unix.Stat_t) error {
	if was := &r.n.st; idOf(now) != idOf(was) || now.Size != was.Size || now.Mtim != was.Mtim {
		return r.moved()
	}
	return nil
}

func (r *Reading) moved() error { return Changed{fmt.Errorf("%q changed just now", r.n.name)} }

// Sum returns the SHA-256 of what is stored, not of what is cached, or Changed if the file changes
// meanwhile. progress gets the size of each part that was read.
func (r *Reading) Sum(ctx context.Context, buf []byte, progress func(n int)) (sum [sha256.Size]byte, err error) {
	if err := noCache(r.file); err != nil {
		return sum, err
	}
	c := &copier{ctx: ctx, buf: buf, hook: func(string, string) {}, progress: func(_ bool, n int) { progress(n) }}
	if sum, err = c.hash("read", r.file, io.Discard, r.n); errors.Is(err, errChanged) {
		return sum, r.moved()
	} else if err != nil {
		return sum, err
	}
	now, err := lstatAt(r.dir, r.n.name)
	if err != nil {
		return sum, noLonger(r.n.name, err)
	}
	return sum, r.still(&now)
}

// ID returns the device and inode of the open file, which hard links share.
func (r *Reading) ID() (dev, ino uint64) {
	id := idOf(&r.n.st)
	return id.dev, id.ino
}

// Space returns what the open file takes up, and the number that it shares with its clones on the same device,
// or 0 if that is unknown. Each clone takes up all of the shared space by this count.
func (r *Reading) Space() (allocated int64, clone uint64) {
	st := &r.n.st
	allocated = st.Blocks * 512
	block := max(1, int64(st.Blksize))
	// Another amount than the size needs can hide a resource fork, which clones with the same number don't have to share.
	if allocated == (st.Size+block-1)/block*block {
		clone = cloneID(r.file)
	}
	return allocated, clone
}

// Close closes the file, which was only read.
func (r *Reading) Close() {
	shut(r.file)
	shut(r.dir)
}
