// Package diff compares two finished indexes. It only reads them.
package diff

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"math"
	"os"

	"github.com/llbbl/diskmap/internal/index"
)

var (
	ErrSame         = errors.New("both are the same index")
	ErrNoCommonRoot = errors.New("the indexes have no scanned folder in common")
)

// State says what happened to a row between the two scans.
type State string

const (
	Added   State = "added"
	Removed State = "removed"
	Changed State = "changed" // on both sides, with another size
	Unknown State = "unknown" // the scans don't say enough
)

// Why a side of a row can't be relied on, besides the reasons in package index.
const (
	NotRecorded index.Reason = "not-recorded"
	Unmatched   index.Reason = "unmatched"
	Conflicting index.Reason = "conflicting"
)

// Row is a folder that differs. Rows never overlap: one that is on a single side stands for all
// that is below it, and one on both sides only for the files directly in it.
type Row struct {
	Path           string
	OldDir, NewDir int64 // the folder's ID in each index, 0 if it isn't there
	State          State
	// FilesOnly means that the row covers just the files directly in the folder. Without it, a
	// folder on both sides is one whose folders are all missing from one of them.
	FilesOnly bool
	Old, New  int64 // allocated bytes; a file with several hard links in this row counts once
	// OldMissing and NewMissing say why that side can't be relied on. One is set if State is Unknown.
	OldMissing, NewMissing index.Reason
	Incomplete             bool // contents are missing further below, so the size is a minimum
}

// Delta is the growth in bytes, negative if the row shrank.
func (r Row) Delta() int64 { return r.New - r.Old }

// Root is a scanned folder that is in both indexes, with its stored totals.
type Root struct {
	Path     string
	Old, New int64
}

// Delta is the overall growth in bytes.
func (r Root) Delta() int64 { return r.New - r.Old }

// Total adds up rows. A file with hard links in several of them counts in each.
type Total struct {
	Rows     int
	Old, New int64
}

// Delta is the growth in bytes.
func (t Total) Delta() int64 { return t.New - t.Old }

// Warning is a reason to be careful with the whole comparison.
type Warning string

const (
	Reversed           Warning = "reversed"
	OldNotRecorded     Warning = "old-not-recorded"
	NewNotRecorded     Warning = "new-not-recorded"
	ExcludesChanged    Warning = "excludes-changed"
	FilesystemsChanged Warning = "filesystems-changed"
	OtherDrive         Warning = "other-drive"
	HardLinks          Warning = "hard-links"
)

// Selection picks rows. Every row is in All and in exactly one of the others.
type Selection int

const (
	All        Selection = iota
	Growth               // added or changed, and larger
	Shrinkage            // removed or changed, and smaller
	Empty                // added or removed, but without a size
	Unresolved           // Unknown, whatever the sizes are
	selections
)

// Comparison is the result. It is in memory, so what happens to the files later doesn't matter.
type Comparison struct {
	Old, New         index.Summary
	OldFile, NewFile fs.FileInfo // identify the files that were read, for index.OpenFile
	Roots            []Root      // sorted by path; the overall change is only here, never a sum of rows
	OnlyOld, OnlyNew []string    // roots of one side, which are not compared
	Warnings         []Warning

	rows   [selections][]*Row
	totals [selections]Total
	states map[State]Total
}

// Input is an index to compare.
type Input struct {
	Path string      // not a link
	File fs.FileInfo // that must be at Path, or nil for whatever is there
}

func (i Input) open(there fs.FileInfo) (*index.Reader, error) {
	if i.File != nil {
		there = i.File
	}
	r, err := index.OpenFile(i.Path, there)
	if errors.Is(err, index.ErrReplaced) {
		err = fmt.Errorf("%s: %w", i.Path, err)
	}
	return r, err
}

// Open compares two indexes by the names of their folders. Neither path may be a link.
func Open(ctx context.Context, oldPath, newPath string) (*Comparison, error) {
	return OpenFiles(ctx, Input{Path: oldPath}, Input{Path: newPath})
}

