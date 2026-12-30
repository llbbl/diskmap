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
	"slices"
	"strings"
	"syscall"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
	"github.com/llbbl/diskmap/internal/walk"
)

// job returns the job of an earlier move, if it went to a destination of this plan, and the recorded volume is there.
func (r *run) job(m moves.Move) (transfer.Job, bool) {
	v := r.volumes[m.Root]
	if v == nil || v.uuid != m.VolumeUUID {
		return transfer.Job{}, false
	}
	job := r.jobOf(m, v.dev, v.ino)
	job.Limits, job.Left = v.limits, r.left(m)
	if r.record == nil && !v.local {
		// A check can't test the share. This is only for reading: a marker that was cut off, and an empty folder at
		// the target, are then known for what they are.
		job.Limits.NoExclusiveRename = true
	}
	return job, true
}

// left returns a transfer.Job.Left that notes what stays at the target of m.
func (r *run) left(m moves.Move) func(error) {
	return func(reason error) {
		r.notes = append(r.notes, fmt.Sprintf("the staged copy of %q is given up, but what is at its target stays. %v", m.Source, reason))
	}
}

// removing reports whether originals of m can be gone, so that it must not be copied again. That includes one that was
// copied back or is being copied back, because this only begins where they are gone.
func removing(m moves.Move) bool {
	return m.State == moves.Removing || m.State == moves.Done || m.ReturningAt != 0
}

