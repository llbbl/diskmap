// Package apply carries out an approved plan: it copies one entry after the other to its destination,
// checks the copy and records it. Only Remove deletes originals, after it has compared them with their copies.
package apply

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/transfer"
	"github.com/llbbl/diskmap/internal/walk"
)

// Request says what to apply. It has only the path of the config, because a run reads that again before each entry.
type Request struct {
	File     *plan.File
	config   string                                  // the config file, empty for the one that config.Load finds
	Home     string                                  // the user's home folder
	LastUsed report.LastUsed                         // nil if the system has no such dates
	Volume   func(root string) (mount.Volume, error) // nil for mount.Lookup
	Progress func(Progress)                          // nil for none. The copy waits for it
	step     func(string)                            // gets each step in tests, also those of transfer with their path
}

// Phase says what is being done with an entry.
type Phase int

const (
	Started Phase = iota // it is checked once more
	Copying
	Reading  // the copy is read back, also before a removal
	Copied   // it is at its target and recorded
	Removing // each original is read again right before it goes
	Removed  // this is recorded
)

// Progress is a snapshot of the entry that is being copied, or whose originals are being removed.
type Progress struct {
	Entry plan.Entry
	Phase Phase
	Bytes int64 // read in this phase, at most Entry.Logical, and less if a part was removed before
}

// Checked is what a run would do. Its moves and notes can hold text that isn't safe to print yet.
type Checked struct {
	Plan        *plan.Plan   // of the entries that are left to copy, nil if there are none
	Before      []moves.Move // what earlier runs of the same file copied, also if the originals are Removing or Done
	Interrupted []moves.Move // what an earlier run of it left, and the next one cleans up or finishes
	Notes       []string     // what is wrong with the record of moves, and which staged copies stay
	RecordNotes int          // how many of Notes are about the record. They come first
	RemovalCode string       // approves removing the originals of Removable, empty if all of them are Done
	Removable   []moves.Move // all that RemovalCode covers, also what Before lacks because its drive isn't there
}

// Result says how far a run got.
type Result struct {
	Before  []moves.Move // as in Checked
	Copied  []plan.Entry // in this run
	Adopted []plan.Entry // in this run, so recorded without a copy
	Refused []Refusal
	Left    []plan.Entry // not copied or recorded, first the one that stopped the run
	Notes   []string     // which staged copies stay
}

func (r Request) hook(step string) {
	if r.step != nil {
		r.step(step)
	}
}

func (r Request) load() (*config.Config, error) {
	if r.config == "" {
		return config.Load()
	}
	return config.LoadFile(r.config)
}

// run is what Check and Run have in common.
type run struct {
	Request
	cfg     *config.Config
	record  *moves.Record      // nil in Check
	volumes map[string]*volume // by root, nil if none can be used there
	notes   []string
}

// volume is what is mounted at a destination.
type volume struct {
	dev, ino uint64 // of the root
	uuid     string
	total    uint64
}

func start(req Request) (*run, error) {
	cfg, err := req.load()
	if err != nil {
		return nil, err
	}
	if req.Volume == nil {
		req.Volume = mount.Lookup
	}
	r := &run{Request: req, cfg: cfg, volumes: map[string]*volume{}}
	for _, e := range req.File.Entries() {
		root := cfg.Destinations[e.DestinationName].Root
		if _, known := r.volumes[root]; known || root == "" {
			continue
		}
		// Without the drive, earlier moves to it stay as they are, and the check of the plan says why.
		r.volumes[root], _ = r.mounted(root)
	}
	return r, nil
}