// OpenFiles is like Open, but returns index.ErrReplaced if another file is at one of the paths.
func OpenFiles(ctx context.Context, before, after Input) (*Comparison, error) {
	a, err := os.Lstat(before.Path)
	if err != nil {
		return nil, err
	}
	b, err := os.Lstat(after.Path)
	if err != nil {
		return nil, err
	}
	if os.SameFile(a, b) {
		return nil, ErrSame
	}
	oldReader, err := before.open(a)
	if err != nil {
		return nil, err
	}
	defer func() { _ = oldReader.Close() }() // both are only read
	newReader, err := after.open(b)
	if err != nil {
		return nil, err
	}
	defer func() { _ = newReader.Close() }()
	left, err := load(ctx, oldReader)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", before.Path, err)
	}
	right, err := load(ctx, newReader)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", after.Path, err)
	}
	// The names take time to read and only matter without a record of what was left out.
	if !left.recorded() || !right.recorded() {
		seed := maphash.MakeSeed()
		if err := errors.Join(left.readNames(ctx, oldReader, seed), right.readNames(ctx, newReader, seed)); err != nil {
			return nil, fmt.Errorf("read file names: %w", err)
		}
	}
	c, err := compare(ctx, left, right)
	if err != nil {
		return nil, err
	}
	c.OldFile, c.NewFile = oldReader.File(), newReader.File()
	return c, nil
}

// Page returns up to limit rows, the largest change first and then by path, after skipping
// offset of them. A shorter page is the last.
func (c *Comparison) Page(s Selection, offset, limit int) ([]Row, error) {
	if s < 0 || s >= selections || offset < 0 || limit < 1 || offset > math.MaxInt-limit {
		return nil, fmt.Errorf("invalid page: selection %d, offset %d, limit %d", s, offset, limit)
	}
	rows := c.rows[s]
	var page []Row
	for _, row := range rows[min(offset, len(rows)):min(offset+limit, len(rows))] {
		page = append(page, *row)
	}
	return page, nil
}

// Total adds up the selected rows from offset on.
func (c *Comparison) Total(s Selection, offset int) Total {
	t := c.totals[s]
	for _, row := range c.rows[s][:min(max(0, offset), len(c.rows[s]))] {
		t.Rows--
		t.Old -= row.Old
		t.New -= row.New
	}
	return t
}

// State adds up the rows with one state.
func (c *Comparison) State(s State) Total { return c.states[s] }

func (t *Total) add(row *Row) {
	t.Rows++
	t.Old += row.Old
	t.New += row.New
}

// Explain says what a warning means.
func Explain(w Warning) string {
	switch w {
	case Reversed:
		return "The first index is newer than the second, so growth and shrinkage are the wrong way round."
	case OldNotRecorded:
		return "The old index doesn't say what its scan left out. What is missing from it is unknown, not added."
	case NewNotRecorded:
		return "The new index doesn't say what its scan left out. What is missing from it is unknown, not removed."
	case ExcludesChanged:
		return "The scans excluded different paths, so the overall change includes what only one of them left out."
	case FilesystemsChanged:
		return "Only one of the scans stayed on the filesystem of each root, so the overall change can include other drives."
	case OtherDrive:
		return "Drives can be mounted in a scanned folder. The indexes don't record which ones were, so another or a disconnected drive looks like a change."
	case HardLinks:
		return "Files with several hard links count in every row that has one, so the rows don't add up to the overall change."
	}
	return string(w)
}

// Reason explains why a side of a row can't be relied on.
func Reason(r index.Reason) string {
	switch r {
	case index.Unreadable:
		return "could not be read in full"
	case index.Protected:
		return "protected by macOS"
	case index.Vanished:
		return "disappeared during the scan"
	case index.Excluded:
		return "excluded from the scan"
	case index.ExcludedFiles:
		return "a file in it was excluded from the scan"
	case index.OtherFilesystem:
		return "on another filesystem, which was left out"
	case index.Virtual:
		return "on a virtual filesystem, which was left out"
	case index.Placeholder:
		return "in the cloud, so not listed"
	case index.Duplicate:
		return "listed under its other path"
	case NotRecorded:
		return "doesn't say what was left out"
	case Unmatched:
		return "the name can't be matched for certain"
	case Conflicting:
		return "a file with several hard links changed during the scan, so its size is uncertain"
	}
	return string(r)
}
