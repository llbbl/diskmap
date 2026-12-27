package walk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

const (
	batch         = 1024 // names read from a folder at once
	maxUnreadable = 5    // folders listed in the result
	// On a 20-core Mac, 20 workers took a fifth longer than 8 and twice the CPU time, because the
	// kernel serializes much of the work.
	maxWorkers = 8
)

// queued is how many folders can wait for a free worker. Tests make it smaller.
var queued = 1024

// Scan builds an index of the requested folders and makes it current. See index.Build for
// how it treats ctx and progress. A system call that hangs, such as on a lost network share
// or while macOS asks for permission, delays a cancellation until it returns.
func Scan(ctx context.Context, req Request, progress func(index.Progress)) (index.Built, error) {
	p, err := check(req)
	if err != nil {
		return index.Built{}, err
	}
	var c index.Counts
	var unreadable []string
	res, err := index.Build(ctx, p.DataDir, &c, progress, func(w *index.Writer) (index.Scan, error) {
		scan, lost, err := p.run(ctx, w, &c)
		unreadable = lost
		return scan, err
	})
	if err == nil {
		res.Unreadable = unreadable
	}
	return res, err
}

// writer is the part of index.Writer that the walk uses.
type writer interface {
	AddDir(index.Dir) error
	AddFile(index.File) error
	AddSkip(dir int64, reason index.Reason) error
	Owns(name string) bool
}

type folder struct {
	path string
	root string // the root it was found under
	num  int64  // its ID in the index
	id   fileID
}

type walker struct {
	*plan
	ctx  context.Context
	fail context.CancelCauseFunc
	w    writer
	c    *index.Counts

	last    atomic.Int64 // the latest ID given to a folder
	queue   chan folder
	pending sync.WaitGroup // folders that are queued or being walked

	mu         sync.Mutex
	unreadable []string
}

// run walks all roots and returns once every worker has.
func (p *plan) run(ctx context.Context, w writer, c *index.Counts) (index.Scan, []string, error) {
	scan := index.Scan{Source: "walk", Roots: p.Roots, StartedAt: time.Now().Unix(),
		Scope: &index.Scope{Exclude: p.Exclude, OneFilesystem: p.OneFilesystem}}
	inner, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	k := &walker{plan: p, ctx: inner, fail: fail, w: w, c: c, queue: make(chan folder, queued)}
	// The unfinished index was created by path, after the check.
	if dataDirID(p.DataDir) != p.dataDir {
		return scan, nil, fmt.Errorf("data_dir %s was replaced while the scan started", p.DataDir)
	}

	var workers sync.WaitGroup
	for range min(maxWorkers, max(2, runtime.GOMAXPROCS(0))) {
		workers.Go(func() {
			for d := range k.queue {
				k.walk(d)
				k.pending.Done()
			}
		})
	}
	for _, root := range p.roots {
		st, err := root.stat()
		if err != nil {
			fail(err)
			break
		}
		root.num = k.last.Add(1)
		k.send(w.AddDir(index.Dir{ID: root.num, Name: root.path, Mtime: seconds(st.Mtim)}))
		c.Dirs.Add(1)
		k.pending.Add(1)
		k.queue <- root
	}
	k.pending.Wait()
	close(k.queue)
	workers.Wait()

	// If a drive was disconnected meanwhile, all that was left of it looked deleted.
	for _, root := range p.roots {
		if _, err := root.stat(); err != nil {
			fail(err)
		}
	}
	scan.FinishedAt = time.Now().Unix()
	if ctx.Err() != nil {
		return scan, nil, ctx.Err()
	}
	slices.Sort(k.unreadable)
	return scan, k.unreadable, context.Cause(inner)
}

// stat fails if the folder is no longer the one that was checked.
func (d folder) stat() (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := lstat(d.path, &st); err != nil {
		return st, fmt.Errorf("folder to scan: %s: %w", d.path, err)
	}
	if idOf(&st) != d.id {
		return st, fmt.Errorf("folder to scan: %s was replaced during the scan", d.path)
	}
	return st, nil
}

func seconds(t unix.Timespec) int64 {
	sec, _ := t.Unix()
	return sec
}

// send stops the scan if the writer refused a row.
func (k *walker) send(err error) {
	if err != nil {
		k.fail(err)
	}
}

// walk reads a folder and everything below it, except for what other workers take over.
func (k *walker) walk(d folder) {
	if k.ctx.Err() != nil {
		return
	}
	for _, sub := range k.read(d) {
		if k.ctx.Err() != nil {
			return
		}
		sub.path = filepath.Join(d.path, sub.path)
		k.pending.Add(1)
		select {
		case k.queue <- sub:
		default: // waiting for room could block every worker
			k.walk(sub)
			k.pending.Done()
		}
	}
}

