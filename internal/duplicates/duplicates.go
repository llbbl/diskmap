// Package duplicates finds files with the same contents. Find only reads the index, so the same size is all it
// goes by. Check also reads the files.
package duplicates

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/present"
	"github.com/llbbl/diskmap/internal/text"
)

// Note belongs in every result.
const Note = "Files with the same size, from the scan alone. No file was read, so none of them is known to be a duplicate."

// Request says where to look.
type Request struct {
	Index   string   // the index itself, not a link to it
	Least   int64    // the size of the smallest files to count, at least 1
	Folders []string // absolute, without links, or none for the whole index
}

// Result has the regular files whose size another one has too. An inode counts once, however many of its
// names were scanned, and a file whose time is not recorded is left out.
type Result struct {
	Scan                index.Summary
	Files, Sizes, Bytes int64
	Empty               int64    // files without contents, which are not in the other numbers
	Checked             *Checked // nil unless Check returned it
}

// Find counts the candidates.
func Find(ctx context.Context, req Request) (*Result, error) { return search(ctx, req, nil) }

// search also has c read the candidates, unless it is nil.
func search(ctx context.Context, req Request, c *checker) (*Result, error) {
	r, err := index.Open(req.Index)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() // it was only read
	result := &Result{Scan: r.Summary()}
	if err := result.Scan.CheckInternal(); err != nil {
		return nil, err
	}
	if err := r.CheckModes(); err != nil {
		return nil, err
	}
	var folders []int64
	for _, path := range req.Folders {
		ids, err := find(ctx, r, path)
		if err != nil {
			return nil, err
		}
		folders = append(folders, ids...)
	}
	if err := result.count(ctx, r, folders, req.Least, c); err != nil {
		return nil, fmt.Errorf("read files: %w", err)
	}
	if c != nil && ctx.Err() == nil {
		if err := c.read(ctx, r, folders); err != nil {
			return nil, fmt.Errorf("compare files: %w", err)
		}
		result.Checked = c.found
	}
	return result, ctx.Err()
}

func (result *Result) count(ctx context.Context, r *index.Reader, folders []int64, least int64, c *checker) (err error) {
	if err := eachSize(ctx, r, folders, least, func(rows []index.Sized) error {
		if n, size := inodes(rows), rows[0].Size; n > 1 {
			result.Files += n
			result.Sizes++
			result.Bytes += n * size
			if c != nil {
				c.count(n, size)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	result.Empty, err = r.EmptyFiles(ctx, folders)
	return err
}

// eachSize calls fn with all files of one size, the largest size first. fn must not keep the slice, or use r.
func eachSize(ctx context.Context, r *index.Reader, folders []int64, least int64, fn func([]index.Sized) error) error {
	var rows []index.Sized
	read := 0
	if err := r.EachSameSize(ctx, folders, least, func(f index.Sized) error {
		if read%1024 == 0 {
			if err := memlimit.Check(ctx); err != nil {
				return err
			}
		}
		read++
		if len(rows) > 0 && f.Size != rows[0].Size {
			if err := fn(rows); err != nil {
				return err
			}
			rows = rows[:0]
		}
		rows = append(rows, f)
		return nil
	}); err != nil || len(rows) == 0 {
		return err
	}
	return fn(rows)
}

func inodes(rows []index.Sized) (n int64) {
	for i, row := range rows {
		if i == 0 || !linked(row, rows[i-1]) {
			n++
		}
	}
	return n
}

// linked reports whether the scan found both as names of one file. EachSameSize has these next to each other.
func linked(a, b index.Sized) bool { return a.Ino != 0 && a.Ino == b.Ino && a.Dev == b.Dev }

// find returns the IDs of a folder and of the roots in it, which the scan lists apart from it.
func find(ctx context.Context, r *index.Reader, path string) ([]int64, error) {
	at := path
	if strings.EqualFold(path, index.DataVolume) {
		at = "/" // plan.Keys does this only for paths in it
	}
	ids, err := present.Folders(ctx, r, at)
	if err != nil {
		return nil, err
	}
	keys, covered := plan.Keys(at), false
	var inside []int64
	if err := r.EachIn(ctx, 0, func(root index.Entry) error {
		k := plan.Keys(root.Name + "/")
		n := min(len(k), len(keys))
		if !slices.Equal(k[:n], keys[:n]) {
			return nil
		}
		if len(k) > n {
			inside = append(inside, root.Dir)
		} else {
			covered = true
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read folder: %w", err)
	}
	switch {
	case !covered:
		return nil, fmt.Errorf("%s is outside the scanned folders, which are: %s", text.Clean(path), text.Clean(strings.Join(r.Summary().Roots, ", ")))
	case len(ids) == 0:
		return nil, fmt.Errorf("the scan lists no folder %s, or left out its contents", text.Clean(path))
	}
	return append(ids, inside...), nil
}
