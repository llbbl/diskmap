package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/transfer"
)

// errRefused is for a Back with Obstacles, which say why.
var errRefused = errors.New("this move can't be copied back now")

// CopyBack copies a move back to its original place if code is the one that CheckBack gave. It replaces nothing there and
// changes nothing in the archive. If it stops, the same call goes on or starts again. req.File isn't used.
func CopyBack(ctx context.Context, req Request, id, code string) (b Back, err error) {
	cfg, err := req.load()
	if err != nil {
		return b, err
	}
	cfg.Memory.Limit = req.MemoryLimit // CheckBack has no request
	if req.Volume == nil {
		req.Volume = mount.Lookup
	}
	// Opening the record can change it, so a wrong code must fail before that.
	list, err := moves.Read(cfg.DataDir, cfg.Path)
	if err != nil {
		return b, err
	}
	m, err := find(list, id)
	if err != nil {
		return b, err
	}
	wrong := fmt.Errorf("the code doesn't approve copying this back as it is now. To check it again, run: diskmap back %s", m.ID)
	if code != backCode(m, false) && code != backCode(m, true) {
		return b, wrong
	}
	req.hook("approved")
	r := &run{Request: req, cfg: cfg}
	if r.record, err = moves.Open(cfg.DataDir, cfg.Path); err != nil {
		return b, err
	}
	defer func() {
		if failed := r.record.Close(); err == nil {
			err = failed
		}
	}()

	root := filepath.Dir(m.Source)
	dev, ino, err := steady(root, func() (err error) {
		b, err = CheckBack(ctx, cfg, req.Volume, id)
		return err
	})
	switch {
	case len(b.Obstacles) > 0: // these say more than err
		return b, errRefused
	case err != nil:
		return b, err
	case b.Next == RunCopy && code != b.Code: // an unfinished one was approved before
		return b, wrong
	}
	m = b.Move
	defer func() { b.Notes = append(b.Notes, r.notes...) }()
	r.hook("rechecked")

	job := r.backJob(m, dev, ino)
	job.Only, job.Left = b.files, r.left(mirrored(m))
	defer func() { _ = unix.Rmdir(transfer.StagingIn(root)) }() // which fails if anything is in it
	if job.Limits, err = r.backLimits(job, b); err != nil {
		return b, fmt.Errorf("%q, the destination of this copy: %w", root, err)
	}
	if b.Next == RunCleanUp {
		return b, stays(job, transfer.Discard(job))
	}
	if err := r.record.BeginReturn(m.ID); err != nil {
		return b, err
	}
	r.hook("begun")
	size, named := sizes(b.files)
	e := plan.Entry{Source: m.Destination, Destination: m.Source, Kind: m.Kind, Files: m.Files, Logical: size, Named: named}
	if b.Next == RunCopy {
		r.report(e, Started, 0)
		job.Progress = r.reading(e, Copying)
		b.Lost, err = r.stageBack(ctx, m, job)
	} else {
		err = stillStaged(ctx, job)
	}
	if err != nil {
		return b, err
	}

	// The rest is quick, so ctx doesn't stop it.
	if err := transfer.Publish(job); err != nil {
		err = fmt.Errorf("%q, the destination of this copy: %w", m.Source, err)
		if b.Next == RunCopy { // only this has read the archive, so otherwise the staged files can be the last good ones
			if published, failed := partly(job); failed == nil && !published {
				return b, also(err, staysBack(job, transfer.Discard(job)))
			}
		}
		return b, fmt.Errorf("%w. Files can be there already, and the rest is in %q, so keep both. To finish it, run the same command again. "+
			"If that fails too, rename what is at the original place, and run it again to have everything copied again", err, job.Staging())
	}
	r.hook("published")
	if err := r.record.Change(m.ID, moves.Returned); err != nil {
		return b, fmt.Errorf("the files are back in %q, but that isn't recorded: %w. To finish it, run the same command again", m.Source, err)
	}
	b.Move.State = moves.Returned
	r.hook("returned")
	if b.Next == RunCopy {
		r.report(e, Copied, e.Logical)
	}
	if err := transfer.Discard(job); err != nil {
		return b, fmt.Errorf("%q was not removed: %w. To remove it, run the same command again", job.Staging(), err)
	}
	r.hook("discarded")
	return b, nil
}