func (r *run) mounted(root string) (*volume, error) {
	var found mount.Volume
	dev, ino, err := steady(root, func() (err error) {
		found, err = r.Volume(root)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !found.Mounted {
		return nil, fmt.Errorf("no drive is mounted at %q", root)
	}
	if found.UUIDUnknown {
		return nil, fmt.Errorf("this system can't tell which drive is mounted at %q, because it can't read the UUIDs of drives", root)
	}
	return &volume{dev, ino, found.UUID, found.Total}, nil
}

// reload reads the config again, because it can change during a run.
func (r *run) reload() (*config.Config, error) {
	cfg, err := r.load()
	if err == nil && cfg.DataDir != r.cfg.DataDir {
		err = errors.New("data_dir in the config changed during the run, but the record of moves is still in the old one")
	}
	return cfg, err
}

// steady returns what identifies root, if that is the same before and after do.
func steady(root string, do func() error) (dev, ino uint64, err error) {
	var before, after unix.Stat_t
	stat := func(st *unix.Stat_t) error { return walk.Retry(func() error { return unix.Lstat(root, st) }) }
	missing := stat(&before)
	if err := do(); err != nil {
		return 0, 0, err // it can say more than that root is missing
	}
	if err := errors.Join(missing, stat(&after)); err != nil {
		return 0, 0, fmt.Errorf("the destination %q: %w", root, err)
	}
	if before.Dev != after.Dev || before.Ino != after.Ino {
		return 0, 0, fmt.Errorf("another folder or drive came to %q during the check", root)
	}
	return uint64(after.Dev), after.Ino, nil
}

func (r *run) planRequest(cfg *config.Config) plan.Request {
	return plan.Request{Home: r.Home, Config: cfg, LastUsed: r.LastUsed, Volume: r.Volume}
}

// stagingKept returns an error if copies to a destination would first be made in a protected folder.
func stagingKept(cfg *config.Config, root string) error {
	kept, err := plan.Covers(cfg.Protect.Paths, transfer.StagingIn(root), false)
	if kept == "" || err != nil {
		return err
	}
	return fmt.Errorf("copies are made in %q first, and that is in %q, which the config protects", transfer.StagingIn(root), kept)
}

// Check says what Run would do, without creating or changing anything.
func Check(ctx context.Context, req Request) (res Checked, err error) {
	r, err := start(req)
	if err != nil {
		return res, err
	}
	left := map[string]bool{}
	for _, e := range req.File.Entries() {
		left[e.ID] = true
	}
	list, err := moves.Read(r.cfg.DataDir, r.cfg.Path)
	if err != nil {
		return res, err
	}
	covered, code := removal(req.File.Hash, list.Moves)
	res.Removable = covered
	if slices.ContainsFunc(covered, func(m moves.Move) bool { return m.State != moves.Done }) {
		res.RemovalCode = code
	}
	var gone []moves.Move
	defer func() {
		if err != nil {
			r.stay(ctx, gone...)
		}
		res.Notes, res.RecordNotes = append(list.Notes, r.notes...), len(list.Notes)
	}()
	for _, m := range slices.Backward(list.Moves) { // the oldest first, as in cleanUp
		if m.Plan == req.File.Hash && removing(m) {
			res.Before = append(res.Before, m)
			delete(left, m.Entry)
			if m.State == moves.Removing {
				if err := r.halfway(ctx, m); err != nil {
					return res, err
				}
			}
			continue
		}
		job, ok := r.job(m)
		if !ok {
			continue
		}
		found, err := r.preview(ctx, m, job)
		if m.Plan != req.File.Hash {
			if err != nil || found == none {
				r.skipped(ctx, m, job, err)
			}
			continue
		}
		if err != nil {
			return res, fmt.Errorf("an earlier copy of %q: %w", m.Source, err)
		}
		switch found {
		case all:
			res.Before = append(res.Before, m)
		case some:
			res.Interrupted = append(res.Interrupted, m)
		case none:
			gone = append(gone, m)
			continue
		}
		delete(left, m.Entry) // the check of the plan would refuse it, because its target is taken
	}
	rest := req.File.Without(func(e plan.Entry) bool { return !left[e.ID] })
	gone = r.covered(ctx, gone, rest)
	for _, m := range gone {
		if job, _ := r.job(m); staged(m, job) {
			res.Interrupted = append(res.Interrupted, m)
		}
	}
	if len(left) > 0 {
		res.Plan, err = r.check(ctx, rest, gone)
	}
	return res, err
}

// check counts what the staged copies in gone take as free, or else a full drive would keep them forever.
func (r *run) check(ctx context.Context, left *plan.File, gone []moves.Move) (*plan.Plan, error) {
	req := r.planRequest(r.cfg)
	req.Freed = map[uint64]int64{}
	for _, m := range gone {
		if job, _ := r.job(m); staged(m, job) {
			req.Freed[r.volumes[m.Root].total] += taken(ctx, job.Staging())
		}
	}
	checked, err := left.Check(ctx, req)
	if err != nil {
		return nil, err
	}
	// Each copy checks this again, but nothing should be copied first if a later entry can't be.
	for _, d := range checked.Targets() {
		if err := stagingKept(r.cfg, d.Root); err != nil {
			return nil, err
		}
	}
	// All of them before the run gives up the first, so that it doesn't lose one and then stop at another.
	read := false
	for _, m := range gone {
		if job, _ := r.job(m); wasChecked(m, job) {
			if err := r.reads(ctx, m, job); err != nil {
				return nil, err
			}
			read = true
		}
	}
	// The reading can take long, and a new link can have led it to the staged copy itself.
	if read {
		return left.Check(ctx, req)
	}
	return checked, nil
}

// Run copies the entries of the plan if code approves its file, and then adopts those that are at their target already.
// It stops at the first failure, except that an entry it refuses to adopt doesn't keep it from the next. If ctx is
// cancelled, it stops during a copy or before the next one.
func Run(ctx context.Context, req Request, code string) (res Result, err error) {
	if code != req.File.Code {
		return res, errors.New("the code doesn't approve this file as it is now")
	}
	r, err := start(req)
	if err != nil {
		return res, err
	}
	if r.record, err = moves.Open(r.cfg.DataDir, r.cfg.Path); err != nil {
		return res, err
	}
	defer func() {
		if failed := r.record.Close(); err == nil {
			err = failed
		}
	}()

	var gone []moves.Move
	defer func() {
		if err != nil {
			r.stay(ctx, gone...)
		}
		res.Notes = r.notes
	}()
	res.Before, gone, err = r.cleanUp(ctx)
	if err != nil {
		return res, err
	}
	before := map[string]bool{}
	for _, m := range res.Before {
		before[m.Entry] = true
	}
	left := req.File.Without(func(e plan.Entry) bool { return before[e.ID] })
	gone = r.covered(ctx, gone, left)
	if res.Left = left.Entries(); len(res.Left) == 0 {
		return res, nil
	}
	checked, err := r.check(ctx, left, gone)
	if err != nil {
		return res, err
	}
	res.Left = checked.All()
	for len(gone) > 0 {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		m := gone[0]
		gone = gone[1:] // if this fails, the error says what is left
		job, _ := r.job(m)
		if err := r.giveUp(m, job); err != nil {
			return res, err
		}
	}
	for _, e := range checked.All() {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		copied, err := r.copy(ctx, e)
		if why, ok := errors.AsType[refused](err); ok && ctx.Err() == nil {
			res.Refused, res.Left = append(res.Refused, Refusal{e, why.error}), res.Left[1:]
			continue
		}
		if copied {
			res.Left = res.Left[1:]
			if e.Adopt {
				res.Adopted = append(res.Adopted, e)
			} else {
				res.Copied = append(res.Copied, e)
			}
			r.report(e, Copied, e.Logical)
		}
		if err != nil {
			return res, err
		}
	}
	if n := len(res.Refused); n > 0 {
		return res, fmt.Errorf("%s could not be recorded as a copy", text.Count(int64(n), "folder"))
	}
	return res, nil
}

func (r *run) report(e plan.Entry, phase Phase, bytes int64) {
	if r.Progress != nil {
		r.Progress(Progress{e, phase, bytes})
	}
}

// reading returns a transfer.Job.Progress that adds up what is read of e. first is the phase in which that is an
// original.
func (r *run) reading(e plan.Entry, first Phase) func(back bool, n int) {
	var originals, copies int64
	return func(back bool, n int) {
		if back {
			copies += int64(n)
			r.report(e, Reading, copies)
		} else {
			originals += int64(n)
			r.report(e, first, originals)
		}
	}
}

// copy checks one entry, and copies or adopts it. Even with an error, copied is true if only the staging folder is left
// to remove.
func (r *run) copy(ctx context.Context, e plan.Entry) (copied bool, err error) {
	r.report(e, Started, 0)
	cfg, err := r.reload()
	if err != nil {
		return false, err
	}
	var now *plan.Plan
	dev, ino, err := steady(cfg.Destinations[e.DestinationName].Root, func() (err error) {
		now, err = r.File.CheckEntry(ctx, r.planRequest(cfg), e)
		return err
	})
	if err != nil && e.Adopt {
		return false, refused{err}
	} else if err != nil {
		return false, err
	}
	r.hook("rechecked")
	e = now.All()[0]
	d := now.Destinations[0]
	if err := stagingKept(cfg, d.Root); err != nil && !e.Adopt {
		return false, err
	}

	m := moves.Move{Plan: r.File.Hash, Entry: e.ID, Source: e.Source, DestinationName: d.Name, Root: d.Root, Destination: e.Destination,
		VolumeUUID: d.VolumeUUID, Kind: e.Kind, Files: e.Files, Bytes: e.Named, Adopted: e.Adopt}
	if e.Adopt {
		return r.adopt(ctx, e, m, dev, ino)
	}
	if m.ID, err = r.record.Begin(m); err != nil {
		return false, err
	}
	r.hook("begun")
	job := r.jobOf(m, dev, ino)
	job.Progress = r.reading(e, Copying)
	files, err := transfer.Copy(ctx, job)
	r.hook("copied")
	if err == nil && contents(files) != e.Contents {
		err = fmt.Errorf("%q changed after the check, so the copy isn't what was approved", e.Source)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return false, also(err, r.giveUp(m, job))
	}
	if err := r.record.Verify(m.ID, files); err != nil {
		return false, fmt.Errorf("%w. The copy stays in %q until the next run", err, job.Staging())
	}
	m.State = moves.Verified
	r.hook("verified")

	// The rest is quick, so ctx doesn't stop it.
	if err := transfer.Publish(job); err != nil {
		r.hook("not published")
		return false, r.unpublished(m, job, files, err)
	}
	r.hook("published")
	if err := transfer.Discard(job); err != nil {
		return true, fmt.Errorf("the copy is complete, but %q was not removed: %w", job.Staging(), err)
	}
	r.hook("discarded")
	return true, nil
}

// also adds a second error to err, if there is one, on the same line.
func also(err, second error) error {
	if second == nil {
		return err
	}
	return fmt.Errorf("%w; %w", err, second)
}

var kinds = map[moves.FileKind]uint32{moves.Regular: unix.S_IFREG, moves.Folder: unix.S_IFDIR, moves.Link: unix.S_IFLNK}

// contents is what Entry.Contents would be for the files that were copied.
func contents(files []moves.File) string {
	var c plan.Contents
	for _, f := range files {
		if f.Path != "." {
			c.Add(f.Path, kinds[f.Kind], f.Size, unix.NsecToTimespec(f.Mtime))
		}
	}
	return c.Sum()
}

func (r Request) jobOf(m moves.Move, dev, ino uint64) transfer.Job {
	job := transfer.Job{ID: m.ID, Source: m.Source, Kind: m.Kind, Root: m.Root, Dev: dev, Ino: ino, Target: m.Destination}
	if r.step != nil {
		job.Hook = func(step, path string) { r.step(step + " " + path) }
	}
	return job
}
