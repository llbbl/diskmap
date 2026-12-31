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

	// MemoryLimit refuses entries that can need more Go memory, before anything of them is written or deleted. It is 0
	// for none, and never stops what has begun.
	MemoryLimit config.Size

	probe func(transfer.Job) (transfer.Limits, error) // nil for transfer.Probe, which tests replace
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
	Before      []moves.Move // what earlier runs of the same file copied, also if the originals are Removing or Done, or were copied back
	Interrupted []moves.Move // what an earlier run of it left, and the next one cleans up or finishes
	Notes       []string     // what is wrong with the record of moves, and which staged copies stay
	RecordNotes int          // how many of Notes are about the record. They come first
	RemovalCode string       // approves removing the originals of Removable, empty if all of them are Done
	Removable   []moves.Move // all that RemovalCode covers, also what Before lacks because its drive isn't there

	memoryLimit config.Size // the one of the request
	finish      string      // for FinishCode
}

// Result says how far a run got.
type Result struct {
	Before  []moves.Move // as in Checked
	Copied  []plan.Entry // in this run
	Adopted []plan.Entry // in this run, so recorded without a copy
	Refused []Refusal
	Left    []plan.Entry // not copied or recorded, first the one that stopped the run
	Notes   []string     // which staged copies stay, and what Discard left at a target
	Limited []string     // what destinations of this run can't do, and what that means, one text for each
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
	limited []string
}

// volume is what is mounted at a destination.
type volume struct {
	dev, ino uint64 // of the root
	uuid     string
	total    uint64
	local    bool

	limits transfer.Limits // what the volume says itself, until it was tested. A local one is taken to have none
	tested bool
	broken error // from the test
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

var errNoUUIDs = errors.New("because it can't read the UUIDs of drives")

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
		return nil, fmt.Errorf("this system can't tell which drive is mounted at %q, %w", root, errNoUUIDs)
	}
	v := &volume{dev: dev, ino: ino, uuid: found.UUID, total: found.Total, local: found.Local}
	if !v.local {
		v.limits = transfer.Limits{NoExclusiveRename: found.NoRenameExcl, NoHardLinks: found.NoHardLinks}
	}
	return v, nil
}

// limits tests the destination of job, once in a run, because only a try shows for sure what a share can do. It
// writes there, so the config must not protect the staging folder.
func (r *run) limits(job transfer.Job) (transfer.Limits, error) {
	v := r.volumes[job.Root]
	if v == nil || v.dev != job.Dev || v.ino != job.Ino { // it was mounted again since the start
		now, err := r.mounted(job.Root)
		if err != nil {
			return transfer.Limits{}, err
		}
		v, r.volumes[job.Root] = now, now
	}
	if v.local || v.tested {
		return v.limits, v.broken
	}
	probe := r.probe
	if probe == nil {
		probe = transfer.Probe
	}
	v.tested = true
	if v.limits, v.broken = probe(job); v.broken == nil && v.limits != (transfer.Limits{}) {
		r.limited = append(r.limited, meaning(job.Root, v.limits))
	}
	return v.limits, v.broken
}

// fits returns an error if a destination with these limits can't take a copy of e. Hard links between empty files
// don't show here, but transfer.Copy finds them before it makes anything.
func fits(e plan.Entry, limits transfer.Limits) error {
	switch {
	case limits.NoExclusiveRename && e.Kind == plan.Files:
		return errors.New("the destination can't rename without the risk of replacing something, so there is no safe way to put single files in place there")
	case limits.NoHardLinks && e.Named > e.Logical:
		return errors.New("the destination has no hard links, and some files of this folder are hard links of each other")
	}
	return nil
}

// allFit returns an error if entries can't be copied, by what is known of their destinations so far.
func (r *run) allFit(entries []plan.Entry) error {
	var why plan.Refused
	for _, e := range entries {
		if v := r.volumes[r.cfg.Destinations[e.DestinationName].Root]; v != nil && !e.Adopt {
			if err := fits(e, v.limits); err != nil {
				why = append(why, e.Place(r.Home)+": "+err.Error())
			}
		}
	}
	if len(why) == 0 {
		return nil
	}
	return append(why, "Make a new plan without that. In the plan of the viewer, Space leaves an entry out")
}

// Copying, removing and copying back entries of 2,000 and of 20,000 files took up to 3,800 bytes for each file and 12 MB
// for the rest. These are rounded up from that.
const (
	memoryPerFile = 4 << 10
	memoryBase    = 16 << 20
)

const moreMemory = "Raise memory.limit in the config"