// backLimits tests the volume of the original place, because only a try shows for sure what a share can do. This is done
// before the record has the copy back, because that can't be undone for a place that can't take it. CheckBack refuses a
// local volume with limits.
func (r *run) backLimits(job transfer.Job, b Back) (transfer.Limits, error) {
	if b.To.Local {
		return transfer.Limits{}, nil
	}
	probe := r.probe
	if probe == nil {
		probe = transfer.Probe
	}
	limits, err := probe(job)
	if err == nil && b.Next == RunCopy {
		size, named := sizes(b.files)
		err = fits(plan.Entry{Kind: job.Kind, Named: named, Logical: size}, limits)
	}
	return limits, err
}

// stageBack makes the staged copy, and returns what that couldn't keep. After an error, nothing of it is left.
func (r *run) stageBack(ctx context.Context, m moves.Move, job transfer.Job) ([]string, error) {
	if exists(job.Checked()) { // it can be the last good copy, so the archive has to be read first
		res, err := Audit(ctx, AuditRequest{DataDir: r.cfg.DataDir, Config: r.cfg.Path, Volume: r.Volume, Move: m.ID, Full: true})
		if err != nil {
			return nil, err
		}
		if a := res.Moves[0]; a.Away || a.NoList != nil || len(a.Missing)+len(a.Changed)+len(a.Elsewhere)+len(a.Unreadable) > 0 {
			return nil, fmt.Errorf("the archived copy in %q isn't as it was recorded, or can't be read, and an earlier copy back left files in %q. "+
				"Nothing was changed. Keep both, and compare them by hand", m.Destination, job.Checked())
		}
	}
	if exists(job.Staging()) {
		if err := transfer.Discard(job); err != nil {
			return nil, staysBack(job, err)
		}
	}
	r.hook("cleared")
	copied, err := transfer.Copy(ctx, job)
	if err != nil {
		err = fmt.Errorf("copy to %q, the destination here: %w", m.Source, err)
	}
	r.hook("copied")
	if err == nil {
		err = asRecorded(copied, job.Only)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, also(err, staysBack(job, transfer.Discard(job)))
	}
	r.hook("compared")
	return lost(copied), nil
}

// asRecorded compares what transfer leaves to its caller.
func asRecorded(copied, recorded []moves.File) error {
	byPath := make(map[string]moves.File, len(copied))
	for _, f := range copied {
		byPath[f.Path] = f
	}
	if len(copied) != len(recorded) || len(byPath) != len(recorded) {
		return errors.New("the copy has other files than the record")
	}
	for _, want := range recorded {
		got, there := byPath[want.Path]
		if !there || got.Kind != want.Kind || got.Target != want.Target || !finder(want) && (got.Size != want.Size || got.SHA256 != want.SHA256) {
			return fmt.Errorf("%q in the archived copy has other contents than when it was moved, so nothing was copied back", want.Path)
		}
	}
	return nil
}

// stillStaged reads the files that aren't at the original place yet again, because their size and time survive a change of
// their content.
func stillStaged(ctx context.Context, job transfer.Job) error {
	if !exists(job.Checked()) { // all of them are there
		return nil
	}
	root, err := os.OpenRoot(job.Checked())
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }() // it was only read
	for _, f := range job.Only {
		if f.Kind != moves.Regular || finder(f) || !exists(filepath.Join(job.Checked(), f.Path)) {
			continue
		}
		sum, err := digest(ctx, root, f.Path)
		if err == nil && sum != f.SHA256 {
			err = errors.New("it has other contents than the record")
		}
		if err != nil {
			return fmt.Errorf("%q in %q: %w. It isn't put in place, and nothing else was changed", f.Path, job.Checked(), err)
		}
	}
	return nil
}

// Outcome says what CopyBack did, without its notes. err is the one that it returned.
func (b Back) Outcome(err error) []Line {
	m := b.Move
	switch {
	case len(b.Obstacles) > 0:
		return append(b.refusals(), Line{}, Line{Text: "This run copied nothing back."})
	case m.State != moves.Returned || b.Next == RunCleanUp && err != nil:
		return nil
	case b.Next == RunCleanUp:
		return []Line{{Text: "Removed what was left of the staging folder. The files were copied back before."}}
	}
	lines := []Line{{Text: fmt.Sprintf("Copied back %s with %s:", text.Count(m.Files, "file"), text.Size(m.Bytes))}}
	if b.Next == RunFinish {
		lines[0].Text = "Finished the copy back that was interrupted:"
	}
	lines = append(lines, b.places()...)
	if len(b.Lost) > 0 {
		lines = append(lines, Line{Text: "The original place couldn't keep, for at least one item: " + text.Clean(strings.Join(b.Lost, ", ")), Whole: true})
	}
	return append(lines, Line{}, Line{Text: "The archived copy stays where it is. A new plan can offer this folder again. To keep it here, add it to [protect] in the config."})
}
