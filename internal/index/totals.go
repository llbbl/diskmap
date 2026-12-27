package index

import (
	"cmp"
	"fmt"
	"slices"
)

type dirTotal struct {
	parent                          int64
	bytes, allocated, files, newest int64
	known                           bool
}

type link struct {
	dev, ino        uint64
	dir             int64
	size, allocated int64
}

// totals keeps every folder in memory, but of the files only the hard links.
type totals struct {
	dirs        []dirTotal // indexed by folder id; 0 holds the sum over all roots
	links       []link
	nDirs, nFil int64
	// Every link counts here, so no folder's total can be larger.
	bytes, allocated int64
}

func (t *totals) addDir(d Dir) error {
	if d.ID <= d.Parent || d.Parent < 0 {
		return fmt.Errorf("folder %q: id %d must be greater than its parent's id %d", d.Name, d.ID, d.Parent)
	}
	if d.Parent != 0 && !t.has(d.Parent) {
		return fmt.Errorf("folder %q: parent %d was not sent before it", d.Name, d.Parent)
	}
	if n := int(d.ID) + 1 - len(t.dirs); n > 0 {
		t.dirs = append(t.dirs, make([]dirTotal, n)...)
	}
	t.dirs[d.ID] = dirTotal{parent: d.Parent, known: true}
	t.nDirs++
	return nil
}

func (t *totals) addFile(f File) error {
	if !t.has(f.Dir) {
		return fmt.Errorf("file %q: folder %d was not sent before it", f.Name, f.Dir)
	}
	t.bytes += f.Size
	t.allocated += f.Allocated
	if f.Size < 0 || f.Allocated < 0 || t.bytes < 0 || t.allocated < 0 {
		return fmt.Errorf("file %q: size %d or %d is negative or too large to add up", f.Name, f.Size, f.Allocated)
	}
	d := &t.dirs[f.Dir]
	d.files++
	d.newest = later(d.newest, f.Mtime)
	if f.Ino != 0 && f.Nlink != 1 {
		t.links = append(t.links, link{f.Dev, f.Ino, f.Dir, f.Size, f.Allocated})
	} else {
		d.bytes += f.Size
		d.allocated += f.Allocated
	}
	t.nFil++
	return nil
}

// later returns the later time. 0 means unknown, and times before 1970 are negative.
func later(a, b int64) int64 {
	if a == 0 || b == 0 {
		return a + b
	}
	return max(a, b)
}

func (t *totals) has(id int64) bool {
	return id > 0 && id < int64(len(t.dirs)) && t.dirs[id].known
}

// grand returns the sum over all roots, once rollUp has run.
func (t *totals) grand() dirTotal {
	if len(t.dirs) == 0 {
		return dirTotal{}
	}
	return t.dirs[0]
}

// rollUp turns each folder's own numbers into subtree totals.
func (t *totals) rollUp() {
	// Ids are greater than their parent's, so this visits children first.
	for id := len(t.dirs) - 1; id > 0; id-- {
		d := t.dirs[id]
		p := &t.dirs[d.parent]
		p.bytes += d.bytes
		p.allocated += d.allocated
		p.files += d.files
		p.newest = later(p.newest, d.newest)
	}

	// Each inode walks up from every folder that links to it and stops at the first
	// folder it has already been counted in.
	slices.SortFunc(t.links, func(a, b link) int {
		return cmp.Or(cmp.Compare(a.dev, b.dev), cmp.Compare(a.ino, b.ino))
	})
	counted := make([]int, len(t.dirs)) // the last inode counted in each folder, numbered from 1
	n := 0
	for i, l := range t.links {
		if i == 0 || l.dev != t.links[i-1].dev || l.ino != t.links[i-1].ino {
			n++
		}
		// 0 is its own parent, so this ends there at the latest.
		for id := l.dir; counted[id] != n; id = t.dirs[id].parent {
			counted[id] = n
			t.dirs[id].bytes += l.size
			t.dirs[id].allocated += l.allocated
		}
	}
}
