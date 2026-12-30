package plan

import (
	"fmt"
	"slices"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

// What to say about every plan, about one without entries, and before the path or the error of Save.
const (
	Note     = "Nothing was moved just now. diskmap apply can copy what is in a saved plan. The originals stay until you approve their removal too, so a copy alone frees no space."
	Nothing  = "Could be moved: nothing"
	Saved    = "Saved the plan to "
	NotSaved = "the plan was not saved: "
)

// What Candidate.Why is or starts with, except that WhyExcluded and WhyProtected are at its end. There are others.
const (
	WhyNoMirror       = "no mirror in the config covers it"
	WhySeveralMirrors = "the config mirrors it to several places: "
	WhySameVolume     = "it is already on the volume of "
	WhyTargetTaken    = "something is already at its target "
	WhyExcluded       = ", which the config excludes"
	WhyProtected      = ", which the config protects"
)

// What Destination.Problem is or starts with.
const (
	ProblemNotConnected = "it is not connected"
	ProblemUnchecked    = "it can't be checked: "
	ProblemNotMounted   = "only a plain folder is there, not a connected drive or share"
	ProblemUUIDUnknown  = "this system can't tell which drive it is, because it can't read the UUIDs of drives"
	ProblemNoUUID       = "it reports no UUID, so it can't be compared with volume_uuid"
	ProblemOtherVolume  = "another volume is connected there, with the UUID "
	ProblemSwapped      = "another volume was connected there during the check"
	ProblemNoSize       = "it doesn't report how much space it has"
)

// What Entry.Warnings can have. A saved plan has them too, and holds only while they are the same.
const (
	WarnHardLinked = "some files are hard links to each other, which not every drive can store"
	WarnLeftOut    = "links and special files directly in this folder are not included"
	WarnKeptBeside = "something that isn't known to be the same is already at " // and then the path
)

func keptBeside(at string) string { return WarnKeptBeside + at + ", so this is kept beside it" }

// The functions below return text that can hold names from the disk, so it isn't safe to print yet.

// All returns the entries to copy and then those of Seen, in the order of a saved plan and of a run.
func (p *Plan) All() []Entry { return slices.Concat(p.Entries, p.Seen) }

// Targets returns the destinations without those that only have entries of Seen, because nothing would be copied there.
func (p *Plan) Targets() (found []*Destination) {
	for _, d := range p.Destinations {
		if len(p.To(d)) > 0 || !slices.ContainsFunc(p.Seen, func(e Entry) bool { return e.DestinationName == d.Name }) {
			found = append(found, d)
		}
	}
	return found
}

// To returns the entries that would be copied to d.
func (p *Plan) To(d *Destination) (entries []Entry) {
	for _, e := range p.Entries {
		if e.DestinationName == d.Name {
			entries = append(entries, e)
		}
	}
	return entries
}

// Title names a destination and adds up what goes there.
func (p *Plan) Title(d *Destination) string {
	return fmt.Sprintf("To %s at %s: %s, needs %s", d.Name, d.Root, text.Count(int64(len(p.To(d))), "folder"), text.Size(d.Need))
}

// Status says how much space there is, or why the plan can't be saved.
func (d *Destination) Status() string {
	switch {
	case d.Problem != "":
		return fmt.Sprintf("Warning: %s. Not known: its free space, and whether something is already at a target. This plan can't be saved.", d.Problem)
	case d.Short:
		return fmt.Sprintf("Warning: not enough room. It has %s free, and %s must stay free. Destinations of the same total size are counted together. This plan can't be saved.", text.Size(d.Free), text.Size(Margin))
	}
	return fmt.Sprintf("It has %s free now.", text.Size(d.Free))
}

// Frees says what removing the originals of the entries that go to d would free.
func (p *Plan) Frees(d *Destination) string {
	return fmt.Sprintf("Removing the originals later would free about %s on the source.", text.Size(Allocated(p.To(d))))
}

// Needed adds up what the entries need at all destinations.
func (p *Plan) Needed() (total int64) {
	for _, d := range p.Destinations {
		total = sum(total, d.Need)
	}
	return total
}

// Total adds up all destinations. It is nil without entries.
func (p *Plan) Total() []string {
	if len(p.Entries) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Together: needs %s at the destinations, would free about %s on the source.", text.Size(p.Needed()), text.Size(Allocated(p.Entries))),
		text.Caveat}
}

