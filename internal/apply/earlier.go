package apply

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
	"github.com/llbbl/diskmap/internal/walk"
)

// job returns the job of an earlier move, if a run can have been interrupted during it, it went to a
// destination of this plan, and the recorded volume is there.
func (r *run) job(m moves.Move) (transfer.Job, bool) {
	v := r.volumes[m.Root]
	if v == nil || v.uuid != m.VolumeUUID || m.State == moves.Removing || m.State == moves.Done {
		return transfer.Job{}, false
	}
	return jobOf(m, v.dev, v.ino), true
}

// cleanUp ends what earlier runs didn't. It returns the moves that copied an entry of this file, and
// those whose copy is gone, which only fail once the check of the plan passed.
func (r *run) cleanUp(ctx context.Context) (before, gone []moves.Move, err error) {
	list, err := r.record.All()
	if err != nil {
		return nil, nil, err
	}
	for _, m := range list {
		if err := ctx.Err(); err != nil {
			return before, gone, err
		}
		job, ok := r.job(m)
		if !ok {
			continue
		}
		found, err := r.settle(m, job)
		if err == nil && found == none {
			err = proven(m)
		}
		if err != nil {
			return before, gone, fmt.Errorf("an earlier copy of %q: %w", m.Source, err)
		}
		switch found {
		case all:
			before = append(before, m)
		case none:
			gone = append(gone, m)
		}
	}
	return before, gone, nil
}

// proven returns an error if nothing shows that the drive of a copy that is gone is the one it was on.
// If the drive has a UUID, job has compared it.
func proven(m moves.Move) error {
	if m.VolumeUUID != "" {
		return nil
	}
	return fmt.Errorf("%q was copied to %q before, but it isn't there now, and the drive has no UUID to show that it is the same one. "+
		"Nothing was changed there. If you removed the copy on purpose, make a new plan with: diskmap plan --save", m.Source, m.Destination)
}

// giveUp records that a move failed and removes its staged copy. If it is stopped in between, the next
// run removes the rest.
func (r *run) giveUp(m moves.Move, job transfer.Job) error {
	if m.State != moves.Failed {
		job.Discarding = func() error {
			if err := r.record.Change(m.ID, moves.Failed); err != nil {
				return err
			}
			hook("given up")
			return nil
		}
	}
	if err := transfer.Discard(job); err != nil {
		return fmt.Errorf("the rest of the copy stays in %q: %w", job.Staging(), err)
	}
	return nil
}

// settle ends a move that was interrupted. If it is one of this file, all or none say whether its copy is
// at the target. In every other case, there is nothing more to do, and it returns some.
func (r *run) settle(m moves.Move, job transfer.Job) (extent, error) {
	mine, staged := m.Plan == r.File.Hash, exists(job.Staging())
	// A move of another plan stays as it is where one of this plan is an error.
	leave := func(err error) (extent, error) {
		if mine {
			return some, err
		}
		return some, nil
	}
	if staged {
		if err := r.held(m, job, false, nil); err != nil {
			return leave(err)
		}
	}
	switch {
	case m.State == moves.Copying, m.State == moves.Failed && staged:
		return some, r.giveUp(m, job)
	case m.State == moves.Failed, !mine && !staged:
		return some, nil
	}
	// ctx isn't for this: stopping between two steps would only leave the same work for the next run.
	ctx := context.Background()
	found, err := look(ctx, m, r.record.Files(m.ID))
	if err != nil && !mine {
		return some, nil // the run of the other plan will say why
	} else if err != nil {
		return some, err
	}
	if found == none {
		waiting, err := transfer.Waiting(job)
		if err != nil {
			return some, err
		} else if waiting {
			return some, r.giveUp(m, job)
		}
	} else if staged {
		// Discard removes the marker last, so Publish was done with a staging folder that is empty.
		if left, err := os.ReadDir(job.Staging()); err != nil {
			return some, err
		} else if len(left) > 0 {
			if err := r.held(m, job, true, r.record.Files(m.ID)); err != nil {
				return leave(err)
			}
			// It only goes on with what it had begun. If something else is in the way, it changes nothing.
			if err := transfer.Publish(job); err != nil {
				return some, r.unpublished(m, job, err)
			}
		}
		if err := transfer.Discard(job); err != nil {
			return some, fmt.Errorf("%q was not removed: %w", job.Staging(), err)
		}
		if !mine {
			return some, nil
		}
		if found, err = look(ctx, m, r.record.Files(m.ID)); err != nil {
			return some, err
		}
	}
	if !mine {
		return some, nil
	}
	if found == some {
		return some, incomplete(m)
	}
	return found, nil
}

