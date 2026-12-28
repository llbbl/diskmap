package apply

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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
		found, err := r.settle(ctx, m, job)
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
func (r *run) settle(stop context.Context, m moves.Move, job transfer.Job) (extent, error) {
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
			// Only reading the files again can take long, so only that stops with the run.
			if why, published, err := intact(stop, m, job, r.record.Files(m.ID)); err != nil {
				return leave(err)
			} else if why != "" && published {
				return leave(changed(m, job, why))
			} else if why != "" {
				return some, r.giveUp(m, job) // something else has its place, so the check of the plan refuses it
			}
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

// held returns an error if the config protects what ending m changes: its staging folder and, with
// publish, the names of its copy at the target.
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

// place is the drive of a move, and where its copy belongs there.
type place struct {
	root   *os.Root
	top    fs.FileInfo
	target string // below the root
}

func open(m moves.Move) (p place, err error) {
	if p.target, err = filepath.Rel(m.Root, m.Destination); err != nil {
		return p, err
	}
	if p.root, err = os.OpenRoot(m.Root); err != nil {
		return p, err
	}
	if p.top, err = p.root.Lstat("."); err != nil {
		_ = p.root.Close() // it was only read
	}
	return p, err
}

// above is the folder that the items of a move are put into.
func (p place) above(m moves.Move) string {
	if m.Kind == plan.Folder {
		return filepath.Dir(p.target)
	}
	return p.target
}

// way says whether the folders that lead to path are there. It is some if one of them is a link or on
// another drive, because what is behind that says nothing about the copy.
func (p place) way(path string) (extent, error) {
	at := "."
	for name := range strings.SplitSeq(path, "/") {
		at = filepath.Join(at, name)
		if st, err := p.root.Lstat(at); walk.Gone(err) {
			return none, nil
		} else if err != nil {
			return none, err
		} else if !st.IsDir() || device(st) != device(p.top) {
			return some, nil
		}
	}
	return all, nil
}

// has says what is at path: nothing, f as it was recorded by kind, size and time, or something else.
func (p place) has(path string, f moves.File) (extent, error) {
	st, err := p.root.Lstat(path)
	if walk.Gone(err) {
		return none, nil
	} else if err != nil {
		return none, err
	}
	same, err := matches(p.root, path, f, st)
	if err != nil || !same || device(st) != device(p.top) {
		return some, err
	}
	return all, nil
}

// look compares the target of a move with its recorded files by kind, size and time.
func look(ctx context.Context, m moves.Move, files iter.Seq2[moves.File, error]) (extent, error) {
	p, err := open(m)
	if err != nil {
		return none, err
	}
	defer func() { _ = p.root.Close() }() // it was only read
	if there, err := p.way(p.above(m)); there != all || err != nil {
		return there, err
	}
	found, missing := false, false
	for f, err := range files {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return none, err
		}
		switch at, err := p.has(filepath.Join(p.target, f.Path), f); {
		case err != nil:
			return none, err
		case at == some:
			return some, nil
		case at == none:
			missing = missing || !finder(f)
		default:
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

// intact returns why the rest of a copy can't go to its target, or nothing if every recorded file is as
// recorded in one place: at the target, or in the staging folder. It reads the files there again, because
// the size and time of a file survive a change of its content. published is whether a part of the copy
// has left the staging folder, so that it can't just be made again.
func intact(ctx context.Context, m moves.Move, job transfer.Job, files iter.Seq2[moves.File, error]) (why string, published bool, err error) {
	say := func(format string, path string) {
		if why == "" {
			why = fmt.Sprintf(format, path)
		}
	}
	p, err := open(m)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = p.root.Close() }() // it was only read
	staged, err := filepath.Rel(m.Root, job.Checked())
	if err != nil {
		return "", false, err
	}
	for _, path := range []string{p.above(m), staged} {
		if there, err := p.way(path); err != nil {
			return "", false, err
		} else if there == some {
			return fmt.Sprintf("%q is not a folder of that drive", filepath.Join(m.Root, path)), true, nil
		}
	}
	for f, err := range files {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return "", false, err
		}
		here, err := p.has(filepath.Join(p.target, f.Path), f)
		if err != nil {
			return "", false, err
		}
		there, err := p.has(filepath.Join(staged, f.Path), f)
		if err != nil {
			return "", false, err
		}
		if f.Kind == moves.Folder {
			if here != all && there != all {
				say("the folder %q is neither at the target nor in the staging folder", f.Path)
			}
			continue
		}
		// With its copy still in the staging folder, what has its name at the target is something else.
		published = published || there == none && (here != none || !finder(f))
		switch {
		case there == some:
			say("%q in the staging folder is not what was copied", f.Path)
		case there == all && here != none:
			say("something else is at the target as %q, and its copy is still in the staging folder", f.Path)
		case here == some:
			say("%q at the target is not what was copied", f.Path)
		case here == none && there == none && !finder(f):
			say("%q is neither at the target nor in the staging folder", f.Path)
		case there == all && f.Kind == moves.Regular && why == "":
			if sum, err := digest(p.root, filepath.Join(staged, f.Path)); err != nil {
				return "", false, err
			} else if sum != f.SHA256 {
				say("%q in the staging folder has other content than what was copied", f.Path)
			}
		}
	}
	return why, published, nil
}

func digest(root *os.Root, path string) (sum [sha256.Size]byte, err error) {
	f, err := root.Open(path)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }() // it was only read
	h := sha256.New()
	_, err = io.Copy(h, f)
	return [sha256.Size]byte(h.Sum(nil)), err
}

// changed is the error for an interrupted copy that is no longer what was recorded.
func changed(m moves.Move, job transfer.Job, why string) error {
	return fmt.Errorf("it was interrupted and can't be finished, because %s. Nothing was changed, and the original is still there. "+
		"Either put that right, or to have it copied again, delete %q and what this copy put at %q by hand. Then run this again",
		why, job.Staging(), m.Destination)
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
