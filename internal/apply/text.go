package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

// Untouched is only about the run that says it, because earlier runs can have removed originals, and so can anyone else.
const Untouched = "This run didn't change or delete any original."

// Line is a line for the user. It is safe to print.
type Line struct {
	Indent int
	Text   string
	Whole  bool // not to be wrapped, so that its paths can be copied
}

// NewRequest reads the plan at path as it is now. The text of its error is safe to print.
func NewRequest(ctx context.Context, path string, lastUsed report.LastUsed, volume func(root string) (mount.Volume, error)) (Request, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Request{}, err
	}
	file, err := plan.Read(ctx, path)
	if err != nil {
		return Request{}, Explain(ctx, "the check was stopped, and nothing was copied or removed", err)
	}
	return Request{File: file, Home: home, LastUsed: lastUsed, Volume: volume}, nil
}

// Earlier warns about the record of moves and lists what earlier runs left unfinished.
func (c Checked) Earlier(home string) []Line {
	return append(Warnings(c.Notes),
		ListMoves(home, "Interrupted. A run finishes these, or cleans up if the originals pass its check", c.Interrupted, nil)...)
}

// Approval returns the code that approves copying file, or "" if all of it was copied before. If there is one, the last
// line says when it changes. It is only for a Check of file that returned no error.
func (c Checked) Approval(file *plan.File) (lines []Line, code string) {
	if len(c.Before) == len(file.Entries()) {
		return []Line{{Text: "Everything in this plan was copied before."}, {Text: Untouched}}, ""
	}
	if c.Plan != nil {
		lines = []Line{{}, {Text: "The plan still holds. Approval code: " + file.Code}}
	} else {
		lines = []Line{{Text: "Approval code: " + file.Code}}
	}
	return append(lines, Line{Text: "The code changes when the file changes."}), file.Code
}

// Removals lists what RemovalCode covers, which doesn't depend on how the rest of the check went. If there is a code, the
// last line says when it changes. It looks up drives, which can take long. volume is nil for mount.Lookup.
func (c Checked) Removals(home string, volume func(root string) (mount.Volume, error)) []Line {
	if volume == nil {
		volume = mount.Lookup
	}
	volumes := map[string]mount.Volume{} // by root, because a drive that is gone can take long to answer
	away := func(m moves.Move) bool {
		if m.State == moves.Done {
			return false
		}
		v, known := volumes[m.Root]
		if !known {
			if found, err := volume(m.Root); err == nil {
				v = found
			}
			volumes[m.Root] = v
		}
		return !v.Mounted || v.UUID != m.VolumeUUID
	}
	list := slices.Clone(c.Removable)
	slices.Reverse(list) // the oldest first, as in the output of a run
	lines := ListCopied(home, "Recorded as copied. A removal deletes the originals that still match their copy", list, away)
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

// Lines says how a run ended that returned r and err. The error it returns says why it ended early, and is safe to print.
func (r Result) Lines(ctx context.Context, home string, err error) ([]Line, error) {
	lines := Warnings(r.Notes)
	if err != nil && len(r.Before)+len(r.Copied)+len(r.Left) == 0 {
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
	case err != nil:
		lines = append(lines, Line{Text: "Nothing was copied."})
	default:
		lines = append(lines, Line{Text: "Everything in this plan was copied before."})
	}
	if len(r.Left) > 0 {
		lines = append(lines, Line{Text: "Not copied:"})
		for _, e := range r.Left {
			lines = append(lines, Line{Indent: 2, Text: text.Clean(e.Place(home)), Whole: true})
		}
	}
	lines = append(lines, Line{Text: Untouched})
	if err != nil {
		err = Explain(ctx, "stopped before everything was copied", err)
	}
	return lines, err
}

// Copying says which entry is being copied, and where to.
func (p Progress) Copying(home string) []Line {
	return []Line{
		{Text: fmt.Sprintf("Copying %s, %s", text.Clean(p.Entry.Place(home)), text.Size(p.Entry.Logical)), Whole: true},
		{Indent: 2, Text: text.Clean(p.Entry.Target()), Whole: true},
	}
}

// Read says how much was read in a phase that reads.
func (p Progress) Read() string {
	done := "copied"
	switch p.Phase {
	case Reading:
		done = "read back"
	case Removing:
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
func ListCopied(home, title string, list []moves.Move, away func(moves.Move) bool) []Line {
	in := func(state moves.State) []moves.Move {
		return slices.DeleteFunc(slices.Clone(list), func(m moves.Move) bool { return m.State != state })
	}
	return slices.Concat(ListMoves(home, title, in(moves.Verified), away),
		ListMoves(home, "Removal of the originals was interrupted", in(moves.Removing), away),
		ListMoves(home, "Originals removed before", in(moves.Done), away))
}

// ListMoves lists moves. away is nil, or says whether to note that the drive with the copy isn't there.
func ListMoves(home, title string, list []moves.Move, away func(moves.Move) bool) []Line {
	if len(list) == 0 {
		return nil
	}
	lines := []Line{{Text: title + ":"}}
	for _, m := range list {
		lines = append(lines, MoveLines(home, m)...)
		if away != nil && away(m) {
			lines = append(lines, Line{Indent: 14, Text: "The drive with this copy isn't at its recorded place now. Without it, a removal leaves this entry as it is."})
		}
	}
	return append(lines, Line{})
}

// MoveLines says what was moved and where to.
func MoveLines(home string, m moves.Move) []Line {
	source := plan.Entry{Source: m.Source, Kind: m.Kind}.Place(home)
	return []Line{
		{Indent: 2, Text: fmt.Sprintf("%10s  %s", text.Size(m.Bytes), text.Clean(source)), Whole: true},
		{Indent: 14, Text: "to " + text.Clean(m.Destination), Whole: true},
	}
}