// tooMany returns an error if work on an entry with that many files can need more Go memory than limit.
func tooMany(files int64, limit config.Size) error {
	most := max(0, (int64(limit)-memoryBase)/memoryPerFile)
	if limit <= 0 || limit >= memoryBase && files <= most {
		return nil
	}
	are := "are"
	if files == 1 {
		are = "is"
	}
	return fmt.Errorf("%s at once %s too many for memory.limit in the config: %s allows %s", text.Count(files, "file"), are, text.Size(int64(limit)), text.Count(most, "file"))
}

// withinMemory returns an error if entries have too many files for the memory limit, apart from those in begun.
func (r *run) withinMemory(entries []plan.Entry, begun map[string]bool) error {
	var why plan.Refused
	for _, e := range entries {
		if err := tooMany(e.Files, r.MemoryLimit); err != nil && !begun[e.ID] {
			why = append(why, e.Place(r.Home)+": "+err.Error())
		}
	}
	if len(why) == 0 {
		return nil
	}
	return append(why, moreMemory+", or make a new plan without that. In the plan of the viewer, Space leaves an entry out")
}

// begun returns the IDs of the entries that an interrupted run left a staged copy of.
func (r *run) begun(gone []moves.Move) map[string]bool {
	ids := map[string]bool{}
	for _, m := range gone {
		if job, _ := r.job(m); staged(m, job) {
			ids[m.Entry] = true
		}
	}
	return ids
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
	res.Removable, res.memoryLimit = covered, req.MemoryLimit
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
		if m.ReturningAt != 0 { // as in cleanUp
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
		if res.Plan, err = r.check(ctx, rest, gone); err != nil {
			return res, err
		}
		if err = r.withinMemory(res.Plan.All(), r.begun(gone)); err != nil {
			res.Plan, gone = nil, nil // a run still finishes what has begun, so no staged copy stays
			// A copy that is all in place can still have its staging folder, which keeps it from a removal.
			uncleared := func(m moves.Move) bool { job, there := r.job(m); return there && !removing(m) && staged(m, job) }
			if len(res.Interrupted) > 0 || slices.ContainsFunc(res.Before, uncleared) {
				res.finish = req.File.Code
			}
		}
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
	if err := r.allFit(checked.Entries); err != nil {
		return nil, err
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
		res.Notes, res.Limited = r.notes, r.limited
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
	begun := r.begun(gone)
	tooLarge := r.withinMemory(res.Left, begun)
	if tooLarge != nil && len(begun) == 0 {
		return res, tooLarge
	}
	if tooLarge != nil { // a refused entry stays in the record as it is
		gone = slices.DeleteFunc(gone, func(m moves.Move) bool { return !begun[m.Entry] })
	}
	for len(gone) > 0 {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		m := gone[0]
		gone = gone[1:] // if this fails, the error says what is left
		job, _ := r.job(m)
		same := func(e plan.Entry) bool { return e.ID == m.Entry }
		// Copying again over a network can take hours, and the check has just read the originals.
		if job.Limits.NoExclusiveRename && m.State == moves.Verified && wasChecked(m, job) && slices.ContainsFunc(res.Left, same) {
			found, err := r.settle(ctx, m, job, true)
			if err == nil && found != all {
				err = incomplete(m)
			}
			if err != nil {
				return res, fmt.Errorf("an earlier copy of %q: %w", m.Source, err)
			}
			res.Before, res.Left = append(res.Before, m), slices.DeleteFunc(res.Left, same)
			continue
		}
		if err := r.giveUp(m, job); err != nil {
			return res, err
		}
	}
	todo := slices.Clone(res.Left)
	if tooLarge != nil { // only what has begun is finished, before the refusal of the rest
		todo = slices.DeleteFunc(todo, func(e plan.Entry) bool { return !begun[e.ID] })
		res.Left = slices.Concat(todo, slices.DeleteFunc(res.Left, func(e plan.Entry) bool { return begun[e.ID] }))
	}
	for _, e := range todo {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		copied, err := r.copy(ctx, e, res.Left)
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
	if tooLarge != nil {
		return res, tooLarge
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

// copy checks one entry, and copies or adopts it. left has all that the run still has to do, with e. Even with an error,
// copied is true if only the staging folder is left to remove.
func (r *run) copy(ctx context.Context, e plan.Entry, left []plan.Entry) (copied bool, err error) {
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
	job := r.jobOf(m, dev, ino)
	if job.Limits, err = r.limits(job); err != nil {
		return false, err
	}
	// All that is left, because an entry that is refused later would stop the run after hours of copying.
	if err := r.allFit(left); err != nil {
		return false, err
	}
	if m.ID, err = r.record.Begin(m); err != nil {
		return false, err
	}
	r.hook("begun")
	job.ID, job.Left, job.Progress = m.ID, r.left(m), r.reading(e, Copying)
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