// read sends what is directly inside a folder and returns the folders to walk next, with
// only their name as the path. The folder is closed by then, so each worker has one open.
func (k *walker) read(d folder) (subs []folder) {
	dir, err := openDir(d.path)
	if err != nil {
		k.lost(d, err, false)
		return nil
	}
	defer func() { _ = dir.Close() }()
	fd, byPath, byID := int(dir.Fd()), k.excludePaths[d.path], k.excludeNames[d.id]
	// A folder above this one can have been replaced or unmounted while it was queued, and then
	// the path leads somewhere else.
	var opened unix.Stat_t
	err = retry(func() error { return unix.Fstat(fd, &opened) })
	if err == nil && idOf(&opened) != d.id {
		err = unix.ENOENT
	}
	if err != nil {
		k.lost(d, err, false)
		return nil
	}
	found, omitted := false, false
	var firstErr error
	for more := true; more; {
		names, err := dir.Readdirnames(batch)
		if err != nil {
			more = false
			if !errors.Is(err, io.EOF) {
				firstErr = cmp.Or(firstErr, err)
			}
		}
		var dirs, files, allocated int64
		for _, name := range names {
			if k.ctx.Err() != nil {
				return nil
			}
			var st unix.Stat_t
			// Relative to the open folder, this works for a path of any length.
			err := retry(func() error { return unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) })
			// ENOTDIR would mean that the open folder itself is gone, not just this name.
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			if err != nil {
				firstErr = cmp.Or(firstErr, err)
				continue
			}
			found = true
			excluded := byPath[name] || byID[name]
			if isDir(&st) {
				sub := folder{path: name, root: d.root, num: k.last.Add(1), id: idOf(&st)}
				k.send(k.w.AddDir(index.Dir{ID: sub.num, Parent: d.num, Name: name, Mtime: seconds(st.Mtim)}))
				dirs++
				if reason := k.skip(d, sub, &st, excluded); reason != "" {
					k.send(k.w.AddSkip(sub.num, reason))
				} else {
					subs = append(subs, sub)
				}
				continue
			}
			if excluded {
				omitted = true
				continue
			}
			if d.id == k.dataDir && k.w.Owns(name) {
				continue
			}
			size := st.Blocks * 512
			k.send(k.w.AddFile(index.File{Dir: d.num, Name: name, Size: st.Size, Allocated: size,
				Mtime: seconds(st.Mtim), Dev: uint64(st.Dev), Ino: st.Ino, Nlink: uint64(st.Nlink)}))
			files++
			allocated += size
		}
		k.c.Dirs.Add(dirs)
		k.c.Files.Add(files)
		k.c.Allocated.Add(allocated)
	}
	if firstErr != nil {
		k.lost(d, firstErr, found)
	} else if omitted {
		k.send(k.w.AddSkip(d.num, index.ExcludedFiles))
	}
	return subs
}

// skip returns why the folder sub of d must not be entered, or "".
func (k *walker) skip(d, sub folder, st *unix.Stat_t, excluded bool) index.Reason {
	mount := sub.id.dev != d.id.dev
	path := func() string { return filepath.Join(d.path, sub.path) }
	switch {
	case excluded || k.excludeIDs[sub.id]:
		return index.Excluded
	case placeholder(st):
		return index.Placeholder
	case mount && k.OneFilesystem:
		return index.OtherFilesystem
	case mount && virtual(path(), false):
		return index.Virtual
	case !k.OneFilesystem && duplicate(d.root, path()):
		return index.Duplicate
	}
	return ""
}

// lost records that some or all of the contents of d are missing because of err.
func (k *walker) lost(d folder, err error, partly bool) {
	if d.path == d.root && !partly {
		k.fail(fmt.Errorf("folder to scan: %s: %w", d.path, err))
		return
	}
	// Something else can have replaced the folder too, and then a link is not followed.
	if gone(err) || errors.Is(err, unix.ELOOP) {
		k.send(k.w.AddSkip(d.num, index.Vanished))
		return
	}
	if protected(d.root, d.path, err) {
		k.send(k.w.AddSkip(d.num, index.Protected))
		k.c.Protected.Add(1)
		return
	}
	k.send(k.w.AddSkip(d.num, index.Unreadable))
	k.c.Warnings.Add(1)
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.unreadable) < maxUnreadable {
		k.unreadable = append(k.unreadable, fmt.Sprintf("%q: %v", d.path, err))
	}
}

// systemFolders belong to macOS. Some folders in them can't be read even with Full Disk Access.
var systemFolders = []string{"/private", "/System", "/Library", "/Volumes/.timemachine", "/.DocumentRevisions-V100",
	"/.Spotlight-V100", "/.TemporaryItems", "/.Trashes", "/.fseventsd"}

// protected reports whether err is no surprise, because path is in a system folder that keeps users
// out. It is a surprise if the user asked to scan that system folder.
func protected(root, path string, err error) bool {
	if !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EPERM) {
		return false
	}
	short := func(path string) string {
		if rest, ok := strings.CutPrefix(path+"/", index.DataVolume+"/"); ok {
			return filepath.Clean("/" + rest)
		}
		return path
	}
	return slices.ContainsFunc(systemFolders, func(dir string) bool {
		return config.Within(dir, short(path)) && !config.Within(dir, short(root))
	})
}
