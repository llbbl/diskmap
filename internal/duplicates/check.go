package duplicates

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"time"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// CheckNote belongs in every result of Check, in place of Note.
const CheckNote = "The files in a group had the same content when they were read just now. That is not a verified copy. Nothing here says which file to keep, or that any of them can go. A hard link is another name of the same file, so it was not read again."

// Outcome says why a candidate was not compared.
type Outcome string

const (
	Stale   Outcome = "changed-since-scan" // or while it was read
	InCloud Outcome = "in-cloud"           // reading it would download it
	Unread  Outcome = "unreadable"
)

// Outcomes has all of them, in the order to show them in.
var Outcomes = []Outcome{Stale, InCloud, Unread}

// CheckRequest says what to look for and then read.
type CheckRequest struct {
	Request
	MaxRead   int64                                    // reading ends before the size whose files would need more than this in all, 0 for no limit
	Limit     int                                      // rows of each list, 0 for all
	Protected func(path string, filesOnly bool) string // as plan.Protection returns it
	Start     func(files, bytes int64)                 // gets what there is to read before any of it is read
	Progress  func(n int)                              // gets the size of each part that was read
}

// Checked is what reading the candidates showed. Every scanned name of one is in just one of the lists, unless it is
// part of NotRead. All lists have the largest files first, and Rows only up to the limit.
type Checked struct {
	Read      int64  // bytes
	NotRead   *Left  // what MaxRead left out, nil if nothing
	Groups    Groups // files with the same content
	Unmatched Unmatched
	Failed    map[Outcome]*Section
	Space     Space
}

// Space has the most that the extra copies take up: all groups without the smallest copy of each. Clones count as
// one copy.
type Space struct {
	UpTo   int64
	Causes []index.Cause // why UpTo is unsure
}

// These come on top of index.CauseThin.
const (
	CauseClones  index.Cause = "for some files it isn't known whether they are clones, so the figure can be too high"
	CausePartial index.Cause = "not every file was compared, so the figure can be too low"
)

// Left has the smallest candidates, all with at most Largest bytes.
type Left struct{ Files, Sizes, Bytes, Largest int64 }

// Groups counts all groups. Extra is the length of all copies but one of each.
type Groups struct {
	Count, Files, Extra int64
	Rows                []Group
}

// Group is several files with the same content. A file counts once, however many names it has.
type Group struct {
	Size         int64
	Sum          [sha256.Size]byte
	Files, Names int64
	Copies       []Copy // up to the limit, which counts their clones too
}

// More returns how many files of the group the limit left out of Copies.
func (g Group) More() int64 {
	n := g.Files - int64(len(g.Copies))
	for _, file := range g.Copies {
		n -= int64(len(file.Clones))
	}
	return n
}

// Copy is one file with those of its scanned names that still lead to it, sorted.
type Copy struct {
	Size      int64
	Modified  time.Time
	Allocated int64
	Count     int64
	Names     []Name // up to the limit
	Clones    []Copy // other files that share its blocks
}

// Name is a path, with the one in the config that protects it, or "".
type Name struct{ Path, Protected string }

// Unmatched has the files that were read and have the same content as no other one.
type Unmatched struct {
	Files, Bytes int64
	Rows         []Copy
}

// Section has the names that were not compared, so a file with several names can be in it more than once.
type Section struct {
	Files, Bytes int64
	Rows         []Row
}

// Row is one of them, and Why says what went wrong.
type Row struct {
	Path     string
	Size     int64
	Modified time.Time
	Why      string
}

// Check is like Find, and also reads the candidates to compare their contents. It writes nothing.
func Check(ctx context.Context, req CheckRequest) (*Result, error) {
	return plan.Wait(ctx, func() (*Result, error) {
		c := &checker{CheckRequest: req, found: &Checked{Failed: map[Outcome]*Section{}}}
		for _, o := range Outcomes {
			c.found.Failed[o] = &Section{}
		}
		return search(ctx, req.Request, c)
	})
}

// Tests replace these to see what is opened, and to pretend that it is another file.
var (
	open    = transfer.Listed.Open
	idOf    = (*transfer.Reading).ID
	spaceOf = (*transfer.Reading).Space
)

var errSplit = errors.New("is no longer the same file as its other names in the scan")

type checker struct {
	CheckRequest
	found        *Checked
	files, bytes int64 // to read
	buf          []byte
	unsure       struct{ clones, thin bool }
}

