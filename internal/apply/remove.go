package apply

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// Originals is what Remove did with the originals of a move. Move is as it was before the run.
type Originals struct {
	Move    moves.Move
	Removed transfer.Removed
	Begun   bool  // the record has the move as Removing, or Done if it is in Gone
	Err     error // why they are in Left, nil if the run stopped before them
}

// ErrNoneThere is in Originals.Err if a rerun can only go on once the drive of the originals is mounted, and never if
// they are all removed.
var ErrNoneThere = errors.New("none of them is there now")

// Removal says how far the removal of the originals got.
type Removal struct {
	Before []moves.Move // earlier runs removed the originals of these
	Gone   []Originals  // removed in this run
	Left   []Originals  // not removed, or only the part that Removed has
}

// removal returns the moves whose copy with the plan file was complete once, and the code that approves removing
// their originals. It covers the recorded files, so it changes when another entry is copied. Once a copy back began,
// what is at the source isn't the originals anymore, so such a move is left out.
func removal(plan string, list []moves.Move) (copied []moves.Move, code string) {
	for _, m := range list {
		if m.Plan == plan && m.At[moves.Verified] != 0 && m.State != moves.Failed && m.ReturningAt == 0 {
			copied = append(copied, m)
		}
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "remove %s\n", plan)
	for _, m := range slices.SortedFunc(slices.Values(copied), func(a, b moves.Move) int { return cmp.Compare(a.ID, b.ID) }) {
		_, _ = fmt.Fprintf(h, "%s %x\n", m.ID, m.Manifest)
	}
	return copied, fmt.Sprintf("%x", h.Sum(nil))[:12]
}

func approved(plan string, list []moves.Move, code string) ([]moves.Move, error) {
	copied, want := removal(plan, list)
	if len(copied) == 0 && slices.ContainsFunc(list, func(m moves.Move) bool { return m.Plan == plan && m.ReturningAt != 0 }) {
		return nil, errors.New("what was copied with this file was copied back, or a copy back began, so nothing is removed at its original place")
	}
	if len(copied) == 0 {
		return nil, errors.New("nothing was copied with this file as it is now, so it has no originals to remove")
	}
	if code != want {
		return nil, errors.New("the code doesn't approve removing the originals of what is copied now")
	}
	return copied, nil
}

// Remove removes the originals of all entries that were copied with the plan file, if code is the RemovalCode of
// Check. It reads each copy and each original again first. Originals that don't pass stay, and the next entry
// follows, but a failure once the removal of an entry has begun stops the run. No rerun can finish a folder entry
// that was interrupted after its source folder went but before it was recorded as done, or a files-only entry
// that was interrupted after its last file, because nothing is left to show that the drive is mounted.
func Remove(ctx context.Context, req Request, code string) (res Removal, err error) {
	r, err := start(req)
	if err != nil {
		return res, err
	}
	// Opening the record can change it, so a wrong code must fail before that.
	list, err := moves.Read(r.cfg.DataDir, r.cfg.Path)
	if err != nil {
		return res, err
	}
	if _, err := approved(req.File.Hash, list.Moves, code); err != nil {
		return res, err
	}
	r.hook("approved")
	if r.record, err = moves.Open(r.cfg.DataDir, r.cfg.Path); err != nil {
		return res, err
	}
	defer func() {
		if failed := r.record.Close(); err == nil {
			err = failed
		}
	}()
	all, err := r.record.All()
	if err != nil {
		return res, err
	}
	copied, err := approved(req.File.Hash, all, code)
	if err != nil {
		return res, err
	}

	stop := false
	for _, m := range copied {
		if m.State == moves.Done {
			res.Before = append(res.Before, m)
			continue
		}
		o := Originals{Move: m, Begun: m.State == moves.Removing}
		if stop {
			res.Left = append(res.Left, o)
			continue
		}
		e := plan.Entry{ID: m.Entry, Source: m.Source, DestinationName: m.DestinationName, Destination: m.Destination, Kind: m.Kind,
			Files: m.Files, Logical: m.Bytes, Adopt: m.Adopted}
		r.report(e, Started, 0)
		var failed error
		if o.Removed, stop, failed = r.remove(ctx, m, r.reading(e, Removing), &o.Begun); failed == nil {
			res.Gone = append(res.Gone, o)
			r.report(e, Removed, e.Logical)
			continue
		}
		o.Err = failed
		stop = stop || ctx.Err() != nil
		res.Left = append(res.Left, o)
		if err == nil {
			err = failed
		} else {
			err = also(err, failed)
		}
	}
	return res, err
}

