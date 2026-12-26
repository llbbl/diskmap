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
	ino             uint64
	dir             int64
	size, allocated int64
}

// totals keeps every folder in memory, but of the files only the hard links.
type totals struct {
	dirs        []dirTotal // indexed by folder id; 0 is unused
	links       []link
	nDirs, nFil int64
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
	d := &t.dirs[f.Dir]
	d.files++
	d.newest = max(d.newest, f.Mtime)
	if f.Ino != 0 && f.Nlink != 1 {
		t.links = append(t.links, link{f.Ino, f.Dir, f.Size, f.Allocated})
	} else {
		d.bytes += f.Size
		d.allocated += f.Allocated
	}
	t.nFil++
	return nil
}

func (t *totals) has(id int64) bool {
	return id > 0 && id < int64(len(t.dirs)) && t.dirs[id].known
}

// rollUp turns each folder's own numbers into subtree totals.
func (t *totals) rollUp() {
	// Ids are greater than their parent's, so this visits children first.
	for id := len(t.dirs) - 1; id > 0; id-- {
		d := t.dirs[id]
		if d.parent == 0 {
			continue
		}
		p := &t.dirs[d.parent]
		p.bytes += d.bytes
		p.allocated += d.allocated
		p.files += d.files
		p.newest = max(p.newest, d.newest)
	}

	// Each inode walks up from every folder that links to it and stops at the first
	// folder it has already been counted in.
	slices.SortFunc(t.links, func(a, b link) int { return cmp.Compare(a.ino, b.ino) })
	counted := make([]uint64, len(t.dirs))
	for _, l := range t.links {
		for id := l.dir; id != 0 && counted[id] != l.ino; id = t.dirs[id].parent {
			counted[id] = l.ino
			t.dirs[id].bytes += l.size
			t.dirs[id].allocated += l.allocated
		}
	}
}