// count gets the number of candidates of each size, the largest first.
func (c *checker) count(files, size int64) {
	left := c.found.NotRead
	if left == nil && (c.MaxRead <= 0 || files <= (c.MaxRead-c.bytes)/size) {
		c.files += files
		c.bytes += files * size
		return
	}
	if left == nil {
		left = &Left{Largest: size}
		c.found.NotRead = left
	}
	left.Files += files
	left.Sizes++
	left.Bytes += files * size
}

func (c *checker) read(ctx context.Context, r *index.Reader, folders []int64) (err error) {
	c.Start(c.files, c.bytes)
	least := c.Least
	if c.found.NotRead != nil {
		least = c.found.NotRead.Largest + 1
	}
	// A Reader can't look up a folder while it lists files.
	paths, err := index.OpenFile(c.Index, r.File())
	if err != nil {
		return err
	}
	defer func() { _ = paths.Close() }() // it was only read
	c.buf = make([]byte, 1<<20)
	if err := eachSize(ctx, r, folders, least, func(rows []index.Sized) error {
		if inodes(rows) < 2 {
			return nil
		}
		files, err := locate(ctx, paths, rows)
		if err != nil {
			return err
		}
		return c.compare(ctx, rows[0].Size, files)
	}); err != nil {
		return err
	}
	c.found.Space.Causes = c.causes()
	return nil
}

func (c *checker) causes() (causes []index.Cause) {
	if c.unsure.clones {
		causes = append(causes, CauseClones)
	}
	partial := c.found.NotRead != nil
	for _, s := range c.found.Failed {
		partial = partial || s.Files > 0
	}
	if partial {
		causes = append(causes, CausePartial)
	}
	if c.unsure.thin {
		causes = append(causes, index.CauseThin)
	}
	return causes
}

// locate returns the names of each candidate with their paths.
func locate(ctx context.Context, r *index.Reader, rows []index.Sized) (files [][]Row, err error) {
	folders := map[int64]string{}
	for i, row := range rows {
		dir, known := folders[row.Dir]
		if !known {
			if dir, err = r.Path(ctx, row.Dir); err != nil {
				return nil, err
			}
			folders[row.Dir] = dir
		}
		if i == 0 || !linked(row, rows[i-1]) {
			files = append(files, nil)
		}
		last := &files[len(files)-1]
		*last = append(*last, Row{Path: filepath.Join(dir, row.Name), Size: row.Size, Modified: time.Unix(row.Mtime, 0)})
	}
	return files, nil
}

type fileID struct{ dev, ino uint64 }

// inode is a file that was opened, with the names that led to it.
type inode struct {
	names     []Row
	sum       [sha256.Size]byte
	err       error // why it could not be read in full
	allocated int64
	dev       uint64
	clone     uint64 // the same for all its clones on dev, 0 if unknown
}

func byPath(a, b Row) int { return cmp.Compare(a.Path, b.Path) }

func byName(a, b *inode) int { return byPath(a.names[0], b.names[0]) }

// compare reads files of one size. It only returns the error of ctx.
func (c *checker) compare(ctx context.Context, size int64, files [][]Row) error {
	opened := map[fileID]*inode{}
	failed := map[Outcome][]Row{}
	fail := func(name Row, err error) {
		name.Why = err.Error()
		failed[outcomeOf(err)] = append(failed[outcomeOf(err)], name)
	}
	for _, names := range files {
		var file *inode // where the first name that can be opened leads
		for _, name := range names {
			f, err := c.look(ctx, name, file, opened)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				fail(name, err)
				continue
			}
			file = f
			f.names = append(f.names, name)
		}
	}
	sums := map[[sha256.Size]byte][]*inode{}
	for _, f := range opened {
		if f.err != nil {
			for _, name := range f.names {
				fail(name, f.err)
			}
			continue
		}
		slices.SortFunc(f.names, byPath)
		sums[f.sum] = append(sums[f.sum], f)
	}
	for o, rows := range failed {
		c.found.Failed[o].add(c.Limit, size, rows)
	}
	var groups [][]*inode
	var unmatched []*inode
	for _, same := range sums {
		if len(same) > 1 {
			slices.SortFunc(same, byName)
			groups = append(groups, same)
		} else {
			unmatched = append(unmatched, same[0])
		}
	}
	slices.SortFunc(unmatched, byName)
	slices.SortFunc(groups, func(a, b []*inode) int { return byName(a[0], b[0]) })
	alone := &c.found.Unmatched
	alone.Files += int64(len(unmatched))
	alone.Bytes += int64(len(unmatched)) * size
	for _, f := range unmatched[:room(c.Limit, len(alone.Rows), len(unmatched))] {
		alone.Rows = append(alone.Rows, c.copyOf(f))
	}
	for _, same := range groups {
		c.group(size, same)
	}
	return nil
}

