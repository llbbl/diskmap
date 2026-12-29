package plan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/llbbl/diskmap/internal/walk"
)

// takenError is the error of checkTarget if something is at the target.
type takenError struct {
	at     string
	folder bool        // the target is one, so what is in it can be compared
	found  *Comparison // nil if it wasn't, or if that was not conclusive
}

func (t *takenError) Error() string {
	if t.found == nil {
		return WhyTargetTaken + t.at
	}
	return WhyTargetTaken + t.at + ". " + t.found.String()
}

// checkTarget returns an error if something is already where the entry would go, or if the way
// there leaves the volume. It refuses any link below root, even one that stays inside, because
// two targets could then be the same folder.
func checkTarget(ctx context.Context, d *Destination, e Entry) error {
	rel, err := filepath.Rel(d.Root, e.Destination)
	if err != nil {
		return fmt.Errorf("its target can't be checked: %w", err)
	}
	at, below, isDir := d.Root, "", false
	for i, name := range append([]string{"."}, strings.Split(rel, "/")...) {
		next := filepath.Join(at, name)
		var st unix.Stat_t
		if err := lstat(next, &st); i > 0 && walk.Gone(err) {
			below = name
			break
		} else if err != nil {
			return fmt.Errorf("its target can't be checked: %w", err)
		}
		switch {
		case kindOf(&st) == unix.S_IFLNK:
			return fmt.Errorf("%s, on the way to its target, is a symlink", next)
		case uint64(st.Dev) != d.volume.Device:
			return fmt.Errorf("%s, on the way to its target, is not on the volume of %s", next, d.Name)
		case placeholder(&st):
			return fmt.Errorf("%s, on the way to its target, is in the cloud", next)
		}
		at, isDir = next, kindOf(&st) == unix.S_IFDIR
	}
	if below == "" && (e.Kind == Folder || !isDir) {
		return &takenError{at: e.Destination, folder: isDir}
	}
	if !isDir {
		return fmt.Errorf("%s, on the way to its target, is not a folder", at)
	}
	present, err := list(at)
	if err != nil {
		return fmt.Errorf("its target can't be checked: %w", err)
	}
	wanted := []string{below}
	if below == "" {
		wanted = e.names
	}
	taken := make(map[string]string, len(present))
	for _, name := range present {
		taken[NameKey(name)] = name
	}
	for _, name := range wanted {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The filesystem itself knows best which names it treats as the same.
		var st unix.Stat_t
		if err := lstat(filepath.Join(at, name), &st); err == nil {
			return &takenError{at: filepath.Join(at, name), folder: below == ""}
		} else if !walk.Gone(err) {
			return fmt.Errorf("its target can't be checked: %w", err)
		}
		if other, found := taken[NameKey(name)]; found {
			return fmt.Errorf("its target %s differs from %s only in case or Unicode form", filepath.Join(at, name), filepath.Join(at, other))
		}
	}
	return nil
}

// Tolerance is how far a time may be off, because some filesystems round it.
const Tolerance = 2e9

// Comparison is what was found at the target of an entry, by names, kinds, sizes and times.
type Comparison struct {
	There     int64 // regular files with the same size and time
	Differing int64 // regular files with another size or time, or with something else in their place
	New       int64 // regular files that are not there
	Links     int64 // links that point elsewhere there, or with something else in their place
	Others    int64 // links and folders that are not there
	Extra     int64 // items in the folders at the target that the source doesn't have. Always 0 for Files
}

// Files is the number of files in the source.
func (c *Comparison) Files() int64 { return c.There + c.Differing + c.New }

func (c *Comparison) whole() bool { return c.Differing+c.New+c.Links+c.Others+c.Extra == 0 }

// errUnclear means that it can't be told which item belongs to which, or that a link, another volume, a cloud placeholder
// or a file is where a folder should be.
var errUnclear = errors.New("what is there can't be compared")

// compare looks up every item, because the counts need all of them. An error other than errUnclear means that a
// lookup failed, so nothing is known about the target any more.
func compare(ctx context.Context, d *Destination, e Entry, in map[string][]item) (*Comparison, error) {
	c := &comparer{ctx: ctx, device: d.volume.Device, source: e.Source, in: in}
	if err := c.folder(e.Destination, "", e.Kind == Folder); err != nil {
		return nil, err
	}
	return &c.Comparison, nil
}

type comparer struct {
	Comparison
	ctx    context.Context
	device uint64
	source string
	in     map[string][]item
}

