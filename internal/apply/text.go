package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/transfer"
)

// Untouched is only about the run that says it, because earlier runs can have removed originals, and so can anyone else.
const Untouched = "This run didn't change or delete any original."

// Adopted tells a move whose copy was there before from one that diskmap copied.
const Adopted = "Adopted: diskmap did not make this copy, but read and compared both sides."

// Line is a line for the user. It is safe to print.
type Line struct {
	Indent int
	Text   string
	Whole  bool // not to be wrapped, so that its paths can be copied
}

var errNoLastUse = errors.New("apply is not available on this system, because it has no last-use dates to plan from. Nothing was copied or removed")

// NewRequest reads the plan at path and the memory limit in the config as they are now, or refuses if lastUsed is nil.
// The text of its error is safe to print.
func NewRequest(ctx context.Context, path string, lastUsed report.LastUsed, volume func(root string) (mount.Volume, error)) (Request, error) {
	if lastUsed == nil {
		return Request{}, errNoLastUse
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Request{}, err
	}
	file, err := plan.Read(ctx, path)
	if err != nil {
		return Request{}, Explain(ctx, "the check was stopped, and nothing was copied or removed", err)
	}
	limit, err := config.MemoryLimit()
	if err != nil {
		limit = 1 // the check or the run fails on the same config, and says what that means for it
	}
	return Request{File: file, Home: home, LastUsed: lastUsed, Volume: volume, MemoryLimit: limit}, nil
}

// Earlier warns about the record of moves and lists what earlier runs left unfinished, and what is or was copied back,
// which Removals doesn't have. If there is a FinishCode, the last line has it.
func (c Checked) Earlier(home string) []Line {
	back := slices.DeleteFunc(slices.Clone(c.Before), func(m moves.Move) bool { return m.ReturningAt == 0 })
	lines := slices.Concat(Warnings(c.Notes),
		ListMoves(home, "Interrupted. A run finishes these, or cleans up if the originals pass its check", c.Interrupted, nil),
		ListMoves(home, "Copied back, or a copy back began. This plan doesn't copy these again, and removes nothing at their original place", back, nil))
	if c.finish != "" {
		lines = append(lines, Line{Text: "Under the memory limit, a run finishes only what was interrupted. What is too large for the limit isn't copied, nor is anything else that is new."},
			Line{Text: "Approval code: " + c.finish + ". If the limit is raised first, it approves copying the rest too."})
	}
	return lines
}

// FinishCode approves a run that only finishes what was interrupted, while the memory limit refuses the rest of the plan.
// It is empty if the plan holds, which then has its usual code.
func (c Checked) FinishCode() string { return c.finish }

// Approval returns the code that approves copying file, or "" if all of it was copied before. If there is one, the last
// line says when it changes. It is only for a Check of file that returned no error.
func (c Checked) Approval(file *plan.File) (lines []Line, code string) {
	if len(c.Before) == len(file.Entries()) {
		return []Line{{Text: everything(c.Before)}, {Text: Untouched}}, ""
	}
	if c.Plan != nil {
		lines = []Line{{}, {Text: "The plan still holds. Approval code: " + file.Code}}
	} else {
		lines = []Line{{Text: "Approval code: " + file.Code}}
	}
	return append(lines, Line{Text: "The code changes when the file changes."}), file.Code
}

// NoteHalfRemoved starts the note about a copy that isn't all there or can't be compared, although its originals can be gone.
const NoteHalfRemoved = "the removal of the originals in "

// DriveNotes returns a function that says why the copy of a move can't be reached, or "" if it can or its originals are
// already removed. It looks up each drive once, which can take long. volume is nil for mount.Lookup.
func DriveNotes(volume func(root string) (mount.Volume, error)) func(moves.Move) string {
	if volume == nil {
		volume = mount.Lookup
	}
	volumes := map[string]mount.Volume{} // by root, because a drive that is gone can take long to answer
	return func(m moves.Move) string {
		if m.State == moves.Done {
			return ""
		}
		v, known := volumes[m.Root]
		if !known {
			if found, err := volume(m.Root); err == nil {
				v = found
			}
			volumes[m.Root] = v
		}
		switch {
		case v.Mounted && v.UUIDUnknown:
			return "This system can't tell which drive is at the recorded place of this copy now. So a removal leaves this entry as it is."
		case !v.Mounted || v.UUID != m.VolumeUUID:
			return "The drive with this copy isn't at its recorded place now. Without it, a removal leaves this entry as it is."
		}
		return ""
	}
}

