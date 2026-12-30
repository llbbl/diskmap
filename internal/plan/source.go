package plan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

// Tests replace these to imitate other volumes and cloud storage.
var (
	fstatat     = unix.Fstatat
	placeholder = walk.Placeholder
	alias       = walk.Alias
	lstat       = func(path string, st *unix.Stat_t) error {
		return walk.Retry(func() error { return unix.Lstat(path, st) })
	}
	// listAt is like list, but doesn't follow a link.
	listAt = func(path string) ([]string, error) {
		dir, err := walk.OpenDir(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = dir.Close() }()
		return dir.Readdirnames(-1)
	}
)

func kindOf(st *unix.Stat_t) uint32 { return uint32(st.Mode) & unix.S_IFMT }

var errCloud = errors.New("it is in a cloud folder that was not downloaded")

// resolve follows path from the top and returns where it leads, or would lead if everything on the
// way existed. It returns errCloud before it would look into a cloud placeholder, because that
// would download it.
func resolve(path string) (string, unix.Stat_t, error) { return follow(path, nil) }

// follow is resolve, and adds to way every link that path is read through and every folder that it
// leaves by "..". Where path leads depends on where each of those is.
func follow(path string, way *[]string) (at string, st unix.Stat_t, err error) {
	at = "/"
	rest := strings.Split(path, "/")
	next := at
	defer func() {
		if err != nil {
			at = filepath.Join(append([]string{next}, rest...)...)
		}
	}()
	err = lstat(at, &st)
	for met := 0; err == nil && len(rest) > 0; {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if way != nil {
				*way = append(*way, at)
			}
			at = filepath.Dir(at)
			next = at
			err = lstat(at, &st)
			continue
		}
		next = filepath.Join(at, name)
		switch {
		case kindOf(&st) != unix.S_IFDIR:
			return at, st, unix.ENOTDIR
		case placeholder(&st):
			return at, st, errCloud
		}
		if err = lstat(next, &st); err != nil {
			break
		}
		if kindOf(&st) != unix.S_IFLNK {
			at = next
			continue
		}
		if way != nil {
			*way = append(*way, next)
		}
		if met++; met > 255 {
			return at, st, unix.ELOOP
		}
		var to string
		if to, err = os.Readlink(next); err != nil {
			break
		}
		if filepath.IsAbs(to) {
			at = "/"
		}
		rest = append(strings.Split(to, "/"), rest...)
		err = lstat(at, &st)
	}
	return at, st, err
}

// Resolve returns where path leads, or would lead if everything on the way existed.
func Resolve(path string) (string, error) {
	at, _, err := resolve(path)
	if walk.Gone(err) || errors.Is(err, errCloud) {
		err = nil
	}
	return at, err
}

// Way is Resolve, and also returns every link that path is read through and every folder that it
// leaves by "..". Moving one of them changes what path reads, even if what it leads to stays.
func Way(path string) (way []string, to string, err error) {
	to, _, err = follow(path, &way)
	if walk.Gone(err) || errors.Is(err, errCloud) {
		err = nil
	}
	return way, to, err
}

// Covers returns the one of the protected paths that path is or is in, or that it holds if holds is
// set. The names decide, because both can be missing.
func Covers(protected []string, path string, holds bool) (string, error) {
	at, err := Resolve(path)
	if err != nil {
		return "", err
	}
	for _, p := range protected {
		way, to, err := Way(p)
		if err != nil {
			return "", fmt.Errorf("check protected folder: %w", err)
		}
		for _, a := range []string{path, at} {
			for i, b := range append([]string{p, to}, way...) {
				a, b := Keys(a), Keys(b)
				n := min(len(a), len(b))
				// What p is read through can be held, but what is below it is not in p.
				whole := i < 2
				if slices.Equal(a[:n], b[:n]) && (whole && n == len(b) || holds && (whole || n == len(a))) {
					return p, nil
				}
			}
		}
	}
	return "", nil
}

// source is a folder that is where the index has it.
type source struct {
	path  string // the short one, if macOS has two
	files bool   // only the regular files directly in it
	id    fileID
	// above has every folder it is in, each with the path from there. Its own is empty.
	above map[fileID]string
}

