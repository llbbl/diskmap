package diff

import (
	"cmp"
	"context"
	"fmt"
	"hash/maphash"
	"path/filepath"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
)

type node struct {
	name       string
	parent     int64
	total, own int64        // allocated in the whole folder, and by the files directly in it
	names      uint64       // the same for the same names of files directly in it, if loaded
	reason     index.Reason // why anything in it can be missing
	omitted    []string     // if only files with these names were left out
	incomplete bool         // contents are missing here or below
	conflict   bool         // own could be another amount
	children   []int64
}

// side is one index in memory, apart from its files.
type side struct {
	index.Summary
	nodes    []node              // by folder ID; the children of 0 are the roots
	excluded map[string][]string // names by the path of their folder
}

func load(ctx context.Context, r *index.Reader) (*side, error) {
	s := &side{Summary: r.Summary(), nodes: make([]node, 1), excluded: map[string][]string{}}
	if err := s.read(ctx, r); err != nil {
		return nil, err
	}
	if s.Scope != nil {
		// A scan can record an excluded path in one form and find the folder by the other.
		for _, path := range s.Scope.Exclude {
			other := index.DataVolume + path
			if rest, ok := strings.CutPrefix(path, index.DataVolume+"/"); ok {
				other = "/" + rest
			}
			for _, path := range []string{path, other} {
				dir := filepath.Dir(path)
				s.excluded[dir] = append(s.excluded[dir], filepath.Base(path))
			}
		}
	}
	return s, nil
}

