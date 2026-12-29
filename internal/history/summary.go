package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/llbbl/diskmap/internal/index"
)

const (
	summaryFormat = 1
	maxSummary    = 16 << 20 // far more than one can need
)

// summary is the file that stays of a pruned scan.
type summary struct {
	Format int           `json:"format"`
	Scan   index.Summary `json:"scan"`
}

func summaryPath(path string) string { return path + ".summary.json" }

// Pruned reports whether only the summary is left of the index at path.
func Pruned(path string) bool {
	_, gone := os.Lstat(path)
	_, err := os.Lstat(summaryPath(path))
	return errors.Is(gone, fs.ErrNotExist) && err == nil
}

// All is List with the pruned scans.
func All(dataDir string) ([]Scan, error) {
	scans, err := List(dataDir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	for _, e := range entries {
		path := filepath.Join(dataDir, strings.TrimSuffix(e.Name(), summaryPath("")))
		// An interrupted run can leave a summary beside its index.
		if ok, _ := filepath.Match(summaryPath("index-*.db"), e.Name()); !ok || slices.ContainsFunc(scans, func(s Scan) bool { return s.Path == path }) {
			continue
		}
		kept, err := readSummary(path)
		scans = append(scans, Scan{Snapshot: index.Snapshot{Path: path}, Summary: kept.Scan, Pruned: true, Err: err})
	}
	newestFirst(scans)
	return scans, nil
}

// summarize saves the summary of a scan, so that it survives a power loss.
func summarize(s Scan) (err error) {
	place := index.PlaceNew
	if _, err := readSummary(s.Path); err == nil {
		place = os.Rename // from an interrupted run
	} else if !errors.Is(err, fs.ErrNotExist) {
		return orPin(s, fmt.Errorf("%w; move it away first", err))
	}
	if len(s.Summary.Roots) == 0 {
		return orPin(s, errors.New("the index doesn't say what was scanned"))
	}
	data, err := json.MarshalIndent(summary{summaryFormat, s.Summary}, "", "  ")
	if err != nil {
		return orPin(s, err)
	}

	defer func() {
		if errors.Is(err, syscall.ENOSPC) {
			err = fmt.Errorf("%w. Free a few KB by hand first", err)
		}
	}()
	dir := filepath.Dir(s.Path)
	f, err := os.CreateTemp(dir, ".summary-*.partial")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // it is gone if all went well
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := place(f.Name(), summaryPath(s.Path)); err != nil {
		return err
	}
	return index.SyncPath(dir)
}

// orPin adds what to do about an error that only this scan has.
func orPin(s Scan, err error) error {
	return fmt.Errorf("%w. To go on with the other scans, pin this one: diskmap pin %s", err, filepath.Base(s.Path))
}

// readSummary reads the summary of the index at path.
func readSummary(path string) (kept summary, err error) {
	path = summaryPath(path)
	st, err := os.Lstat(path)
	if err != nil {
		return kept, err
	}
	if !st.Mode().IsRegular() {
		return kept, fmt.Errorf("%s is not a file that diskmap made", path)
	}
	if st.Size() > maxSummary {
		return kept, fmt.Errorf("%s is too large to be a summary of a scan", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return kept, err
	}
	if err := json.Unmarshal(data, &kept); err != nil {
		return summary{}, fmt.Errorf("%s is not a summary of a scan: %w", path, err)
	}
	if kept.Format != summaryFormat {
		return summary{}, fmt.Errorf("%s has format %d, and this diskmap reads format %d", path, kept.Format, summaryFormat)
	}
	if len(kept.Scan.Roots) == 0 {
		return summary{}, fmt.Errorf("%s is not a summary of a scan: it has no scanned folders", path)
	}
	kept.Scan.FinishedAt = kept.Scan.FinishedAt.Local() // the file can be from another time zone
	return kept, nil
}