// held returns an error if the config protects what ending m changes: its staging folder, or with publish
// what the rest of its copy becomes at the target.
func (r *run) held(m moves.Move, job transfer.Job, publish bool, files iter.Seq2[moves.File, error]) error {
	paths := r.cfg.Protect.Paths
	if len(paths) == 0 {
		return nil
	}
	kept, err := plan.Covers(paths, job.Staging(), true)
	if kept == "" && err == nil && publish {
		kept, err = plan.Covers(paths, m.Destination, true)
		if kept != "" && err == nil && m.Kind == plan.Files {
			// Only its own files go into that folder, so what else is in there doesn't count.
			kept = ""
			for f, failed := range files {
				if failed != nil {
					return failed
				}
				if kept, err = plan.Covers(paths, filepath.Join(m.Destination, f.Path), true); kept != "" || err != nil {
					break
				}
			}
		}
	}
	if kept == "" || err != nil {
		return err
	}
	return fmt.Errorf("it was interrupted, and its unfinished copy in %q stays as it is, because the config protects %q. "+
		"Without that entry in [protect], a run removes that copy or moves it on to %q, and then copies what is missing",
		job.Staging(), kept, m.Destination)
}

// unpublished gives up a move after err from Publish, and returns nil if that works. If all of the copy has
// left the staging folder, that stays, so that no run trusts the target without publishing again.
func (r *run) unpublished(m moves.Move, job transfer.Job, err error) error {
	if waiting, failed := transfer.Waiting(job); failed != nil {
		return also(err, failed)
	} else if waiting {
		if failed := r.giveUp(m, job); failed != nil {
			return also(err, failed)
		}
		return nil
	}
	return fmt.Errorf("%w. The next run tries again. If that fails too, you can delete %q by hand", err, job.Staging())
}

func incomplete(m moves.Move) error {
	return fmt.Errorf("%q was copied to %q before, but what is there now isn't all as it was recorded. Nothing was changed there. "+
		"Look at both, and then make a new plan with: diskmap plan --save", m.Source, m.Destination)
}

// extent says how much of a move is at its target.
type extent int

const (
	none extent = iota
	some        // of it, or something else that has one of its names or is on the way
	all
)

// look compares the target of a move with its recorded files by kind, size and time.
func look(ctx context.Context, m moves.Move, files iter.Seq2[moves.File, error]) (extent, error) {
	root, err := os.OpenRoot(m.Root)
	if err != nil {
		return none, err
	}
	defer func() { _ = root.Close() }() // it was only read
	top, err := root.Lstat(".")
	if err != nil {
		return none, err
	}
	target, err := filepath.Rel(m.Root, m.Destination)
	if err != nil {
		return none, err
	}
	way, at := target, "."
	if m.Kind == plan.Folder {
		way = filepath.Dir(target)
	}
	for name := range strings.SplitSeq(way, "/") {
		at = filepath.Join(at, name)
		if st, err := root.Lstat(at); walk.Gone(err) {
			return none, nil
		} else if err != nil {
			return none, err
		} else if !st.IsDir() || device(st) != device(top) {
			return some, nil // what is behind a link or a mount says nothing about the copy
		}
	}
	found, missing := false, false
	for f, err := range files {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return none, err
		}
		path := filepath.Join(target, f.Path)
		st, err := root.Lstat(path)
		if walk.Gone(err) {
			missing = missing || !finder(f)
		} else if err != nil {
			return none, err
		} else if same, err := matches(root, path, f, st); err != nil {
			return none, err
		} else if !same || device(st) != device(top) {
			return some, nil
		} else {
			found = true
		}
		if found && missing {
			return some, nil
		}
	}
	if found {
		return all, nil
	}
	return none, nil
}

func device(st fs.FileInfo) uint64 { return uint64(st.Sys().(*syscall.Stat_t).Dev) }

// finder reports whether f is one of the files that Finder writes and removes as it likes.
func finder(f moves.File) bool {
	return f.Kind == moves.Regular && filepath.Base(f.Path) == ".DS_Store"
}

// matches ignores the time of a folder, which can change when someone only looks into it with Finder.
func matches(root *os.Root, path string, f moves.File, st fs.FileInfo) (bool, error) {
	late := st.ModTime().UnixNano() - f.Mtime
	onTime := late <= transfer.Tolerance && late >= -transfer.Tolerance
	switch f.Kind {
	case moves.Folder:
		return st.IsDir(), nil
	case moves.Regular:
		return st.Mode().IsRegular() && (finder(f) || st.Size() == f.Size && onTime), nil
	}
	if st.Mode().Type() != fs.ModeSymlink {
		return false, nil
	}
	to, err := root.Readlink(path)
	return to == f.Target && onTime, err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}