func (s *side) read(ctx context.Context, r *index.Reader) error {
	if err := r.EachTotal(ctx, func(id, parent int64, name string, allocated, _ int64) error {
		if parent < 0 || id <= parent || parent >= int64(len(s.nodes)) {
			return fmt.Errorf("folder %d has an invalid parent %d", id, parent)
		}
		if id%1024 == 1 {
			if err := memlimit.Check(ctx); err != nil {
				return err
			}
		}
		s.nodes = append(s.nodes, make([]node, int(id)+1-len(s.nodes))...)
		if parent == 0 {
			name = filepath.Clean(name)
		}
		s.nodes[id] = node{name: name, parent: parent, total: allocated}
		s.nodes[parent].children = append(s.nodes[parent].children, id)
		return nil
	}); err != nil {
		return err
	}
	if err := r.EachMissing(ctx, func(dir int64, reason index.Reason, names []string) error {
		if dir < 1 || dir >= int64(len(s.nodes)) {
			return fmt.Errorf("folder %d has missing contents, but isn't in the index", dir)
		}
		n := &s.nodes[dir]
		n.omitted, n.incomplete = names, true
		if names == nil {
			n.reason = reason
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.EachOwn(ctx, func(dir, allocated int64, conflict bool) error {
		if dir < 1 || dir >= int64(len(s.nodes)) {
			return fmt.Errorf("a file is in folder %d, which isn't in the index", dir)
		}
		n := &s.nodes[dir]
		n.own += allocated
		n.conflict = n.conflict || conflict
		return nil
	}); err != nil {
		return err
	}
	for id := len(s.nodes) - 1; id > 0; id-- {
		p := &s.nodes[s.nodes[id].parent]
		p.incomplete = p.incomplete || s.nodes[id].incomplete
	}
	if err := memlimit.Check(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *side) readNames(ctx context.Context, r *index.Reader, seed maphash.Seed) error {
	return r.EachName(ctx, func(dir int64, name []byte) error {
		// A sum doesn't depend on the order. Every folder was checked by EachOwn.
		s.nodes[dir].names += maphash.Bytes(seed, name)
		return nil
	})
}

// recorded reports whether the index says what the scan left out. A gdu export lists the folders
// it couldn't read, but not those it was told to ignore.
func recorded(s index.Summary) bool { return s.Missing != nil && s.Scope != nil }

func (s *side) recorded() bool { return recorded(s.Summary) }

// crossed reports whether the scan could enter other filesystems below a root.
func (s *side) crossed() bool { return s.Scope == nil || !s.Scope.OneFilesystem }

// root returns the ID of the root with this path, or 0.
func (s *side) root(path string) int64 {
	for _, id := range s.nodes[0].children {
		if s.nodes[id].name == path {
			return id
		}
	}
	return 0
}

// sorted returns the folders in a folder by name.
func (s *side) sorted(id int64) []int64 {
	children := s.nodes[id].children
	slices.SortFunc(children, func(a, b int64) int { return cmp.Compare(s.nodes[a].name, s.nodes[b].name) })
	return children
}

// leftFolder reports whether an excluded name is that of a folder in folder id, not of a file. The
// name of a folder is stored as it was typed, so it can be in another case.
func (s *side) leftFolder(id int64, name string) bool {
	return slices.ContainsFunc(s.nodes[id].children, func(child int64) bool {
		c := &s.nodes[child]
		return c.reason == index.Excluded &&
			(c.name == name || strings.EqualFold(c.name, name) && !slices.Contains(s.nodes[id].omitted, c.name))
	})
}

// lacksFolder says why a folder that s doesn't have could have been there, or "".
func (s *side) lacksFolder(parent int64, dir, name string) index.Reason {
	switch {
	case s.nodes[parent].reason != "":
		return s.nodes[parent].reason
	case slices.ContainsFunc(s.excluded[dir], func(other string) bool { return strings.EqualFold(other, name) }):
		return index.Excluded
	case !s.recorded():
		return NotRecorded
	}
	return ""
}

// comparer collects the rows of one root after the other.
type comparer struct {
	ctx      context.Context
	old, new *side
	rows     []*Row
}

func compare(ctx context.Context, before, after *side) (*Comparison, error) {
	c := &Comparison{Old: before.Summary, New: after.Summary, states: map[State]Total{}}
	k := &comparer{ctx: ctx, old: before, new: after}
	linked, mounted := false, false
	for _, a := range before.sorted(0) {
		path := before.nodes[a].name
		b := after.root(path)
		if b == 0 {
			c.OnlyOld = append(c.OnlyOld, path)
			continue
		}
		root := Root{Path: path, Old: before.nodes[a].total, New: after.nodes[b].total}
		c.Roots = append(c.Roots, root)
		first := len(k.rows)
		k.both(path, a, b)
		var t Total
		for _, row := range k.rows[first:] {
			t.add(row)
		}
		// Together the rows cover each file once, so only hard links can make a difference.
		linked = linked || t.Delta() != root.Delta()
		mounted = mounted || mounts(path, before.crossed() || after.crossed())
	}
	for _, b := range after.sorted(0) {
		if path := after.nodes[b].name; before.root(path) == 0 {
			c.OnlyNew = append(c.OnlyNew, path)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(c.Roots) == 0 {
		return nil, ErrNoCommonRoot
	}
	c.warn(mounted, linked)
	c.arrange(k.rows)
	if err := memlimit.Check(ctx); err != nil {
		return nil, err
	}
	return c, ctx.Err()
}

// both compares a folder that is on both sides, and what is below it.
func (k *comparer) both(path string, a, b int64) {
	if k.ctx.Err() != nil {
		return
	}
	o, n := &k.old.nodes[a], &k.new.nodes[b]
	row := &Row{Path: path, OldDir: a, NewDir: b, State: Unknown, Old: o.total, New: n.total, OldMissing: o.reason, NewMissing: n.reason}
	same := bothLeftOut(o.reason, n.reason)
	// Nothing below it can be compared, so one row says it all.
	if o.reason != "" && len(o.children) == 0 || n.reason != "" && len(n.children) == 0 {
		if same && row.Old == row.New {
			return
		}
		k.rows = append(k.rows, row)
		return
	}
	row.FilesOnly, row.Old, row.New = true, o.own, n.own
	if same && row.Old == row.New {
		row.OldMissing, row.NewMissing = "", ""
	}
	if o.reason == "" && n.reason == "" && o.own != n.own {
		row.OldMissing, row.NewMissing = k.lackFiles(path, a, b)
	}
	if o.conflict {
		row.OldMissing = cmp.Or(row.OldMissing, Conflicting)
	}
	if n.conflict {
		row.NewMissing = cmp.Or(row.NewMissing, Conflicting)
	}
	if row.OldMissing != "" || row.NewMissing != "" {
		k.rows = append(k.rows, row)
	} else if row.Old != row.New {
		row.State = Changed
		k.rows = append(k.rows, row)
	}

	left, right := k.old.sorted(a), k.new.sorted(b)
	for len(left)+len(right) > 0 {
		var name string
		switch {
		case len(right) == 0:
			name = k.old.nodes[left[0]].name
		case len(left) == 0:
			name = k.new.nodes[right[0]].name
		default:
			name = min(k.old.nodes[left[0]].name, k.new.nodes[right[0]].name)
		}
		i, j := k.old.named(left, name), k.new.named(right, name)
		if child := strings.TrimSuffix(path, "/") + "/" + name; i == 1 && j == 1 {
			k.both(child, left[0], right[0])
		} else {
			for _, id := range left[:i] {
				k.rows = append(k.rows, removed(k.old, k.new, id, b, path, child, i+j > 1))
			}
			for _, id := range right[:j] {
				k.rows = append(k.rows, removed(k.new, k.old, id, a, path, child, i+j > 1).swapped())
			}
		}
		left, right = left[i:], right[j:]
	}
}

// bothLeftOut reports whether two scans lack the contents of a folder for a lasting reason, which
// says nothing about a change. Earlier versions called protected folders unreadable.
func bothLeftOut(before, after index.Reason) bool {
	switch before {
	case "", index.Vanished:
		return false
	case index.Unreadable:
		return after == index.Protected
	}
	return after == before || before == index.Protected && after == index.Unreadable
}

// named counts the folders at the start of ids that have this name.
func (s *side) named(ids []int64, name string) (n int) {
	for n < len(ids) && s.nodes[ids[n]].name == name {
		n++
	}
	return n
}

// lackFiles says for each side why files directly in a folder can be missing from it, or "".
// A file that the other scan excluded too makes no difference. Without a record of what was left
// out, only the same names on both sides prove that nothing was.
func (k *comparer) lackFiles(path string, a, b int64) (before, after index.Reason) {
	excluded := func(s, other *side, id, otherID int64) bool {
		return slices.ContainsFunc(s.nodes[id].omitted, func(name string) bool {
			return !s.leftFolder(id, name) && !slices.Contains(other.excluded[path], name) && !slices.Contains(other.nodes[otherID].omitted, name)
		})
	}
	differ := k.old.nodes[a].names != k.new.nodes[b].names
	switch {
	case excluded(k.old, k.new, a, b):
		before = index.ExcludedFiles
	case !k.old.recorded() && differ:
		before = NotRecorded
	}
	switch {
	case excluded(k.new, k.old, b, a):
		after = index.ExcludedFiles
	case !k.new.recorded() && differ:
		after = NotRecorded
	}
	return before, after
}

// removed returns the row of folder id, which is in from but not in folder parent of to.
func removed(from, to *side, id, parent int64, dir, path string, repeated bool) *Row {
	n := &from.nodes[id]
	row := &Row{Path: path, OldDir: id, State: Removed, Old: n.total, OldMissing: n.reason,
		NewMissing: to.lacksFolder(parent, dir, n.name), Incomplete: n.incomplete}
	// gdu writes U+FFFD for every byte that isn't valid UTF-8, so different names become equal.
	if repeated || from.Source == "gdu" && strings.Contains(n.name, "\uFFFD") {
		row.OldMissing = cmp.Or(row.OldMissing, Unmatched)
	}
	if row.OldMissing != "" || row.NewMissing != "" {
		row.State = Unknown
	}
	return row
}

func (r *Row) swapped() *Row {
	r.Old, r.New, r.OldMissing, r.NewMissing = r.New, r.Old, r.NewMissing, r.OldMissing
	r.OldDir, r.NewDir = r.NewDir, r.OldDir
	switch r.State {
	case Removed:
		r.State = Added
	case Added:
		r.State = Removed
	}
	return r
}

// Swapped is the same comparison the other way round. It doesn't read the indexes again.
func (c *Comparison) Swapped() *Comparison {
	s := &Comparison{Old: c.New, New: c.Old, OldFile: c.NewFile, NewFile: c.OldFile,
		OnlyOld: c.OnlyNew, OnlyNew: c.OnlyOld, states: map[State]Total{}}
	for _, r := range c.Roots {
		s.Roots = append(s.Roots, Root{Path: r.Path, Old: r.New, New: r.Old})
	}
	var rows []*Row
	for _, row := range c.rows[All] {
		other := *row
		rows = append(rows, other.swapped())
	}
	s.warn(slices.Contains(c.Warnings, OtherDrive), slices.Contains(c.Warnings, HardLinks))
	s.arrange(rows)
	return s
}

// mounts reports whether another drive could have been mounted at a root or above it, or below it
// if a scan went there.
func mounts(root string, crossed bool) bool {
	root = strings.TrimSuffix(root, "/") + "/"
	return slices.ContainsFunc([]string{"/Volumes/", "/mnt/", "/media/", "/run/media/"}, func(dir string) bool {
		return strings.HasPrefix(root, dir) || crossed && strings.HasPrefix(dir, root)
	})
}

func (c *Comparison) warn(mounted, linked bool) {
	before, after := c.Old, c.New
	add := func(w Warning, applies bool) {
		if applies {
			c.Warnings = append(c.Warnings, w)
		}
	}
	add(Reversed, !before.FinishedAt.IsZero() && !after.FinishedAt.IsZero() && before.FinishedAt.After(after.FinishedAt))
	add(OldNotRecorded, !recorded(before))
	add(NewNotRecorded, !recorded(after))
	if before.Scope != nil && after.Scope != nil {
		list := func(s index.Summary) []string { return slices.Compact(slices.Sorted(slices.Values(s.Scope.Exclude))) }
		add(ExcludesChanged, !slices.Equal(list(before), list(after)))
		add(FilesystemsChanged, before.Scope.OneFilesystem != after.Scope.OneFilesystem)
	}
	add(OtherDrive, mounted)
	add(HardLinks, linked)
}

// arrange sorts the rows and puts each in its selection.
func (c *Comparison) arrange(rows []*Row) {
	size := func(r *Row) int64 { return max(r.Delta(), -r.Delta()) }
	// Only folders with a repeated name share a path. Their IDs are no help, because they differ
	// from scan to scan.
	slices.SortFunc(rows, func(a, b *Row) int {
		return cmp.Or(cmp.Compare(size(b), size(a)), cmp.Compare(a.Path, b.Path),
			cmp.Compare(max(a.Old, a.New), max(b.Old, b.New)), cmp.Compare(a.Old, b.Old))
	})
	c.rows[All] = rows
	for _, row := range rows {
		s := Empty
		switch {
		case row.State == Unknown:
			s = Unresolved
		case row.Delta() > 0:
			s = Growth
		case row.Delta() < 0:
			s = Shrinkage
		}
		c.rows[s] = append(c.rows[s], row)
		c.totals[s].add(row)
		c.totals[All].add(row)
		t := c.states[row.State]
		t.add(row)
		c.states[row.State] = t
	}
}