// folder compares what is at path with the folder rel of the source.
func (c *comparer) folder(path, rel string, extra bool) error {
	names, err := listAt(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	there := make(map[string][]string, len(names))
	for _, name := range names {
		there[NameKey(name)] = append(there[NameKey(name)], name)
	}
	wanted := make(map[string]bool, len(c.in[rel]))
	for _, i := range c.in[rel] {
		key := NameKey(i.name)
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		if wanted[key] {
			return errUnclear
		}
		wanted[key] = true
		at, below := filepath.Join(path, i.name), filepath.Join(rel, i.name)
		var st unix.Stat_t
		err := lstat(at, &st)
		if walk.Gone(err) && len(there[key]) == 0 {
			c.missing(i, below)
			continue
		}
		// A name that was listed a moment ago and is gone is a failure too, as when a drive goes away.
		if err != nil && (!walk.Gone(err) || slices.Contains(there[key], i.name)) {
			return fmt.Errorf("%s: %w", at, err)
		}
		if err != nil || len(there[key]) != 1 || uint64(st.Dev) != c.device || placeholder(&st) {
			return errUnclear
		}
		same := kindOf(&st) == i.kind
		switch {
		case i.kind == unix.S_IFDIR && !same:
			return errUnclear
		case i.kind == unix.S_IFDIR:
			if err := c.folder(at, below, extra); err != nil {
				return err
			}
		case i.kind == unix.S_IFLNK:
			if same {
				same, err = sameLink(filepath.Join(c.source, below), at)
			}
			if err != nil {
				return err
			}
			if !same {
				c.Links++
			}
		case !same || st.Size != i.size || Apart(st.Mtim, i.mtime):
			c.Differing++
		default:
			c.There++
		}
	}
	if extra {
		for key, names := range there {
			if !wanted[key] {
				c.Extra += int64(len(names))
			}
		}
	}
	return nil
}

func sameLink(a, b string) (bool, error) {
	from, err := os.Readlink(a)
	if err != nil {
		return false, err
	}
	to, err := os.Readlink(b)
	return from == to, err
}

// missing counts an item that isn't there, with everything below it.
func (c *comparer) missing(i item, rel string) {
	if i.kind == unix.S_IFREG {
		c.New++
		return
	}
	c.Others++
	for _, below := range c.in[rel] {
		c.missing(below, filepath.Join(rel, below.name))
	}
}

// Apart reports whether two times differ by more than Tolerance.
func Apart(a, b unix.Timespec) bool {
	late := a.Nano() - b.Nano()
	return late > Tolerance || late < -Tolerance
}

// checkNames returns an error if e would write into something protected at target, or make it.
func (p *planner) checkNames(e Entry, target string) error {
	keys := Keys(target)
	for _, r := range p.reserved {
		n := min(len(r.keys), len(keys))
		switch {
		case !r.target || !slices.Equal(r.keys[:n], keys[:n]):
		case n == len(r.keys):
			return fmt.Errorf("its target %s is in %s", e.Destination, r.what)
		case e.Kind == Folder || slices.ContainsFunc(e.names, func(name string) bool { return NameKey(name) == r.keys[n] }):
			return fmt.Errorf("its target %s would hold %s", e.Destination, r.what)
		}
	}
	return nil
}

// checkWay does the same for where the target really is, and by the folders on the way there.
func (p *planner) checkWay(e Entry) error {
	target, err := Resolve(e.Destination)
	if err != nil {
		return fmt.Errorf("its target can't be checked: %w", err)
	}
	if err := p.checkNames(e, target); err != nil {
		return err
	}
	for at := target; ; at = filepath.Dir(at) {
		var st unix.Stat_t
		if err := lstat(at, &st); err == nil {
			if why := p.protected[idOf(&st)]; why.target {
				return fmt.Errorf("its target %s is in %s", e.Destination, why.what)
			}
		} else if !walk.Gone(err) {
			return fmt.Errorf("its target can't be checked: %w", err)
		}
		if at == filepath.Dir(at) {
			return nil
		}
	}
}

func list(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Readdirnames(-1)
}

// lookalikes returns path if it exists, or else what is there under a name that differs only in
// case or Unicode form. Not every filesystem treats those as the same name. Nothing below a
// cloud placeholder is found: a folder that holds one, or is in one, is no entry anyway.
func lookalikes(path string) ([]string, error) {
	if path == filepath.Dir(path) {
		return []string{path}, nil
	}
	parents, err := lookalikes(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var found []string
	for _, parent := range parents {
		at, st, err := resolve(parent)
		if errors.Is(err, errCloud) || walk.Gone(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if kindOf(&st) != unix.S_IFDIR || placeholder(&st) {
			continue
		}
		if err := lstat(filepath.Join(at, filepath.Base(path)), &st); err == nil {
			found = append(found, filepath.Join(parent, filepath.Base(path)))
			continue
		} else if !walk.Gone(err) {
			return nil, err
		}
		names, err := list(at)
		if errors.Is(err, fs.ErrPermission) {
			continue // a folder that holds this one can't be read either, so it is no entry
		}
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if sameName(name, filepath.Base(path)) {
				found = append(found, filepath.Join(parent, name))
			}
		}
	}
	return found, nil
}

// collides reports whether both entries would write to the same place.
func (e Entry) collides(o Entry) bool {
	a, b := strings.Split(e.Destination, "/"), strings.Split(o.Destination, "/")
	if len(a) > len(b) {
		a, b, e = b, a, o
	}
	if !slices.EqualFunc(a, b[:len(a)], sameName) {
		return false
	}
	// Only the files of e can be in the way of what goes below them.
	return len(a) == len(b) || e.Kind == Folder ||
		slices.ContainsFunc(e.names, func(name string) bool { return sameName(name, b[len(a)]) })
}

var fold = cases.Fold()

// NameKey is the same for names that differ only in case or Unicode form.
func NameKey(name string) string { return norm.NFD.String(fold.String(norm.NFD.String(name))) }

func sameName(a, b string) bool { return NameKey(a) == NameKey(b) }