// MemoryNote says why a removal refuses m under the memory limit of the check, or "" if it doesn't.
func (c Checked) MemoryNote(m moves.Move) string {
	if err := tooLargeToRemove(m, c.memoryLimit); err != nil {
		return fmt.Sprintf("A removal leaves this entry as it is: %v.", err)
	}
	return ""
}

// Kept lists what a removal after a run would leave because of the memory limit, with the reason. That includes what is
// interrupted now, because the limit doesn't keep a run from finishing its copy.
func (c Checked) Kept(home string) (lines []Line) {
	listed := map[string]bool{}
	for _, m := range slices.Concat(c.Removable, c.Interrupted) {
		if m.State == moves.Copying || m.State == moves.Failed {
			m.State = moves.Verified
		}
		if note := c.MemoryNote(m); note != "" && !listed[m.Source] {
			listed[m.Source] = true
			lines = append(append(lines, MoveLines(home, m)...), Line{Indent: 14, Text: note})
		}
	}
	return lines
}

// Removals lists what RemovalCode covers, which doesn't depend on how the rest of the check went. If there is a code, the
// last line says when it changes. It looks up drives, which can take long. volume is nil for mount.Lookup.
func (c Checked) Removals(home string, volume func(root string) (mount.Volume, error)) []Line {
	list := slices.Clone(c.Removable)
	slices.Reverse(list) // the oldest first, as in the output of a run
	drive := DriveNotes(volume)
	note := func(m moves.Move) string { return strings.TrimSpace(drive(m) + " " + c.MemoryNote(m)) }
	lines := ListCopied(home, "Recorded as copied. A removal deletes the originals that still match their copy", list, note)
	if c.RemovalCode == "" {
		return lines
	}
	return append(lines,
		Line{Text: "For each entry, a removal reads all of the copy again first, and each original right before it deletes it. " +
			"That takes about as long as the copy did. What doesn't match stays."},
		Line{Text: "After removal the archive has the only copy. Local Time Machine snapshots can hold the space for about a day."},
		Line{},
		Line{Text: "Removal code: " + c.RemovalCode},
		Line{Text: "The code changes when another entry is copied."})
}

// meaning says what the limits of a destination mean for a copy.
func meaning(root string, limits transfer.Limits) string {
	says := fmt.Sprintf("The destination %q has limits.", root)
	if limits.NoExclusiveRename {
		says += " It can't rename without the risk of replacing something, so diskmap makes an empty folder at the target and puts the copy of a folder in its place. " +
			"Single files are not copied there."
	}
	if limits.NoHardLinks {
		says += " It has no hard links, so folders with files that are hard links of each other are not copied there."
	}
	return says
}

// Lines says how a run ended that returned r and err. The error it returns says why it ended early, and is safe to print.
func (r Result) Lines(ctx context.Context, home string, err error) ([]Line, error) {
	lines := Warnings(r.Notes)
	for _, limited := range r.Limited {
		lines = append(lines, Line{Text: text.Clean(limited)})
	}
	if err != nil && len(r.Before)+len(r.Copied)+len(r.Adopted)+len(r.Refused)+len(r.Left) == 0 {
		return lines, fmt.Errorf("nothing was copied: %w", Explain(ctx, "stopped", err))
	}
	lines = append(lines, ListCopied(home, "Copied before with this file", r.Before, nil)...)
	var size int64
	for _, e := range r.Copied {
		size += e.Logical
	}
	switch {
	case len(r.Copied) > 0:
		lines = append(lines, Line{Text: fmt.Sprintf("Copied and checked %s with %s.", text.Count(int64(len(r.Copied)), "folder"), text.Size(size))})
	case len(r.Adopted)+len(r.Refused) > 0:
	case err != nil:
		lines = append(lines, Line{Text: "Nothing was copied."})
	default:
		lines = append(lines, Line{Text: everything(r.Before)})
	}
	lines = append(lines, r.recorded(home)...)
	lines = append(lines, Line{Text: Untouched})
	if err != nil {
		err = Explain(ctx, "stopped before everything was copied", err)
	}
	return lines, err
}