// cleanUp ends what earlier runs didn't. It returns the moves that copied an entry of this file, and
// those whose copy isn't at its target. They only fail once the check of the plan has looked at the
// originals, because a staged copy can be the last one.
func (r *run) cleanUp(ctx context.Context) (before, gone []moves.Move, err error) {
	list, err := r.record.All()
	if err != nil {
		return nil, nil, err
	}
	for _, m := range list {
		if err := ctx.Err(); err != nil {
			return before, gone, err
		}
		if m.Plan == r.File.Hash && removing(m) {
			before = append(before, m)
			continue
		}
		if m.ReturningAt != 0 { // a copy back reads what is at the destination, so another plan leaves that alone
			continue
		}
		job, ok := r.job(m)
		if !ok {
			continue
		}
		found, err := r.settle(ctx, m, job, false)
		if m.Plan != r.File.Hash {
			if err != nil || found == none {
				r.skipped(ctx, m, job, err)
			}
			continue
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

// covered returns the moves of gone whose originals the check of left looks at. The staged copies of others stay.
func (r *run) covered(ctx context.Context, gone []moves.Move, left *plan.File) (found []moves.Move) {
	entries := left.Entries()
	for _, m := range gone {
		if slices.ContainsFunc(entries, func(e plan.Entry) bool { return e.ID == m.Entry }) {
			found = append(found, m)
		} else {
			r.stay(ctx, m)
		}
	}
	return found
}

// stay notes the staged copies of this plan that the run leaves where they are.
func (r *run) stay(ctx context.Context, list ...moves.Move) {
	for _, m := range list {
		job, _ := r.job(m)
		if ctx.Err() != nil || !staged(m, job) {
			continue
		}
		how := "It is unfinished, so files in it can be missing or incomplete"
		if wasChecked(m, job) {
			how = fmt.Sprintf("It was fully checked, and its files are in %q", job.Checked())
		}
		taken := ""
		if !r.volumes[m.Root].local {
			// Whatever keeps this from being read, the error that the run ends with says more.
			switch empty, ours, _ := transfer.AtTarget(job); {
			case ours: // only if the share has an exclusive rename again, or else the run finishes this copy
				taken = fmt.Sprintf(". Its target %q is taken by an empty folder that diskmap made for this copy. You can remove that empty folder and run again", m.Destination)
			case empty:
				taken = fmt.Sprintf(". Its target %q is taken by an empty folder, and nothing shows that diskmap made it. If you didn't make it, "+
					"you can remove that empty folder and run again", m.Destination)
			}
		}
		r.notes = append(r.notes, fmt.Sprintf("the staged copy of %q from an earlier run stays in %q. %s. Keep it until you know that the originals exist and are intact. "+
			"If you delete that staging folder by hand, don't approve this plan again, but make a new one with: diskmap plan --save%s", m.Source, job.Staging(), how, taken))
	}
}

// taken is the room that a staging folder takes. What can't be read doesn't count, so at worst the check asks for
// too much.
func taken(ctx context.Context, staging string) (bytes int64) {
	seen := map[uint64]bool{} // hard links take their room once
	_ = filepath.WalkDir(staging, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return ctx.Err()
		}
		if info, err := d.Info(); err == nil {
			if st := info.Sys().(*syscall.Stat_t); !seen[st.Ino] {
				seen[st.Ino] = true
				bytes += st.Blocks * 512
			}
		}
		return nil
	})
	return bytes
}

// skipped notes an interrupted copy of another plan that is left over. If ctx is why, nothing is wrong with it.
// After any other err, the staging folder can be all that shows that the target is wrong, so nothing advises to delete it.
func (r *run) skipped(ctx context.Context, m moves.Move, job transfer.Job, err error) {
	if ctx.Err() != nil {
		return
	}
	advice := "A check of its own plan file says what to do with it"
	if err == nil {
		advice = "A new plan file doesn't use or remove it, even for the same folder. You can delete that staging folder by hand once you know " +
			"that the originals exist. Don't approve that other plan again after that, but make a new one with: diskmap plan --save"
	}
	r.notes = append(r.notes, fmt.Sprintf("an earlier copy of %q from another plan was interrupted, and what is left of it stays. Its staging folder is %q. %s",
		m.Source, job.Staging(), advice))
}

// proven returns an error if nothing shows that the drive of a copy that is gone is the one it was on.
// If the drive has a UUID, job has compared it.
func proven(m moves.Move) error {
	if m.VolumeUUID != "" {
		return nil
	}
	return fmt.Errorf("%q was %s %q before, but it isn't there now, and the drive has no UUID to show that it is the same one. "+
		"Nothing was changed there. If you removed the copy on purpose, make a new plan with: diskmap plan --save", m.Source, happened(m), m.Destination)
}

// giveUp records that a move failed and removes its staged copy. If it is stopped in between, the next
// run removes the rest. An adopted one has none, and what is at its target stays.
func (r *run) giveUp(m moves.Move, job transfer.Job) error {
	if m.Adopted {
		if m.State == moves.Failed {
			return nil
		}
		return r.record.Change(m.ID, moves.Failed)
	}
	if m.State != moves.Failed {
		job.Discarding = func() error {
			if err := r.record.Change(m.ID, moves.Failed); err != nil {
				return err
			}
			r.hook("given up")
			return nil
		}
	}
	return stays(job, transfer.Discard(job))
}

// disposable returns the error with which giveUp would refuse, and changes nothing.
func disposable(job transfer.Job) error {
	asked := errors.New("only asked")
	job.Discarding = func() error { return asked }
	if err := transfer.Discard(job); !errors.Is(err, asked) {
		return stays(job, err)
	}
	return nil
}

func stays(job transfer.Job, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("the rest of the copy stays in %q: %w", job.Staging(), err)
}

// settle ends a move that was interrupted, but leaves a copy that is still staged and returns none, unless passed says
// that the check of the plan accepted it. If the move is one of this file, all or none say whether its copy is at the
// target. In every other case, there is nothing more to do, and it returns some.
func (r *run) settle(ctx context.Context, m moves.Move, job transfer.Job, passed bool) (_ extent, err error) {
	mine, staged := m.Plan == r.File.Hash, staged(m, job)
	if staged {
		if err := r.held(m, job, false, nil); err != nil {
			return some, err
		}
		if job.Limits, err = r.limits(job); err != nil {
			return some, err
		}
	}
	switch {
	case m.State == moves.Copying && !staged:
		return some, r.record.Change(m.ID, moves.Failed)
	case !staged && (m.State == moves.Failed || !mine):
		return some, nil
	case m.State != moves.Verified:
		return none, disposable(job)
	}
	if staged {
		rest, err := os.ReadDir(job.Staging())
		if err != nil {
			return some, unread(m, job, err)
		}
		// Discard removes the marker last, so Publish was done with a staging folder that is empty.
		if len(rest) > 0 {
			if found, err := leftover(ctx, m, job, r.record.Files(m.ID), passed); err != nil || found == none {
				return found, err
			}
			if err := r.held(m, job, true, r.record.Files(m.ID)); err != nil {
				return some, err
			}
			if err := transfer.Publish(job); err != nil {
				return some, unfinished(m, job, err)
			}
		}
		if err := transfer.Discard(job); err != nil {
			return some, fmt.Errorf("%q was not removed: %w", job.Staging(), err)
		}
	}
	if !mine {
		return some, nil
	}
	// Only leftover reads whole files, so only that stops with ctx. The rest is quick, and stopping between
	// two steps would leave the same work for the next run.
	return finished(context.Background(), m, r.record.Files(m.ID))
}

// preview says how much of a move is at its target, or will be after settle. It finds the errors of settle
// that show without writing, and changes nothing. For moves of other plans, it returns the same as settle.
func (r *run) preview(ctx context.Context, m moves.Move, job transfer.Job) (extent, error) {
	mine, staged := m.Plan == r.File.Hash, staged(m, job)
	if !mine && !staged {
		return some, nil
	}
	if staged {
		if err := r.held(m, job, false, nil); err != nil {
			return some, err
		}
	}
	if m.State != moves.Verified && m.Adopted {
		return none, nil
	}
	if m.State != moves.Verified {
		return none, disposable(job)
	}
	files, err := moves.ReadFiles(r.cfg.DataDir, r.cfg.Path, m)
	if err != nil {
		return some, err
	}
	if staged {
		rest, err := os.ReadDir(job.Staging())
		if err != nil {
			return some, unread(m, job, err)
		}
		if len(rest) > 0 {
			found, err := leftover(ctx, m, job, moves.Each(files), false)
			if err != nil || found == none {
				return found, err
			}
			return found, r.held(m, job, true, moves.Each(files))
		}
	}
	if !mine {
		return some, nil
	}
	return finished(ctx, m, moves.Each(files))
}

// finished returns all or none for a copy that has no staging folder, or an error if it was changed or can be on
// another drive.
func finished(ctx context.Context, m moves.Move, files iter.Seq2[moves.File, error]) (extent, error) {
	found, err := look(ctx, m, files)
	if err == nil && found == some {
		err = incomplete(m)
	} else if err == nil && found == none {
		err = proven(m)
	}
	return found, err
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

// unpublished gives up a move after err from Publish, and returns what to tell. Once a part of the copy
// has left the staging folder, the rest stays there. Without an exclusive rename, all of it stays, because an empty
// folder can be the reason, and copying again over a network can take hours.
func (r *run) unpublished(m moves.Move, job transfer.Job, files []moves.File, err error) error {
	where, failed := transfer.Inspect(job)
	if failed != nil {
		return unfinished(m, job, err)
	}
	if all, failed := whole(m, moves.Each(files), where); failed != nil || !all {
		return unfinished(m, job, err)
	}
	if job.Limits.NoExclusiveRename {
		return fmt.Errorf("%w. The checked copy stays in %q, and the next run goes on with it", err, job.Staging())
	}
	return also(err, r.giveUp(m, job))
}

func unfinished(m moves.Move, job transfer.Job, err error) error {
	return fmt.Errorf("%w. The next run looks at it again, and finishes it if it can. Until then, keep %s", err, places(m, job))
}

func incomplete(m moves.Move) error {
	return fmt.Errorf("%q was %s %q before, but what is there now isn't all as it was recorded. Nothing was changed there. "+
		"Look at both, and then make a new plan with: diskmap plan --save", m.Source, happened(m), m.Destination)
}

// happened goes between the source and the destination of a move.
func happened(m moves.Move) string {
	if m.Adopted {
		return "recorded at"
	}
	return "copied to"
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

// leftover says how much of a checked copy has left its staging folder: none, or if Publish can finish it, some
// or all. The error is for a copy that must stay as it is. One that is all staged counts as some with passed, or if its
// empty folder is at the target, which the check of the plan would take for someone else's.
func leftover(ctx context.Context, m moves.Move, job transfer.Job, files iter.Seq2[moves.File, error], passed bool) (extent, error) {
	where, err := transfer.Inspect(job)
	if differs := (transfer.Changed{}); errors.As(err, &differs) {
		return some, changed(m, job, err.Error())
	} else if err != nil {
		return some, unread(m, job, err)
	}
	if all, err := whole(m, files, where); err != nil {
		return some, err
	} else if all && !passed {
		if !job.Limits.NoExclusiveRename {
			return none, nil
		}
		if _, ours, err := transfer.AtTarget(job); err != nil {
			return some, unread(m, job, err)
		} else if !ours {
			return none, nil
		}
	}
	found, why, err := intact(ctx, m, job, files, where)
	if ctx.Err() != nil {
		return some, ctx.Err()
	} else if err != nil {
		return some, unread(m, job, err)
	} else if why != "" {
		return some, changed(m, job, why)
	}
	return found, nil
}

// whole reports whether every recorded file is still staged. A Finder file can be missing. But single files are
// published one by one, so if one is at the target then, that may be it.
func whole(m moves.Move, files iter.Seq2[moves.File, error], where map[string]transfer.Place) (bool, error) {
	for f, err := range files {
		if err != nil {
			return false, err
		}
		if where[f.Path] != transfer.Staged && (!finder(f) || m.Kind == plan.Files && exists(filepath.Join(m.Destination, f.Path))) {
			return false, nil
		}
	}
	return true, nil
}

// intact returns whether all or some of a copy is at its target, and why Publish can't finish it, or nothing
// if every recorded file is as recorded in one place. It reads the staged files again, because the size and
// time of a file survive a change of its content.
func intact(ctx context.Context, m moves.Move, job transfer.Job, files iter.Seq2[moves.File, error], where map[string]transfer.Place) (found extent, why string, err error) {
	p, err := open(m)
	if err != nil {
		return some, "", err
	}
	defer func() { _ = p.root.Close() }() // it was only read
	staged, err := filepath.Rel(m.Root, job.Checked())
	if err != nil {
		return some, "", err
	}
	found = all
	for f, err := range files {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return some, "", err
		}
		if f.Kind == moves.Folder {
			// What is below may be behind a link now, so nothing there can be looked at.
			if where[f.Path] == transfer.Nowhere {
				return some, fmt.Sprintf("the folder %q is neither at the target nor in the staging folder", f.Path), nil
			}
			continue
		}
		here, err := p.has(filepath.Join(p.target, f.Path), f)
		if err != nil {
			return some, "", err
		}
		there, err := p.has(filepath.Join(staged, f.Path), f)
		if err != nil {
			return some, "", err
		}
		if there != none {
			found = some
		}
		switch {
		case there == some:
			return some, fmt.Sprintf("%q in the staging folder is not what was copied", f.Path), nil
		case there == all && here != none:
			return some, fmt.Sprintf("something else is at the target as %q, and its copy is still in the staging folder", f.Path), nil
		case here == some, here == all && where[f.Path] != transfer.Published && !finder(f):
			return some, fmt.Sprintf("%q at the target is not what was copied", f.Path), nil
		case here == none && there == none && !finder(f):
			return some, fmt.Sprintf("%q is neither at the target nor in the staging folder", f.Path), nil
		case there == all && f.Kind == moves.Regular:
			if sum, err := digest(ctx, p.root, filepath.Join(staged, f.Path)); err != nil {
				return some, "", err
			} else if sum != f.SHA256 {
				return some, fmt.Sprintf("%q in the staging folder has other content than what was copied", f.Path), nil
			}
		}
	}
	return found, "", nil
}

// digest reads what is stored, not what is cached. It returns an error if path has another file or a changed one afterwards,
// because the sum would then be of something that is no longer there.
func digest(ctx context.Context, root *os.Root, path string) (sum [sha256.Size]byte, err error) {
	f, err := root.Open(path)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }() // it was only read
	before, err := f.Stat()
	if err != nil {
		return sum, err
	}
	if err := transfer.NoCache(f); err != nil {
		return sum, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, stoppable{ctx, f}); err != nil {
		return sum, err
	}
	after, err := root.Lstat(path)
	if err != nil {
		return sum, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return sum, errors.New("it changed while it was read")
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// wasChecked says whether the staging folder has a copy that was complete once. A move that failed after that can
// still have it, because Discard renames it before it removes anything.
func wasChecked(m moves.Move, job transfer.Job) bool {
	return staged(m, job) && m.At[moves.Verified] != 0 && exists(job.Checked())
}

// reads returns an error if the source no longer gives the content of a checked copy that is still staged. The check
// of the plan opens no file, so a disk that fails can pass it, and then the staged copy is the last good one.
func (r *run) reads(ctx context.Context, m moves.Move, job transfer.Job) error {
	files, err := moves.ReadFiles(r.cfg.DataDir, r.cfg.Path, m)
	if err != nil {
		return fmt.Errorf("an earlier copy of %q: %w", m.Source, err)
	}
	r.hook("reading")
	kept := fmt.Sprintf("the checked copy of %q from an earlier run stays in %q, because", m.Source, job.Checked())
	const unreadable = "%s %q can't be read now: %w. Nothing was changed there. The next run tries again"
	root, err := os.OpenRoot(m.Source)
	if err != nil {
		return fmt.Errorf(unreadable, kept, m.Source, err)
	}
	defer func() { _ = root.Close() }() // it was only read
	for _, f := range files {
		if f.Kind != moves.Regular {
			continue
		}
		path := filepath.Join(m.Source, f.Path)
		sum, err := digest(ctx, root, f.Path)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			return fmt.Errorf(unreadable, kept, path, err)
		case sum != f.SHA256:
			return fmt.Errorf("%s %q has other content than the copy that was checked. Nothing was changed there. Look at both. "+
				"To have the current content copied instead, delete the staging folder %q by hand and make a new plan with: diskmap plan --save. "+
				"Don't approve this plan again after that", kept, path, job.Staging())
		}
	}
	return nil
}

// stoppable stops with ctx in the middle of a file, because a large one takes minutes.
type stoppable struct {
	ctx context.Context
	io.Reader
}

func (s stoppable) Read(b []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.Reader.Read(b)
}

// changed is the error for an interrupted copy that is no longer what was recorded.
func changed(m moves.Move, job transfer.Job, why string) error {
	return fmt.Errorf("it was interrupted and can't be finished, because %s. Nothing was changed. %s", why, keep(m, job))
}

// unread is for an interrupted copy that couldn't be looked at, so nothing is known to be wrong with it.
func unread(m moves.Move, job transfer.Job, err error) error {
	return fmt.Errorf("it was interrupted, and what is left of it in %q or at %q can't be read now: %w. Nothing was changed. The next run tries again",
		job.Staging(), m.Destination, err)
}

// keep says nothing about the original, because it can be gone, and what is left of the copy the last one. It is
// the same if only the marker is left: without it, a replaced file with the recorded size and time would pass.
func keep(m moves.Move, job transfer.Job) string {
	return fmt.Sprintf("Keep %s, and make sure that an intact copy of every affected file exists before you remove anything. "+
		"Only then, to have it copied again, delete that staging folder by hand and make a new plan with: diskmap plan --save. "+
		"It says if something is still in the way at the target. Don't approve this plan again after that, "+
		"because without the staging folder it can take what is at the target for its copy", places(m, job))
}

// places names what there is of an interrupted copy.
func places(m moves.Move, job transfer.Job) string {
	if !exists(m.Destination) {
		return fmt.Sprintf("%q", job.Staging())
	}
	return fmt.Sprintf("both %q and what is at %q", job.Staging(), m.Destination)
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