// look returns the file that name leads to, and reads it unless another name led there before. If file is
// set, name must lead to it and is never read.
func (c *checker) look(ctx context.Context, name Row, file *inode, opened map[fileID]*inode) (*inode, error) {
	r, err := open(transfer.Listed{Root: "/", Path: name.Path[1:], Size: name.Size, Mtime: name.Modified.Unix()})
	if err != nil {
		return nil, err
	}
	defer r.Close()
	dev, ino := idOf(r)
	id := fileID{dev, ino}
	f := opened[id]
	if file != nil && f != file {
		return nil, fmt.Errorf("%q %w", filepath.Base(name.Path), errSplit)
	}
	if f == nil {
		f = &inode{dev: dev}
		opened[id] = f
		f.sum, f.err = r.Sum(ctx, c.buf, func(n int) {
			c.found.Read += int64(n)
			c.Progress(n)
		})
		f.allocated, f.clone = spaceOf(r)
	}
	return f, nil
}

func outcomeOf(err error) Outcome {
	if _, changed := errors.AsType[transfer.Changed](err); changed || errors.Is(err, errSplit) {
		return Stale
	}
	if _, cloud := errors.AsType[transfer.InCloud](err); cloud {
		return InCloud
	}
	return Unread
}

func (s *Section) add(limit int, size int64, rows []Row) {
	slices.SortFunc(rows, byPath)
	s.Files += int64(len(rows))
	s.Bytes += int64(len(rows)) * size
	s.Rows = append(s.Rows, rows[:room(limit, len(s.Rows), len(rows))]...)
}

// room returns how many of n more rows fit.
func room(limit, used, n int) int {
	if limit <= 0 {
		return n
	}
	return min(n, limit-used)
}

func (c *checker) group(size int64, files []*inode) {
	all := &c.found.Groups
	all.Count++
	all.Files += int64(len(files))
	all.Extra += int64(len(files)-1) * size
	c.space(size, files)
	if room(c.Limit, len(all.Rows), 1) == 0 {
		return
	}
	g := Group{Size: size, Sum: files[0].sum, Files: int64(len(files))}
	for _, f := range files {
		g.Names += int64(len(f.names))
	}
	for _, clones := range sharing(files[:room(c.Limit, 0, len(files))]) {
		file := c.copyOf(clones[0])
		for _, f := range clones[1:] {
			file.Clones = append(file.Clones, c.copyOf(f))
		}
		g.Copies = append(g.Copies, file)
	}
	all.Rows = append(all.Rows, g)
}

// space adds a group to the figure.
func (c *checker) space(size int64, files []*inode) {
	var all int64
	smallest := int64(math.MaxInt64)
	for _, clones := range sharing(files) {
		var takes int64
		for _, f := range clones {
			takes = max(takes, f.allocated)
			c.unsure.clones = c.unsure.clones || f.clone == 0
			c.unsure.thin = c.unsure.thin || size > 4096 && f.allocated < size // as index.Reclaim has it
		}
		all += takes
		smallest = min(smallest, takes)
	}
	c.found.Space.UpTo += all - smallest
}

// sharing puts clones together, and keeps the order otherwise. A file whose clones are unknown stays alone.
func sharing(files []*inode) (sets [][]*inode) {
	type blocks struct{ dev, clone uint64 }
	at := map[blocks]int{}
	for _, f := range files {
		id := blocks{f.dev, f.clone}
		i, known := at[id]
		if !known || f.clone == 0 {
			i = len(sets)
			at[id] = i
			sets = append(sets, nil)
		}
		sets[i] = append(sets[i], f)
	}
	return sets
}

func (c *checker) copyOf(f *inode) Copy {
	file := Copy{Size: f.names[0].Size, Modified: f.names[0].Modified, Allocated: f.allocated, Count: int64(len(f.names))}
	for _, n := range f.names[:room(c.Limit, 0, len(f.names))] {
		name := Name{Path: n.Path}
		if c.Protected != nil {
			name.Protected = c.Protected(n.Path, false)
		}
		file.Names = append(file.Names, name)
	}
	return file
}