// overlaps reports whether both cover some of the same files.
func (s source) overlaps(o source) bool {
	_, inside := o.above[s.id]
	_, around := s.above[o.id]
	return s.id == o.id || inside && !s.files || around && !o.files
}

type place struct {
	id  fileID
	rel string // from there to the source
}

// locate checks every folder on the way. The other path of the same folder comes second, because
// finding it looks at the whole path at once.
func (p *planner) locate(path string, files bool) (source, error) {
	s := source{path: path, files: files, above: map[fileID]string{}}
	if !filepath.IsAbs(path) {
		return s, errors.New("the index has relative paths")
	}
	places, top, err := p.descend(path)
	if err != nil {
		return s, err
	}
	if other := alias(path); other != "" {
		more, otherTop, err := p.descend(other)
		if err != nil {
			return s, err
		}
		// Only one of the two paths crosses from the system volume to the data volume.
		top = top && otherTop
		if config.Within(index.DataVolume, path) {
			s.path = other
			places, more = more, places
		}
		places = append(places, more...)
	}
	if top {
		return s, errors.New("it is the top folder of a volume")
	}
	keys := Keys(s.path)
	for _, r := range p.reserved {
		if n := len(r.keys); n == len(keys) && slices.Equal(r.keys, keys) {
			return s, errors.New("it is " + r.what)
		} else if n < len(keys) && slices.Equal(r.keys, keys[:n]) {
			return s, errors.New("it is inside " + r.what)
		}
	}
	for _, r := range p.ways {
		// Moving only the files of a folder leaves the folder and its links in place.
		if !files && slices.Equal(r.keys, keys) {
			return s, errors.New("it is " + r.what)
		}
	}
	for _, at := range places {
		if _, ok := s.above[at.id]; !ok { // the short path comes first
			s.above[at.id] = at.rel
		}
		if at.rel == "" {
			s.id = at.id
		}
	}
	return s, nil
}

// descend checks path from the top, so that nothing below a cloud placeholder is touched. It also
// returns whether path is the top folder of a volume.
func (p *planner) descend(path string) (places []place, top bool, err error) {
	for at := "/"; ; {
		var st unix.Stat_t
		if err := lstat(at, &st); walk.Gone(err) {
			return nil, false, errors.New("it is gone")
		} else if err != nil {
			return nil, false, fmt.Errorf("%s can't be checked: %w", at, err)
		}
		switch {
		case kindOf(&st) == unix.S_IFLNK:
			return nil, false, fmt.Errorf("%s is a symlink", at)
		case kindOf(&st) != unix.S_IFDIR:
			return nil, false, fmt.Errorf("%s is no longer a folder", at)
		case placeholder(&st):
			return nil, false, fmt.Errorf("%s is in the cloud, and a check would download it", at)
		}
		id, rel := idOf(&st), strings.Trim(strings.TrimPrefix(path, at), "/")
		if why, ok := p.protected[id]; ok && rel == "" {
			return nil, false, errors.New("it is " + why.what)
		} else if ok {
			return nil, false, errors.New("it is inside " + why.what)
		}
		top = len(places) == 0 || places[len(places)-1].id.dev != id.dev
		places = append(places, place{id, rel})
		if rel == "" {
			return places, top, nil
		}
		name, _, _ := strings.Cut(rel, "/")
		at = filepath.Join(at, name)
	}
}

// tree is what a source holds now. A file with several hard links counts once in the sizes.
type tree struct {
	files, folders, links int64
	logical, allocated    int64
	named                 int64 // like logical, but with every name of a hard link
	needs                 int64 // the room to plan for
	newest                time.Time
	large                 map[report.Checked]bool // the files whose last use matters
	hardLinked            bool                    // some files are hard links to each other
	other                 int                     // left out, because only regular files are covered
	names                 []string
	contents              Contents
	in                    map[string][]item // by folder below the source, or nil if nothing will be compared
}

type item struct {
	name  string
	kind  uint32
	size  int64
	mtime unix.Timespec
}

