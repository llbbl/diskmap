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
		return fmt.Errorf("something is already at its target %s", e.Destination)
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
		taken[nameKey(name)] = name
	}
	for _, name := range wanted {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The filesystem itself knows best which names it treats as the same.
		var st unix.Stat_t
		if err := lstat(filepath.Join(at, name), &st); err == nil {
			return fmt.Errorf("something is already at its target %s", filepath.Join(at, name))
		} else if !walk.Gone(err) {
			return fmt.Errorf("its target can't be checked: %w", err)
		}
		if other, found := taken[nameKey(name)]; found {
			return fmt.Errorf("its target %s differs from %s only in case or Unicode form", filepath.Join(at, name), filepath.Join(at, other))
		}
	}
	return nil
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
		case e.Kind == Folder || slices.ContainsFunc(e.names, func(name string) bool { return nameKey(name) == r.keys[n] }):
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

// nameKey is the same for names that differ only in case or Unicode form.
func nameKey(name string) string { return norm.NFD.String(fold.String(norm.NFD.String(name))) }

func sameName(a, b string) bool { return nameKey(a) == nameKey(b) }