// Lines says how a removal ended that returned r and err. The error it returns is safe to print, and there is one if any
// entry isn't finished, also if a part of it was removed.
func (r Removal) Lines(ctx context.Context, home string, err error) ([]Line, error) {
	if err != nil && len(r.Before)+len(r.Gone)+len(r.Left) == 0 {
		return nil, fmt.Errorf("nothing was removed: %w", Explain(ctx, "stopped", err))
	}
	switch left := len(r.Left); {
	case left > 0 && ctx.Err() != nil:
		err = fmt.Errorf("stopped before the removal was finished: %w", ctx.Err())
	case left > 0: // the lines have each reason
		err = fmt.Errorf("the removal isn't finished for %s", text.Count(int64(left), "folder"))
	case err != nil:
		err = Explain(ctx, "stopped", err)
	}
	lines := ListMoves(home, "Originals removed before", r.Before, nil)
	var files, bytes int64
	list := func(title string, all []Originals, left bool) {
		if len(all) == 0 {
			return
		}
		lines = append(lines, Line{Text: title + ":"})
		for _, o := range all {
			files, bytes = files+int64(o.Removed.Files), bytes+o.Removed.Bytes
			lines = append(lines, o.lines(home, left)...)
		}
		lines = append(lines, Line{})
	}
	list("Originals removed", r.Gone, false)
	list("Not finished", r.Left, true)
	if files == 0 {
		return append(lines, Line{Text: "This run removed no file."}), err
	}
	return append(lines, Line{Text: fmt.Sprintf("This run removed %s with %s.", text.Count(files, "file"), text.Size(bytes))}), err
}

// lines says what a run did with the originals of one move, and if some are left, why and what to do.
func (o Originals) lines(home string, left bool) []Line {
	lines := MoveLines(home, o.Move)
	add := func(text string, whole bool) { lines = append(lines, Line{Indent: 14, Text: text, Whole: whole}) }
	did := "This run removed no file of it."
	if o.Removed.Files > 0 {
		did = fmt.Sprintf("Removed %s with %s.", text.Count(int64(o.Removed.Files), "file"), text.Size(o.Removed.Bytes))
	}
	if o.Removed.Missing > 0 {
		did += fmt.Sprintf(" Already gone before: %s.", text.Count(int64(o.Removed.Missing), "file"))
	}
	add(did, false)
	stuck := errors.Is(o.Err, ErrNoneThere)
	if !left || stuck || o.Removed.Files > 0 { // or else all of it stays
		for _, path := range slices.Sorted(slices.Values(o.Removed.Stayed)) {
			why := "it isn't empty"
			if filepath.Base(path) == ".DS_Store" {
				why = "Finder probably changed it or its copy"
			}
			add("Stays, because "+why+": "+text.Clean(text.Short(home, filepath.Join(o.Move.Source, path))), true)
		}
	}
	if o.Err != nil {
		add("Reason: "+text.Clean(o.Err.Error()), true)
	} else if left {
		add("Reason: the run stopped before it.", false)
	}
	switch {
	case stuck:
		add("If its originals are on a drive that isn't connected, connect it and run the same command again. If not, nothing is "+
			"left to remove there, and no rerun can finish this entry. Nothing is lost as long as the copy is intact: all of it was "+
			"read and compared before the first original was removed.", false)
	case left && o.Begun:
		add("The removal of this entry has begun. Once the reason is dealt with, run the same command again. It goes on with what "+
			"is left, if anything.", false)
	}
	return lines
}

// Copying says which entry is being copied, and where to, or what is being compared to adopt it.
func (p Progress) Copying(home string) []Line {
	if p.Entry.Adopt {
		return []Line{
			{Text: fmt.Sprintf("Comparing %s, %s", text.Clean(p.Entry.Place(home)), text.Size(p.Entry.Logical)), Whole: true},
			{Indent: 2, Text: "with what is at " + text.Clean(p.Entry.Destination), Whole: true},
		}
	}
	return []Line{
		{Text: fmt.Sprintf("Copying %s, %s", text.Clean(p.Entry.Place(home)), text.Size(p.Entry.Logical)), Whole: true},
		{Indent: 2, Text: text.Clean(p.Entry.Target()), Whole: true},
	}
}

