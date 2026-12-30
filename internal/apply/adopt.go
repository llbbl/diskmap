package apply

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/transfer"
)

// Refusal is an entry whose files at the destination were not recorded as a copy, and why. Nothing was changed.
type Refusal struct {
	Entry plan.Entry
	Err   error
}

// refused is the error for a Refusal, so for one that is no reason to stop the run.
type refused struct{ error }

func (r refused) Unwrap() error { return r.error }

// adopt compares what is at the target of m with the source, and records it as a verified copy. It never writes to
// either, so the record only has a move of this kind once nothing is left to do but that.
func (r *run) adopt(ctx context.Context, e plan.Entry, m moves.Move, dev, ino uint64) (bool, error) {
	job := r.jobOf(m, dev, ino)
	job.Progress = r.reading(e, Copying)
	files, err := transfer.Adopt(ctx, job)
	r.hook("compared")
	if err == nil && contents(files) != e.Contents {
		err = fmt.Errorf("%q changed after the check, so it isn't what was approved", e.Source)
	}
	if err == nil {
		// The next drive at a root can have the same device and inode.
		var now *volume
		if now, err = r.mounted(m.Root); err == nil && (now.dev != dev || now.ino != ino || now.uuid != m.VolumeUUID) {
			err = fmt.Errorf("another folder or drive came to %q meanwhile", m.Root)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return false, refused{err}
	}
	if m.ID, err = r.record.Begin(m); err != nil {
		return false, err
	}
	r.hook("begun")
	if err := r.record.Verify(m.ID, files); err != nil {
		return false, err
	}
	r.hook("verified")
	return true, nil
}

// Unrecorded returns the plan without the entries to adopt that the record has as a verified copy at the same place, and
// without those that would only repeat, beside it, a recorded copy that is still whole. A copy that went back, or began
// to, doesn't count, so its folder can be moved again, but not while its staging folder shows that it isn't finished. The
// plan notes what was left out and what can't be read of the record, which is no reason to have no plan.
func Unrecorded(ctx context.Context, made *plan.Plan, cfg *config.Config) *plan.Plan {
	if len(made.All()) == 0 {
		return made
	}
	const unknown = "Some of these may be recorded already, because %v."
	list, err := moves.Read(cfg.DataDir, cfg.Path)
	if err != nil {
		if len(made.Seen) > 0 || slices.ContainsFunc(made.Entries, isBeside) {
			made.RecordNote = fmt.Sprintf(unknown, err)
		}
		return made
	}
	known := map[string]*plan.Destination{}
	for _, d := range made.Destinations {
		known[d.Name] = d
	}
	var notes, repeated, unfinished []string
	rest := made.Without(func(e plan.Entry) bool {
		// The staging folder goes last. Without it nothing is left to finish, and the mark in the record stays for good.
		if i := slices.IndexFunc(list.Moves, func(m moves.Move) bool { return m.Returning() && overlap(e, m) && exists(backStaging(m)) }); i >= 0 {
			unfinished = append(unfinished, fmt.Sprintf("Left out, because a copy back there isn't finished. Finish it first with diskmap back %s: %s.", list.Moves[i].ID, e.Source))
			return true
		}
		d := known[e.DestinationName]
		recorded := slices.ContainsFunc(list.Moves, func(m moves.Move) bool {
			if m.At[moves.Verified] == 0 || m.State == moves.Failed || m.ReturningAt != 0 ||
				m.Source != e.Source || m.Kind != e.Kind || m.VolumeUUID != d.VolumeUUID {
				return false
			}
			if e.Adopt {
				return m.Destination == e.Destination
			}
			if !isBeside(e) || m.Root != d.Root {
				return false
			}
			files, err := moves.ReadFiles(cfg.DataDir, cfg.Path, m)
			if err != nil {
				notes = append(notes, fmt.Sprintf(unknown, err))
				return false
			}
			if contents(files) != e.Contents {
				return false
			}
			// A share without a UUID can be another one, and something else can have the name by now.
			there, err := look(ctx, m, moves.Each(files))
			return err == nil && there == all
		})
		if recorded && isBeside(e) {
			repeated = append(repeated, e.Source)
		}
		return recorded
	})
	if len(rest.All()) == len(made.All()) {
		rest = made
	}
	if n := len(made.All()) - len(rest.All()) - len(unfinished); n > 0 {
		notes = append(notes, "Left out, because the record of moves already has a verified copy there: "+text.Count(int64(n), "folder")+".")
	}
	if len(repeated) > 0 {
		notes = append(notes, "Not copied again under keep-both: "+strings.Join(repeated, ", ")+".")
	}
	rest.RecordNote = strings.Join(append(notes, unfinished...), " ")
	return rest
}

// overlap says whether some path can belong to the source of e and to the original place of m.
func overlap(e plan.Entry, m moves.Move) bool {
	over, under := inside(m.Source, e.Source), inside(e.Source, m.Source)
	return over && under || over && e.Kind == plan.Folder || under && m.Kind == plan.Folder
}

// inside says whether path is dir or below it, also if only case or Unicode form differs.
func inside(path, dir string) bool {
	at, above := plan.Keys(path), plan.Keys(dir)
	return len(at) >= len(above) && slices.Equal(at[:len(above)], above)
}

func isBeside(e plan.Entry) bool {
	return slices.ContainsFunc(e.Warnings, func(w string) bool { return strings.HasPrefix(w, plan.WarnKeptBeside) })
}

// staged reports whether a move has a staging folder. An adopted one never does, so nothing with its ID there is
// looked at, finished or removed.
func staged(m moves.Move, job transfer.Job) bool { return !m.Adopted && exists(job.Staging()) }

// reason is the text of a Refusal on one line.
func (r Refusal) reason() string {
	if all, ok := errors.AsType[plan.Refused](r.Err); ok {
		return text.Clean(strings.Join(all, ". "))
	}
	return text.Clean(r.Err.Error())
}

// recorded says what became of the entries that weren't to be copied, and lists all that the run didn't get to.
func (r Result) recorded(home string) (lines []Line) {
	list := func(title string, entries []plan.Entry) {
		if len(entries) > 0 {
			lines = append(lines, Line{Text: title + ":"})
		}
		for _, e := range entries {
			lines = append(lines, Line{Indent: 2, Text: text.Clean(e.Place(home)), Whole: true})
		}
	}
	if len(r.Adopted) > 0 {
		var size int64
		for _, e := range r.Adopted {
			size += e.Logical
		}
		lines = append(lines, Line{Text: fmt.Sprintf("Read and recorded %s with %s, not copied. Both sides have the same contents.",
			text.Count(int64(len(r.Adopted)), "folder"), text.Size(size))})
	}
	if len(r.Refused) > 0 {
		lines = append(lines, Line{Text: "Not recorded, and diskmap changed nothing on either side:"})
	}
	for _, f := range r.Refused {
		lines = append(lines, Line{Indent: 2, Text: text.Clean(f.Entry.Place(home)), Whole: true}, Line{Indent: 14, Text: "Reason: " + f.reason(), Whole: true})
	}
	first := slices.IndexFunc(r.Left, func(e plan.Entry) bool { return e.Adopt }) // they come last
	if first < 0 {
		first = len(r.Left)
	}
	list("Not copied", r.Left[:first])
	list("Not recorded", r.Left[first:])
	return lines
}

func everything(before []moves.Move) string {
	if slices.ContainsFunc(before, func(m moves.Move) bool { return m.Adopted }) {
		return "Everything in this plan was copied or recorded before."
	}
	return "Everything in this plan was copied before."
}

// Work says what a run would do, for a sentence that starts with "To" or "Press y to".
func (c Checked) Work() string {
	const recording = "read and record what is already there"
	switch {
	case c.Plan == nil || len(c.Plan.Seen) == 0:
		return "copy the entries"
	case len(c.Plan.Entries) == 0:
		return recording
	}
	return "copy the entries, and to " + recording
}
