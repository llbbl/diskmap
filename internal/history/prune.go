package history

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/llbbl/diskmap/internal/index"
)

// protectedScans is how many of the newest scans of the same folders, or of the same destination, stay, so that they can be compared.
const protectedScans = 2

// ErrCode means that the code given to Prune is not the one for what it would delete now.
var ErrCode = errors.New("the code is wrong, or the scan history changed since that preview. Nothing was deleted")

// Pruning is what has to go to keep the budget.
type Pruning struct {
	Used       int64  // a minimum if Incomplete is set
	Leftovers  int64  // the part of Used from unfinished scans and classifications
	Incomplete error  // why Used could not be added up
	Delete     []Scan // the one that ended first comes first
	Size       int64  // of Delete
	Code       string // approves deleting exactly these, empty if there are none
}

// Preview says what Prune would delete, without changing anything. A budget of 0 means no limit. Leftovers count
// in Used, but no scan has to go for them.
func Preview(dataDir string, budget int64) (Pruning, error) {
	scans, err := List(dataDir)
	if err != nil {
		return Pruning{}, err
	}
	var p Pruning
	p.Used, p.Leftovers, p.Incomplete = usage(dataDir)
	scanned := p.Used - p.Leftovers
	if budget <= 0 || scanned <= budget {
		return p, nil
	}
	if _, err := currentScan(dataDir); err != nil {
		return p, fmt.Errorf("nothing can be deleted, because it isn't known which scan is the current one: %w", err)
	}
	seen := map[string]int{}
	var free []Scan
	for _, s := range scans {
		// It can be anything, or a copy that the user made and renamed.
		if s.Err != nil || index.NameTime(s.Path).IsZero() {
			continue
		}
		// Different drives can be mounted at the same path, each as a destination of its own.
		same := fmt.Sprintf("%q %q", s.Summary.Destination, slices.Sorted(slices.Values(s.Summary.Roots)))
		if seen[same]++; seen[same] > protectedScans && mayGo(dataDir, s.Path) == nil {
			free = append(free, s)
		}
	}
	h := sha256.New()
	for _, s := range slices.Backward(free) {
		if scanned-p.Size <= budget {
			break
		}
		p.Delete = append(p.Delete, s)
		p.Size += s.Size
		_, _ = fmt.Fprintf(h, "%q %d %q\n", filepath.Base(s.Path), s.Size, s.Summary.ID)
	}
	if len(p.Delete) > 0 {
		p.Code = fmt.Sprintf("%x", h.Sum(nil))[:12]
	}
	return p, nil
}

// Prune deletes what Preview returns now, if code approves that, and else returns ErrCode. It writes a summary of
// each scan first and stops at the first failure. Only the first deleted ones of p.Delete are gone then.
func Prune(ctx context.Context, dataDir string, budget int64, code string) (p Pruning, deleted int, err error) {
	if err := index.CheckDataDir(dataDir); err != nil {
		return p, 0, err
	}
	unlock, err := index.LockDir(dataDir)
	if err != nil {
		return p, 0, err
	}
	defer unlock()
	if p, err = Preview(dataDir, budget); err != nil {
		return p, 0, err
	}
	if p.Code == "" || p.Code != code {
		return p, 0, ErrCode
	}
	for i, s := range p.Delete {
		if err := remove(ctx, dataDir, s); err != nil {
			return p, i, fmt.Errorf("%s was not deleted: %w", filepath.Base(s.Path), err)
		}
	}
	return p, len(p.Delete), nil
}

func remove(ctx context.Context, dataDir string, s Scan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := summarize(s); err != nil {
		return fmt.Errorf("its summary could not be saved: %w", err)
	}
	// Programs other than diskmap don't wait for the lock.
	if err := mayGo(dataDir, s.Path); err != nil {
		return err
	}
	if err := index.CheckFile(s.Path, s.file); err != nil {
		return err
	}
	return os.Remove(s.Path)
}

// mayGo returns an error if the index at path is pinned or current, or could be.
func mayGo(dataDir, path string) error {
	if is, err := pinned(path); err != nil {
		return err
	} else if is {
		return errors.New("it is pinned")
	}
	current, err := currentScan(dataDir)
	if err != nil || current == nil {
		return err
	}
	st, err := os.Lstat(path)
	if err == nil && os.SameFile(st, current) {
		err = errors.New("it is the current scan")
	}
	return err
}

// currentScan returns the file that current.db leads to, or nil if there is none. Unlike Snapshot.Current, it also
// follows a link that diskmap didn't make.
func currentScan(dataDir string) (fs.FileInfo, error) {
	st, err := os.Stat(filepath.Join(dataDir, "current.db"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return st, err
}
