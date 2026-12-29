package rusttargets

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
)

const (
	// stagingName is a folder in rust_targets that no project's destination may use.
	// It holds one entry per unfinished move: the copy and a file that says whose it is.
	stagingName = ".diskmap-staging"
	ownerFile   = "owner.json"
	stagedData  = "data"
)

// owner says which move a staging entry belongs to.
type owner struct {
	Source string `json:"source"`
	// ID identifies the moved folder itself: renaming it or deleting files in it changes
	// neither its inode nor its birth time.
	ID string `json:"id"`
}

// identity returns the inode and the birth time of what is at path, or a refusal if it has none. Tests replace it.
var identity = sysIdentity

// ownerOf describes the move of the target folder that is now at folder.
func ownerOf(target, folder string) (owner, error) {
	ino, born, err := identity(folder)
	if err != nil {
		return owner{}, err
	}
	return owner{target, fmt.Sprintf("%x-%x", ino, born)}, nil
}

// StagingIn is the folder in rust_targets that holds the unfinished moves.
func StagingIn(rustTargets string) string { return filepath.Join(rustTargets, stagingName) }

func (r *runner) stagingEntry(dest string) string {
	return filepath.Join(StagingIn(r.dest.RustTargets), filepath.Base(dest))
}

// createStaging makes an empty entry and flushes its owner file, so that no copy can
// exist on disk without one.
func createStaging(entry string, own owner) error {
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(entry, 0o755); err != nil {
		return err
	}
	out, err := json.Marshal(own)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(entry, ownerFile), out, 0o644); err != nil {
		return err
	}
	for _, path := range []string{filepath.Join(entry, ownerFile), entry, filepath.Dir(entry), filepath.Dir(filepath.Dir(entry))} {
		if err := index.SyncPath(path); err != nil {
			return err
		}
	}
	return nil
}

// checkStaging returns an error unless the entry belongs to this exact move and holds nothing else.
func checkStaging(entry string, own owner) error {
	err := func() error {
		if !isDir(entry) {
			return errors.New("not a folder")
		}
		items, err := os.ReadDir(entry)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.Name() != ownerFile && item.Name() != stagedData {
				return fmt.Errorf("unknown item %s", item.Name())
			}
		}
		data, err := os.ReadFile(filepath.Join(entry, ownerFile))
		if err != nil {
			return err
		}
		var got owner
		if err := json.Unmarshal(data, &got); err != nil {
			return fmt.Errorf("%s: %w", ownerFile, err)
		}
		if got != own {
			return fmt.Errorf("it belongs to another move, of %s", got.Source)
		}
		return nil
	}()
	if err != nil {
		return fmt.Errorf("%s can't be matched to this move and was kept; check it, delete it yourself if nothing needs it, and run again: %w", entry, err)
	}
	return nil
}

// discardStaging removes what an earlier try at this move left in staging.
func (r *runner) discardStaging(dest string, own owner) error {
	entry := r.stagingEntry(dest)
	if err := r.checkContained(entry); err != nil {
		return err
	}
	// A crash while creating or discarding an entry can leave it empty, without an owner
	// file. Rmdir removes only empty folders, unlike os.Remove.
	if err := syscall.Rmdir(entry); err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := checkStaging(entry, own); err != nil {
		return err
	}
	if err := r.checkMounts(entry); err != nil {
		return fmt.Errorf("discard staged copy: %w", err)
	}
	// The owner file goes last, so a crash in between leaves an entry that can still be matched.
	err := removeTree(filepath.Join(entry, stagedData), nil)
	if err == nil {
		err = os.Remove(filepath.Join(entry, ownerFile))
	}
	if err == nil {
		err = syscall.Rmdir(entry)
	}
	if err != nil {
		return fmt.Errorf("discard staged copy %s: %w", entry, err)
	}
	return index.SyncPath(filepath.Dir(entry))
}

// checkContained returns an error unless the part of path that exists is really inside the
// destination root and on its volume. A symlink or a mount on the way can lead elsewhere.
func (r *runner) checkContained(path string) error {
	root, err := mount.Canonical(r.dest.Root)
	if err != nil {
		return err
	}
	existing := path
	for !exists(existing) && existing != filepath.Dir(existing) {
		existing = filepath.Dir(existing)
	}
	resolved, err := mount.Canonical(existing)
	if err != nil {
		return err
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return err
	}
	if inodeOf(rootInfo) != r.root {
		return fmt.Errorf("%s is not the drive this run started with", r.dest.Root)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if !config.Within(root, resolved) || stat(info).Dev != stat(rootInfo).Dev {
		return fmt.Errorf("%s leads to %s, which is not inside %s on the same volume", path, resolved, r.dest.Root)
	}
	return nil
}
