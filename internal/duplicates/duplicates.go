// Package duplicates counts the files of an index that could have the same contents. It only reads the
// index, so the same size is all it goes by.
package duplicates

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/index"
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
	Empty               int64 // files without contents, which are not in the other numbers
}

// Find counts the candidates.
func Find(ctx context.Context, req Request) (*Result, error) {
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
	if err := result.count(ctx, r, folders, req.Least); err != nil {
		return nil, fmt.Errorf("read files: %w", err)
	}
	return result, ctx.Err()
}

func (result *Result) count(ctx context.Context, r *index.Reader, folders []int64, least int64) (err error) {
	var last index.Sized
	var same int64 // inodes with the size of last
	add := func() {
		if same > 1 {
			result.Files += same
			result.Sizes++
			result.Bytes += same * last.Size
		}
	}
	if err := r.EachSameSize(ctx, folders, least, func(f index.Sized) error {
		switch {
		case f.Size != last.Size:
			add()
			same = 1
		case f.Ino == 0 || f.Ino != last.Ino || f.Dev != last.Dev:
			same++
		}
		last = f
		return nil
	}); err != nil {
		return err
	}
	add()
	result.Empty, err = r.EmptyFiles(ctx, folders)
	return err
}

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