// Allocated adds up entries. It can simply add, because entries never share an inode: one with a hard link outside it is
// refused, and so is one that overlaps another.
func Allocated(entries []Entry) (total int64) {
	for _, e := range entries {
		total = sum(total, e.Allocated)
	}
	return total
}

// SeenTitle is the title above Seen, or "" if there is nothing.
func (p *Plan) SeenTitle() string {
	if len(p.Seen) == 0 {
		return ""
	}
	return "Already at the destination, not verified: " + text.Count(int64(len(p.Seen)), "folder")
}

// SeenNote is what to say about Seen. It must not read as if an original could go.
func (p *Plan) SeenNote() string {
	what := "these folders"
	if len(p.Seen) == 1 {
		what = "this folder"
	}
	return "In a run of a saved plan, " + what + " will be read and recorded, not copied. This check did not compare the contents, so keep the originals. If diskmap made the copy itself, diskmap moves says whether it was verified."
}

// UndecidedTitle is the title above Undecided, or "" if there are none.
func (p *Plan) UndecidedTitle() string {
	if len(p.Undecided) == 0 {
		return ""
	}
	return "For you to decide: " + text.Count(int64(len(p.Undecided)), "folder")
}

// UnjudgedNote counts the folders that the report can't name. It is "" if there are none.
func (p *Plan) UnjudgedNote() string {
	if p.Unjudged == 0 {
		return ""
	}
	return "Undecided, because contents or usable file times are missing: " + text.Count(int64(p.Unjudged), "folder")
}

func (e Entry) row() report.Row {
	return report.Row{Section: report.Unused, Path: e.Source, FilesOnly: e.Kind == Files, IdleDays: e.IdleDays}
}

// Place is the source as people read it.
func (e Entry) Place(home string) string { return e.row().Place(home) }

// Line describes an entry, apart from its Target and Evidence.
func (e Entry) Line(home string) string { return line(e.row(), max(e.Logical, e.Allocated), home) }

// Target says where an entry would go.
func (e Entry) Target() string { return "to " + e.Destination }

// SeenAt says where an entry in Plan.Seen is, and what to know about it.
func (e Entry) SeenAt() []string {
	return append([]string{"at " + e.Destination + " on " + e.DestinationName + ", " + text.Count(e.Files, "file")}, e.warned()...)
}

// String says how much of the source is there.
func (c *Comparison) String() string {
	are := func(n int64) string {
		if n == 1 {
			return " is "
		}
		return " are "
	}
	differ := " differ"
	if c.Differing == 1 {
		differ = " differs"
	}
	said := "By size and time, " + humanize.Comma(c.There) + " of " + text.Count(c.Files(), "file") + are(c.There) + "already there, " +
		humanize.Comma(c.Differing) + differ + ", " + humanize.Comma(c.New) + are(c.New) + "new"
	if c.Links > 0 {
		said += ", " + text.Count(c.Links, "link") + " differ"
		if c.Links == 1 {
			said += "s"
		}
	}
	switch {
	case c.Others == 1:
		said += ", 1 link or folder is not there"
	case c.Others > 1:
		said += ", " + humanize.Comma(c.Others) + " links or folders are not there"
	}
	if c.Extra > 0 {
		said += ", " + text.Count(c.Extra, "other item") + are(c.Extra) + "only there"
	}
	return said
}

// Evidence says why an entry is in the plan, and what to know before it is moved.
func (e Entry) Evidence() []string {
	return append([]string{fmt.Sprintf("%s, %s allocated. %s", text.Count(e.Files, "file"), text.Size(e.Allocated), e.Reason)}, e.warned()...)
}

func (e Entry) warned() (lines []string) {
	for _, w := range e.Warnings {
		lines = append(lines, "Warning: "+w+".")
	}
	return lines
}

// Line describes a candidate, apart from its Reason.
func (c Candidate) Line(home string) string { return line(c.Row, c.Allocated, home) }

// Reason says why a candidate is not in the plan.
func (c Candidate) Reason() string { return "Not in the plan: " + c.Why + "." }

func line(row report.Row, size int64, home string) string {
	return fmt.Sprintf("%10s  %s  %s", text.Size(size), row.Age(), row.Place(home))
}
