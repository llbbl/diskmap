// Package history lists the scans kept in data_dir and the space they take up, pins them and prunes old ones.
package history

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/index"
)

// Scan is one finished index.
type Scan struct {
	index.Snapshot
	Summary index.Summary // empty if the index can't be opened
	Size    int64         // of the index file
	Err     error         // why the index can't be read
	Pinned  bool          // also if PinErr is set
	PinErr  error         // what is wrong with the marker
	Pruned  bool          // only the summary is left
	file    fs.FileInfo   // identifies the index that Summary is from
}

// List returns the scans in dataDir, the one that ended last first.
func List(dataDir string) ([]Scan, error) {
	snapshots, err := index.Snapshots(dataDir)
	if err != nil {
		return nil, err
	}
	scans := make([]Scan, len(snapshots))
	for i, s := range snapshots {
		scans[i].Snapshot = s
		scans[i].Pinned, scans[i].PinErr = pinned(s.Path)
		if st, err := os.Lstat(s.Path); err == nil {
			scans[i].Size = st.Size()
		}
		r, err := index.Open(s.Path)
		if err == nil {
			scans[i].Summary, scans[i].file = r.Summary(), r.File()
			err = r.Close()
		}
		scans[i].Err = err
	}
	newestFirst(scans)
	return scans, nil
}

func newestFirst(scans []Scan) {
	// A name has the time when its scan started, and scans can overlap.
	slices.SortStableFunc(scans, func(a, b Scan) int {
		if c := cmp.Compare(b.ended(), a.ended()); c != 0 || a.Current == b.Current {
			return c
		}
		if a.Current {
			return -1
		}
		return 1
	})
}

// ended falls back to the time in the name, so an index that can't be read keeps its place.
func (s Scan) ended() int64 {
	if end := s.Summary.FinishedAt; !end.IsZero() {
		return end.Unix()
	}
	return index.NameTime(s.Path).Unix()
}

// Usage adds up all index files in dataDir, with what unfinished scans and classifications left there.
// With an error, which is the first one, the size covers only what could be read.
func Usage(dataDir string) (used int64, failed error) {
	used, _, failed = usage(dataDir)
	return used, failed
}

// usage also returns the part of used that is left from unfinished scans and classifications, or belongs to running ones.
func usage(dataDir string) (used, leftovers int64, failed error) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return 0, 0, fmt.Errorf("data_dir: %w", err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "index-") {
			continue
		}
		before := used
		// An interrupted classification leaves a folder.
		_ = filepath.WalkDir(filepath.Join(dataDir, e.Name()), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				var st fs.FileInfo
				if st, err = d.Info(); err == nil {
					used += st.Size()
				}
			}
			// A scan that is running removes its temporary files.
			if failed == nil && !errors.Is(err, fs.ErrNotExist) {
				failed = err
			}
			return nil
		})
		if strings.Contains(e.Name(), ".db.partial") {
			leftovers += used - before
		}
	}
	return used, leftovers, failed
}
