package history

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/llbbl/diskmap/internal/index"
)

// SetPin adds or removes the empty file that marks the index at path as pinned. The index has to be
// in dataDir itself. changed is false if there was nothing to do.
func SetPin(dataDir, path string, pin bool) (changed bool, err error) {
	unlock, err := index.LockDir(dataDir)
	if err != nil {
		return false, err
	}
	defer unlock()
	if path, err = find(dataDir, path); err != nil {
		return false, err
	}
	if was, err := pinned(path); err != nil || was == pin {
		return false, err
	}
	if pin {
		err = create(marker(path))
	} else if err = os.Remove(marker(path)); err != nil {
		err = fmt.Errorf("not unpinned: %w", err)
	}
	if err != nil {
		return false, err
	}
	if err := index.SyncPath(dataDir); err != nil {
		return true, fmt.Errorf("the pin was changed, but a power loss could undo that: %w", err)
	}
	return true, nil
}

func create(path string) error {
	// O_EXCL also fails on a link, so nothing outside data_dir is written.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("not pinned: %w", err)
	}
	return f.Close()
}

// find returns the finished index at path as dataDir lists it.
func find(dataDir, path string) (string, error) {
	snapshots, err := index.Snapshots(dataDir)
	if err != nil {
		return "", err
	}
	// Comparing the folders and not their paths allows for links and for case that doesn't matter.
	in, err := os.Stat(dataDir)
	if err != nil {
		return "", err
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	for _, s := range snapshots {
		if os.SameFile(in, parent) && filepath.Base(s.Path) == filepath.Base(path) {
			return s.Path, nil
		}
	}
	// A name alone wouldn't say that the file in the working folder was meant.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return "", fmt.Errorf("%s is not a scan in data_dir", path)
}

func marker(path string) string { return path + ".pin" }

// pinned is also true with an error, so that a scan is kept in case of doubt.
func pinned(path string) (bool, error) {
	st, err := os.Lstat(marker(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err == nil && (!st.Mode().IsRegular() || st.Size() != 0) {
		err = fmt.Errorf("%s is not a file that diskmap made; move it away first", marker(path))
	}
	return true, err
}