// Comparing says whose originals are being removed, and where their copy is.
func (p Progress) Comparing(home string) []Line {
	at := "copied " + p.Entry.Target()
	if p.Entry.Adopt {
		at = "recorded at " + p.Entry.Destination
	}
	return []Line{
		{Text: fmt.Sprintf("Comparing the originals and the copy of %s, %s", text.Clean(p.Entry.Place(home)), text.Size(p.Entry.Logical)), Whole: true},
		{Indent: 2, Text: text.Clean(at), Whole: true},
	}
}

// Read says how much was read in a phase that reads.
func (p Progress) Read() string {
	done := "copied"
	switch {
	case p.Entry.Adopt && p.Phase == Copying:
		done = "read at the source"
	case p.Entry.Adopt && p.Phase == Reading:
		done = "read at the destination"
	case p.Phase == Reading:
		done = "read back"
	case p.Phase == Removing:
		done = "read again while removing"
	}
	return fmt.Sprintf("%s of %s %s", text.Size(p.Bytes), text.Size(p.Entry.Logical), done)
}

// Explain says why a check or a run ended early. Its text is safe to print, with each reason of plan.Refused on its own line.
func Explain(ctx context.Context, stopped string, err error) error {
	var refused plan.Refused
	switch {
	case errors.As(err, &refused):
		var why strings.Builder
		for _, reason := range refused {
			why.WriteString("\n  " + text.Clean(reason))
		}
		return errors.New("the plan no longer holds:" + why.String())
	case ctx.Err() != nil && err.Error() == ctx.Err().Error():
		return fmt.Errorf("%s: %w", stopped, ctx.Err())
	case ctx.Err() != nil:
		return errors.New(stopped + ": " + text.Clean(err.Error()))
	}
	return errors.New(text.Clean(err.Error()))
}

// Warnings returns the notes of a check or a run.
func Warnings(notes []string) (lines []Line) {
	for _, note := range notes {
		lines = append(lines, Line{Text: "Warning: " + text.Clean(note), Whole: true})
	}
	return lines
}

// ListCopied lists moves by what became of their originals. title is for those that no removal has touched.
func ListCopied(home, title string, list []moves.Move, away func(moves.Move) string) []Line {
	in := func(state moves.State) []moves.Move {
		return slices.DeleteFunc(slices.Clone(list), func(m moves.Move) bool { return m.State != state })
	}
	return slices.Concat(ListMoves(home, title, in(moves.Verified), away),
		ListMoves(home, "Removal of the originals was interrupted", in(moves.Removing), away),
		ListMoves(home, "Originals removed before", in(moves.Done), away),
		ListMoves(home, "Copied back before", in(moves.Returned), nil))
}

// ListMoves lists moves. away is nil, or returns what to note if the drive with the copy can't be used, or "".
func ListMoves(home, title string, list []moves.Move, away func(moves.Move) string) []Line {
	if len(list) == 0 {
		return nil
	}
	lines := []Line{{Text: title + ":"}}
	for _, m := range list {
		lines = append(lines, MoveLines(home, m)...)
		if m.Returning() {
			lines = append(lines, Line{Indent: 14, Text: "A copy back to the original place began and isn't recorded as finished."})
		}
		if away == nil {
			continue
		}
		if note := away(m); note != "" {
			lines = append(lines, Line{Indent: 14, Text: note})
		}
	}
	return append(lines, Line{})
}

// MoveLines says what was moved and where to.
func MoveLines(home string, m moves.Move) []Line {
	source := plan.Entry{Source: m.Source, Kind: m.Kind}.Place(home)
	lines := []Line{
		{Indent: 2, Text: fmt.Sprintf("%10s  %s", text.Size(m.Bytes), text.Clean(source)), Whole: true},
		{Indent: 14, Text: "to " + text.Clean(m.Destination), Whole: true},
	}
	if m.Adopted {
		lines[1].Text = "at " + text.Clean(m.Destination)
		lines = append(lines, Line{Indent: 14, Text: Adopted})
	}
	return lines
}