// remove removes the originals of one move, and sets begun once that is recorded. With an error, stop says whether
// the run must not go on.
func (r *run) remove(ctx context.Context, m moves.Move, progress func(back bool, n int), begun *bool) (got transfer.Removed, stop bool, err error) {
	cfg, err := r.reload()
	if err != nil {
		return got, true, err
	}
	stay := func(err error) error { return fmt.Errorf("the originals in %q stay: %w", m.Source, err) }
	if err := tooLargeToRemove(m, r.MemoryLimit); err != nil {
		return got, false, stay(err)
	}
	files, err := moves.ReadFiles(cfg.DataDir, cfg.Path, m)
	if err != nil {
		return got, false, stay(err)
	}
	if err := unprotected(cfg, m, files); err != nil {
		return got, false, stay(err)
	}
	v, err := r.mounted(m.Root)
	if err != nil {
		return got, false, stay(err)
	}
	if v.uuid != m.VolumeUUID {
		return got, false, stay(fmt.Errorf("their copy is on the volume with the UUID %q, but the one at %q has %q", m.VolumeUUID, m.Root, v.uuid))
	}
	job := r.jobOf(m, v.dev, v.ino)
	job.Progress = progress
	// A copy that Publish didn't finish can look complete without being flushed to its drive.
	if exists(job.Staging()) {
		return got, false, stay(fmt.Errorf("their copy was interrupted, and %q is left of it. Approve the plan again to finish the copy first", job.Staging()))
	}

	resumed := m.State == moves.Removing
	job.Removing = func() error {
		// Reading the copy can take hours.
		cfg, err := r.reload()
		if err != nil {
			stop = true
			return err
		}
		if err := unprotected(cfg, m, files); err != nil {
			return err
		}
		stop = true
		if resumed {
			_, err = r.record.All() // like Change, it fails if a file or lock of the record is gone
		} else {
			err = r.record.Change(m.ID, moves.Removing)
		}
		if err != nil {
			return err
		}
		*begun = true
		r.hook("removing")
		return nil
	}
	if got, err = transfer.Remove(ctx, job, files, resumed); err != nil {
		return got, stop, err
	}
	r.hook("cleared")
	// An empty mount folder looks the same, and the record can't tell which volume the originals were on.
	if resumed && got.Files == 0 && (m.Kind == plan.Files || got.Away) {
		return got, false, fmt.Errorf("an earlier run began to remove the originals in %q, and %w. "+
			"Either they are all removed, or their drive isn't mounted. The record keeps them as %s", m.Source, ErrNoneThere, m.State)
	}
	err = r.record.Change(m.ID, moves.Done)
	return got, err != nil, err
}

// tooLargeToRemove returns nil for a removal that has begun, because stopping there would leave it half done.
func tooLargeToRemove(m moves.Move, limit config.Size) error {
	if err := tooMany(m.Files, limit); err != nil && m.State == moves.Verified {
		return fmt.Errorf("%w. %s", err, moreMemory)
	}
	return nil
}

// halfway notes that the copy of an interrupted removal isn't all there, because it can be the only one by now. The
// error is only for ctx.
func (r *run) halfway(ctx context.Context, m moves.Move) error {
	if _, there := r.job(m); !there {
		return nil
	}
	var found extent
	files, err := moves.ReadFiles(r.cfg.DataDir, r.cfg.Path, m)
	if err == nil {
		found, err = look(ctx, m, moves.Each(files))
	}
	if ctx.Err() != nil || err == nil && found == all {
		return ctx.Err()
	}
	why := "isn't all as it was recorded"
	if err != nil {
		why = fmt.Sprintf("can't be compared now: %v", err)
	}
	r.notes = append(r.notes, fmt.Sprintf(NoteHalfRemoved+"%q was interrupted, and their copy in %q %s. "+
		"Some originals can be gone already, so keep what is left in both places", m.Source, m.Destination, why))
	return nil
}

// unprotected returns an error if the config protects an original.
func unprotected(cfg *config.Config, m moves.Move, files []moves.File) error {
	kept, err := plan.Covers(cfg.Protect.Paths, m.Source, m.Kind == plan.Folder)
	if m.Kind == plan.Files { // what else is in that folder stays
		for _, f := range files {
			if kept != "" || err != nil {
				break
			}
			kept, err = plan.Covers(cfg.Protect.Paths, filepath.Join(m.Source, f.Path), true)
		}
	}
	if kept == "" || err != nil {
		return err
	}
	return fmt.Errorf("the config protects %q", kept)
}
