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
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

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
	taken := namesOf(present)
	for _, name := range wanted {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch other, found := taken.find(name); {
		case found && other == name:
			return fmt.Errorf("something is already at its target %s", filepath.Join(at, name))
		case found:
			return fmt.Errorf("its target %s may differ from %s only in case or Unicode form", filepath.Join(at, name), filepath.Join(at, other))
		}
	}
	return nil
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

type letter struct {
	base  rune
	marks string
}

// letters splits a name into letters with their accents, without the difference between upper and
// lower case. Korean syllables become their parts, which is how the decomposed form has them.
func letters(name string) []letter {
	var all []letter
	for _, r := range name {
		upper := r // or whichever of its forms comes first
		for form := unicode.SimpleFold(r); form != r; form = unicode.SimpleFold(form) {
			upper = min(upper, form)
		}
		r = upper
		if s := r - 0xAC00; s >= 0 && s < 11172 {
			all = append(all, letter{base: 0x1100 + s/588}, letter{base: 0x1161 + s%588/28})
			if r = 0x11A7 + s%28; s%28 == 0 {
				continue
			}
		}
		if len(all) > 0 && unicode.Is(unicode.M, r) {
			all[len(all)-1].marks += string(r)
		} else {
			all = append(all, letter{base: r})
		}
	}
	return all
}

// same reports whether two letters could be the same one apart from the Unicode form. The standard
// library can't decompose letters, so any accented letter matches any other letter with more
// separate accents. A false match only keeps a folder out of the plan.
func (l letter) same(o letter) bool {
	if len(l.marks) > len(o.marks) {
		l, o = o, l
	}
	return l == o || len(l.marks) < len(o.marks) && l.base >= utf8.RuneSelf
}

type spelled struct {
	name    string
	letters []letter
}

// names finds names that could be the same one apart from case and Unicode form. All of those
// have the same key, so that only a few need to be compared.
type names map[string][]spelled

func keyOf(name []letter) string {
	var key strings.Builder
	for _, l := range name {
		if l.marks != "" || l.base >= utf8.RuneSelf {
			l.base = 0
		}
		key.WriteRune(l.base)
	}
	return key.String()
}

func namesOf(all []string) names {
	n := names{}
	for _, name := range all {
		l := letters(name)
		n[keyOf(l)] = append(n[keyOf(l)], spelled{name, l})
	}
	return n
}

// find returns the name itself if it is there, or else one that could be the same.
func (n names) find(name string) (similar string, found bool) {
	l := letters(name)
	for _, other := range n[keyOf(l)] {
		if other.name == name {
			return name, true
		}
		if !found && slices.EqualFunc(l, other.letters, letter.same) {
			similar, found = other.name, true
		}
	}
	return similar, found
}

func sameName(a, b string) bool {
	return slices.EqualFunc(letters(a), letters(b), letter.same)
}
