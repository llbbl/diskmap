package present

import (
	"cmp"
	"context"
	"fmt"
	"hash/maphash"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// key is the same for names that can be the same file. Folding would make different names that aren't
// valid UTF-8 equal, so those only match byte for byte.
func key(name string) string {
	if !utf8.ValidString(name) {
		return name
	}
	return plan.NameKey(name)
}

func kind(e index.Entry) uint32 { return e.Mode & unix.S_IFMT }

func regular(e index.Entry) bool { return e.Dir == 0 && kind(e) == unix.S_IFREG }

// place is what the scan of the destination knows about where a folder should be.
type place struct {
	dir     int64 // its ID
	path    string
	missing index.Reason // why its contents are missing or incomplete
	// state is that of every file below it, and dir isn't set then. It is empty if the scan lists the folder.
	state  State
	reason Reason
}

// folder is one in a mirrored folder, with its counterpart.
type folder struct {
	dir   int64
	path  string
	there place
}

// nameSize identifies a candidate.
type nameSize struct {
	key  string
	size int64
}

// location is 16 bytes for each regular file below the target, because there can be millions.
type location struct {
	hash uint64
	dir  int64
}

type comparer struct {
	internal, destination *index.Reader
	nested                map[int64]bool // internal folders with a mirror
	mirror                *Mirror
	limit                 int
	hidden                []string // keys of what the user excluded from the scan of the destination
	seed                  maphash.Seed
	files                 []location // sorted
}

func newComparer(internal, destination *index.Reader, nested map[int64]bool, m *Mirror, limit int) *comparer {
	c := &comparer{internal: internal, destination: destination, nested: nested, mirror: m, limit: limit, seed: maphash.MakeSeed()}
	if scope := destination.Summary().Scope; scope != nil {
		for _, path := range scope.Exclude {
			c.hidden = append(c.hidden, key(filepath.Base(path)))
		}
	}
	return c
}

// run fills in the mirror, whose target is at rel below the scanned root.
func (c *comparer) run(ctx context.Context, rel string) error {
	from, err := c.source(ctx)
	if err != nil {
		return err
	}
	if from == nil {
		c.mirror.Problem = NotScanned
		return nil
	}
	c.mirror.Sections = map[State]*Section{}
	for _, s := range States {
		c.mirror.Sections[s] = &Section{}
	}
	if from.there, err = c.target(ctx, rel); err != nil {
		return err
	}
	switch from.there.state {
	case Unknown:
		c.mirror.CopyGaps = 1
	case "":
		if err := c.gather(ctx, from.there.dir, from.there.missing); err != nil {
			return err
		}
	}
	slices.SortFunc(c.files, func(a, b location) int {
		return cmp.Or(cmp.Compare(a.hash, b.hash), cmp.Compare(a.dir, b.dir))
	})
	if err := c.walk(ctx, *from); err != nil {
		return err
	}
	return c.locate(ctx)
}

func entries(ctx context.Context, r *index.Reader, dir int64) (all []index.Entry, err error) {
	if err = r.EachIn(ctx, dir, func(e index.Entry) error {
		all = append(all, e)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read folder: %w", err)
	}
	return all, nil
}

// mirrored returns the IDs of all folders with a mirror. plan uses the closest one only, so a comparison of
// a folder above leaves them out.
func mirrored(ctx context.Context, internal *index.Reader, cfg *config.Config) (map[int64]bool, error) {
	ids := map[int64]bool{}
	for _, d := range cfg.Destinations {
		for from := range d.Mirror {
			found, err := sources(ctx, internal, from)
			if err != nil {
				return nil, err
			}
			for _, s := range found {
				ids[s.dir] = true
			}
		}
	}
	return ids, nil
}

// source is a mirrored folder in the internal scan.
type source struct {
	dir     int64
	path    string
	missing index.Reason
}

// sources finds a folder below each root that holds it, the deepest root first. Several can, if another
// filesystem is mounted in one and was scanned too.
func sources(ctx context.Context, r *index.Reader, from string) (found []source, err error) {
	keys, names := plan.Keys(from), strings.Split(from, "/")
	roots, err := entries(ctx, r, 0)
	if err != nil {
		return nil, err
	}
	// The slash makes the data volume of macOS itself count as "/", where its folders are.
	above := func(root index.Entry) []string { return plan.Keys(root.Name + "/") }
	roots = slices.DeleteFunc(roots, func(root index.Entry) bool {
		k := above(root)
		return len(k) > len(keys) || !slices.Equal(k, keys[:len(k)])
	})
	slices.SortStableFunc(roots, func(a, b index.Entry) int { return cmp.Compare(len(above(b)), len(above(a))) })
	for _, root := range roots {
		at, path, n := &root, root.Name, len(above(root))
		for i, k := range keys[n:] {
			in, err := entries(ctx, r, at.Dir)
			if err != nil {
				return nil, err
			}
			in = slices.DeleteFunc(in, func(e index.Entry) bool { return e.Dir == 0 || key(e.Name) != k })
			if len(in) > 1 { // the filesystem tells case apart, so only the exact name is meant
				name := names[len(names)-len(keys)+n+i]
				in = slices.DeleteFunc(in, func(e index.Entry) bool { return e.Name != name })
			}
			if at = nil; len(in) == 0 {
				break
			}
			at, path = &in[0], filepath.Join(path, in[0].Name)
		}
		if at != nil {
			found = append(found, source{at.Dir, path, at.Missing})
		}
	}
	return found, nil
}

// Folders returns the IDs of the folder at path, one for each root with contents of it, or none if the scan has
// nothing of it. A name can be in another case than the scan lists it.
func Folders(ctx context.Context, r *index.Reader, path string) (ids []int64, err error) {
	found, err := sources(ctx, r, path)
	if err != nil {
		return nil, err
	}
	for _, s := range found {
		if s.missing != "" {
			if in, err := entries(ctx, r, s.dir); err != nil {
				return nil, err
			} else if len(in) == 0 {
				continue
			}
		}
		ids = append(ids, s.dir)
	}
	return ids, nil
}

// source returns the mirrored folder, or nil if the internal scan has nothing of it.
func (c *comparer) source(ctx context.Context) (*folder, error) {
	found, err := sources(ctx, c.internal, c.mirror.From)
	if err != nil {
		return nil, err
	}
	for _, s := range found {
		if s.missing != "" {
			if in, err := entries(ctx, c.internal, s.dir); err != nil {
				return nil, err
			} else if len(in) == 0 {
				continue
			}
			c.mirror.Gaps++
		}
		return &folder{dir: s.dir, path: s.path}, nil
	}
	return nil, nil
}

// target finds the folder at rel in the scan of the destination.
func (c *comparer) target(ctx context.Context, rel string) (place, error) {
	roots, err := entries(ctx, c.destination, 0)
	if err != nil {
		return place{}, err
	}
	if len(roots) != 1 {
		return place{}, fmt.Errorf("the scan of the destination has %d roots instead of one", len(roots))
	}
	c.mirror.copyRoot = roots[0].Name
	at := place{dir: roots[0].Dir, path: roots[0].Name, missing: roots[0].Missing}
	if rel == "." {
		return at, nil
	}
	for name := range strings.SplitSeq(rel, "/") {
		l, err := c.list(ctx, at)
		if err != nil {
			return place{}, err
		}
		at = l.folder(name)
	}
	return at, nil
}

// gather notes where each regular file below a folder of the destination is.
func (c *comparer) gather(ctx context.Context, dir int64, missing index.Reason) error {
	if missing != "" {
		c.mirror.CopyGaps++
	}
	in, err := entries(ctx, c.destination, dir)
	if err != nil {
		return err
	}
	var below []index.Entry
	for _, e := range in {
		if e.Dir != 0 {
			below = append(below, e)
		} else if regular(e) {
			c.files = append(c.files, location{c.hash(e), dir})
		}
	}
	for _, e := range below {
		if err := c.gather(ctx, e.Dir, e.Missing); err != nil {
			return err
		}
	}
	return nil
}

func (c *comparer) hash(e index.Entry) uint64 {
	return maphash.Comparable(c.seed, nameSize{key(e.Name), e.Size})
}

// listing has the contents of a folder at the destination.
type listing struct {
	place
	names  map[string]*named // by key
	hidden []string
}

type named struct {
	entries []index.Entry
	wanted  int // how many names in the mirrored folder have this key
}

func (c *comparer) list(ctx context.Context, at place) (*listing, error) {
	l := &listing{place: at, names: map[string]*named{}, hidden: c.hidden}
	if at.state != "" {
		return l, nil
	}
	in, err := entries(ctx, c.destination, at.dir)
	for _, e := range in {
		k := key(e.Name)
		if l.names[k] == nil {
			l.names[k] = &named{}
		}
		l.names[k].entries = append(l.names[k].entries, e)
	}
	return l, err
}

// find returns what is there under a name, or else the state and reason that follow.
func (l *listing) find(name string) (*index.Entry, State, Reason) {
	k := key(name)
	found := l.names[k]
	switch {
	case l.state != "":
		return nil, l.state, l.reason
	case found != nil && (len(found.entries) > 1 || found.wanted > 1): // one copy can't be that of two files
		return nil, Ambiguous, ""
	case found != nil:
		return &found.entries[0], "", ""
	case l.missing == index.ExcludedFiles && !slices.Contains(l.hidden, k):
		return nil, OnlyInternal, ""
	case l.missing != "":
		return nil, Unknown, Reason(l.missing)
	}
	return nil, OnlyInternal, ""
}

func (l *listing) folder(name string) place {
	e, state, reason := l.find(name)
	switch {
	case e == nil:
		return place{state: state, reason: reason}
	case e.Dir != 0:
		return place{dir: e.Dir, path: filepath.Join(l.path, e.Name), missing: e.Missing}
	case kind(*e) == unix.S_IFLNK:
		return place{state: Unknown, reason: BehindLink}
	}
	return place{state: OnlyInternal} // a file is there, so nothing can be below it
}

func (c *comparer) walk(ctx context.Context, f folder) error {
	below, err := c.compare(ctx, f)
	if err != nil {
		return err
	}
	for _, sub := range below {
		if err := c.walk(ctx, sub); err != nil {
			return err
		}
	}
	return nil
}

// compare sorts the files directly in a folder into sections, and returns the folders in it.
func (c *comparer) compare(ctx context.Context, f folder) (below []folder, err error) {
	in, err := entries(ctx, c.internal, f.dir)
	if err != nil {
		return nil, err
	}
	there, err := c.list(ctx, f.there)
	if err != nil {
		return nil, err
	}
	for _, e := range in {
		if n := there.names[key(e.Name)]; n != nil {
			n.wanted++
		}
	}
	slices.SortFunc(in, func(a, b index.Entry) int { return cmp.Compare(a.Name, b.Name) })
	for _, e := range in {
		switch {
		case c.nested[e.Dir]:
			c.mirror.Nested++
		case e.Dir != 0:
			if e.Missing != "" {
				c.mirror.Gaps++
			}
			below = append(below, folder{e.Dir, filepath.Join(f.path, e.Name), there.folder(e.Name)})
		case regular(e):
			c.file(f.path, e, there)
		default:
			c.mirror.Others++
		}
	}
	return below, nil
}

func (c *comparer) file(dir string, e index.Entry, there *listing) {
	row := Row{Size: e.Size, Modified: e.Mtime}
	found, state, reason := there.find(e.Name)
	if found != nil {
		row.CopyIsFile, row.CopySize, row.CopyModified = regular(*found), found.Size, found.Mtime
		state, reason = judge(e, *found)
	}
	row.State, row.Reason = state, reason
	full := func() Row {
		row.Original = filepath.Join(dir, e.Name)
		if found != nil {
			row.Copy = filepath.Join(there.path, found.Name)
		}
		return row
	}
	c.mirror.Sections[state].add(c.limit, e.Size, full)
	if state == OnlyInternal && e.Size > 0 && len(c.at(e)) > 0 {
		c.mirror.Elsewhere.add(c.limit, e.Size, full)
	}
	if reason == Time && c.mirror.keep {
		c.mirror.pairs = append(c.mirror.pairs, pair{dir, there.path, e.Name, found.Name, e.Size, e.Mtime.Unix(), found.Mtime.Unix()})
	}
}

func judge(e, found index.Entry) (State, Reason) {
	late := e.Mtime.Sub(found.Mtime)
	timed := !e.Mtime.IsZero() && !found.Mtime.IsZero()
	other := timed && (late > transfer.Tolerance || late < -transfer.Tolerance)
	switch {
	case !regular(found):
		return Differing, Kind
	case e.Size != found.Size && other:
		return Differing, SizeAndTime
	case e.Size != found.Size:
		return Differing, Size
	case !timed:
		return Unknown, Undated
	case other:
		return Differing, Time
	}
	return Present, ""
}

// at returns where the destination has files with this name and size.
func (c *comparer) at(e index.Entry) []location {
	hash := c.hash(e)
	by := func(l location, hash uint64) int { return cmp.Compare(l.hash, hash) }
	first, found := slices.BinarySearchFunc(c.files, hash, by)
	if !found {
		return nil
	}
	n, _ := slices.BinarySearchFunc(c.files[first:], hash, func(l location, hash uint64) int {
		if l.hash == hash {
			return -1
		}
		return 1
	})
	return c.files[first : first+n]
}

// locate fills in the first candidate of each row of Elsewhere. It reads each folder once, because many
// files can have moved together.
func (c *comparer) locate(ctx context.Context) error {
	rows := map[int64]map[nameSize][]*Row{}
	for i := range c.mirror.Elsewhere.Rows {
		row := &c.mirror.Elsewhere.Rows[i]
		name := filepath.Base(row.Original)
		found := c.at(index.Entry{Name: name, Size: row.Size})
		row.Candidates = len(found)
		dir := found[0].dir
		if rows[dir] == nil {
			rows[dir] = map[nameSize][]*Row{}
		}
		id := nameSize{key(name), row.Size}
		rows[dir][id] = append(rows[dir][id], row)
	}
	for dir, wanted := range rows {
		path, err := c.destination.Path(ctx, dir)
		if err != nil {
			return err
		}
		in, err := entries(ctx, c.destination, dir)
		if err != nil {
			return err
		}
		for _, e := range in {
			if !regular(e) {
				continue
			}
			for _, row := range wanted[nameSize{key(e.Name), e.Size}] {
				row.Copy, row.CopySize, row.CopyModified, row.CopyIsFile = filepath.Join(path, e.Name), e.Size, e.Mtime, true
			}
		}
	}
	return nil
}