// Contents makes the hash that is in Entry.Contents.
type Contents struct {
	items [][sha256.Size]byte // a hash of each name, kind, size and time
}

// Add notes an item below the source. The times of folders are left out, because looking into one in
// Finder can change them.
func (c *Contents) Add(rel string, kind uint32, size int64, mtime unix.Timespec) {
	b := append([]byte(rel), 0)
	b = binary.BigEndian.AppendUint32(b, kind)
	if kind != unix.S_IFDIR {
		sec, nsec := mtime.Unix()
		for _, n := range []int64{size, sec, nsec} {
			b = binary.BigEndian.AppendUint64(b, uint64(n))
		}
	}
	c.items = append(c.items, sha256.Sum256(b))
}

// Sum doesn't depend on the order of the items.
func (c *Contents) Sum() string {
	slices.SortFunc(c.items, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
	h := sha256.New()
	for _, item := range c.items {
		h.Write(item[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

type folder struct {
	rel  string
	id   fileID
	node int64 // in live
}

type inspection struct {
	*planner
	from     source
	found    tree
	queue    []folder
	links    map[fileID]*hardLink
	live     *classify.Live
	reserved []reserved // only what is below the source, with names from there
}

type hardLink struct {
	rel           string
	found, exists uint64
}

// inspect lists a source. It returns an error if anything in it can't or must not be moved.
func (p *planner) inspect(ctx context.Context, from source) (tree, error) {
	i := &inspection{planner: p, from: from, links: map[fileID]*hardLink{}, live: classify.NewLive(p.Home),
		found: tree{large: map[report.Checked]bool{}}}
	if !p.checking || len(p.adopts) > 0 {
		i.found.in = map[string][]item{}
	}
	keys := Keys(from.path)
	for _, r := range slices.Concat(p.reserved, p.ways) {
		if len(r.keys) > len(keys) && slices.Equal(r.keys[:len(keys)], keys) {
			i.reserved = append(i.reserved, reserved{r.keys[len(keys):], r.keep})
		}
	}
	top, err := i.above()
	if err != nil {
		return tree{}, err
	}
	i.queue = []folder{{"", from.id, top}}
	for len(i.queue) > 0 {
		d := i.queue[len(i.queue)-1]
		i.queue = i.queue[:len(i.queue)-1]
		if err := i.read(ctx, d); err != nil {
			return tree{}, err
		}
	}
	outside := ""
	for _, l := range i.links {
		if l.found < l.exists && (outside == "" || l.rel < outside) {
			outside = l.rel
		}
		i.found.hardLinked = i.found.hardLinked || l.found > 1
	}
	if outside != "" {
		return tree{}, fmt.Errorf("%s has another hard link outside of it", outside)
	}
	if i.found.files == 0 {
		return tree{}, errors.New("it has no files any more")
	}
	if !i.live.UserData(top, from.files) {
		return tree{}, errors.New("it now belongs to a project or holds one, or holds build output. Scan your whole home folder to update the report")
	}
	return i.found, nil
}

// above adds the source and the folders it is in to live, with the files that would make one of
// them a project. It returns the ID of the source.
func (i *inspection) above() (int64, error) {
	id, err := i.live.Add(0, "/", unix.S_IFDIR)
	at := "/"
	for part := range strings.SplitSeq(strings.Trim(i.from.path, "/"), "/") {
		if err != nil {
			return 0, err
		}
		for _, name := range classify.EvidenceFiles() {
			var st unix.Stat_t
			if err := lstat(filepath.Join(at, name), &st); walk.Gone(err) {
				continue
			} else if err != nil {
				return 0, fmt.Errorf("%s can't be checked: %w", filepath.Join(at, name), err)
			}
			if _, err := i.live.Add(id, name, kindOf(&st)); err != nil {
				return 0, err
			}
		}
		at = filepath.Join(at, part)
		id, err = i.live.Add(id, part, unix.S_IFDIR)
	}
	return id, err
}

func (i *inspection) read(ctx context.Context, d folder) error {
	path := filepath.Join(i.from.path, d.rel)
	dir, err := walk.OpenDir(path)
	if err != nil {
		return fmt.Errorf("%s can't be read: %w", path, err)
	}
	defer func() { _ = dir.Close() }()
	var opened unix.Stat_t
	if err := walk.Retry(func() error { return unix.Fstat(int(dir.Fd()), &opened) }); err != nil {
		return fmt.Errorf("%s can't be read: %w", path, err)
	}
	if idOf(&opened) != d.id {
		return fmt.Errorf("%s was replaced during the check", path)
	}
	for {
		names, err := dir.Readdirnames(1024)
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("%s can't be read: %w", path, err)
		}
		if err := memlimit.Check(ctx); err != nil {
			return err
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rel := filepath.Join(d.rel, name)
			var st unix.Stat_t
			if err := walk.Retry(func() error { return fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) }); err != nil {
				return fmt.Errorf("%s can't be checked: %w", rel, err)
			}
			if err := i.item(d, rel, &st); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
	}
}

func (i *inspection) item(in folder, rel string, st *unix.Stat_t) error {
	kind, id := kindOf(st), idOf(st)
	node, err := i.live.Add(in.node, filepath.Base(rel), kind)
	if err != nil {
		return err
	}
	if i.from.files && kind != unix.S_IFREG {
		if kind != unix.S_IFDIR {
			i.found.other++
		}
		return nil
	}
	if why, ok := i.protected[id]; ok {
		return errors.New("it contains " + why.what)
	}
	for _, r := range i.reserved {
		if len(r.keys) == strings.Count(rel, "/")+1 && slices.Equal(r.keys, Keys(rel)) {
			return errors.New("it contains " + r.what)
		}
	}
	if len(i.routes[id]) > 0 {
		return fmt.Errorf("the config has a mirror of its own for %s", rel)
	}
	switch {
	case placeholder(st):
		return fmt.Errorf("%s is in the cloud, and a move would download it", rel)
	case id.dev != i.from.id.dev:
		return fmt.Errorf("%s is on another filesystem", rel)
	}
	i.found.contents.Add(rel, kind, st.Size, st.Mtim)
	if i.found.in != nil {
		i.found.in[in.rel] = append(i.found.in[in.rel], item{filepath.Base(rel), kind, st.Size, st.Mtim})
	}
	switch kind {
	case unix.S_IFDIR:
		i.found.folders++
		i.queue = append(i.queue, folder{rel, id, node})
		return nil
	case unix.S_IFREG:
		i.found.files++
	case unix.S_IFLNK:
		i.found.links++
	default:
		return fmt.Errorf("%s is a socket, pipe or device", rel)
	}
	if i.from.files {
		i.found.names = append(i.found.names, rel)
	}

	sec, _ := st.Mtim.Unix()
	at := time.Unix(sec, 0)
	if sec == 0 {
		return fmt.Errorf("%s has no usable time", rel)
	}
	if !i.report.Older(at, i.report.Rules.NASAfterDays) {
		return fmt.Errorf("%s was modified on %s, which is too recent", rel, at.Format("2006-01-02"))
	}
	if at.After(i.found.newest) || i.found.newest.IsZero() {
		i.found.newest = at
	}
	if st.Size > report.LargeFile {
		i.found.large[report.Checked{Rel: rel, Dev: id.dev, Ino: id.ino, Size: st.Size, Mtime: st.Mtim}] = true
	}
	// The target may not keep hard links, or store sparse and compressed files as compactly.
	i.found.needs = sum(i.found.needs, max(st.Size, st.Blocks*512))
	i.found.named = sum(i.found.named, st.Size)
	if st.Nlink > 1 {
		l := i.links[id]
		if l == nil {
			l = &hardLink{rel: rel, exists: uint64(st.Nlink)}
			i.links[id] = l
		}
		if l.found++; l.found > 1 {
			return nil
		}
	}
	i.found.logical = sum(i.found.logical, st.Size)
	i.found.allocated = sum(i.found.allocated, st.Blocks*512)
	return nil
}

// sum adds two sizes. A sparse file can claim any size, and an overflow would look like enough room.
func sum(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
