package diff

import (
	"fmt"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// Note belongs in every comparison.
const Note = "Sizes are allocated space. This comparison only read the indexes and changed nothing."

// Sections are the selections to show, in this order.
var Sections = []Selection{Growth, Shrinkage, Empty, Unresolved}

// The functions below return text that can hold names from an index, so it isn't safe to print yet.

// About describes the scan of one side.
func About(s index.Summary) string {
	end := "at an unknown time"
	if !s.FinishedAt.IsZero() {
		end = s.FinishedAt.Format("2006-01-02 15:04")
	}
	return fmt.Sprintf("Scanned %s, source %s, %s in %s", end, s.Source, text.Count(s.Files, "file"), text.Count(s.Dirs, "folder"))
}

// NotCompared names the roots of only one side.
func (c *Comparison) NotCompared(home string) (lines []string) {
	for _, root := range c.OnlyOld {
		lines = append(lines, "Not compared, only in the old index: "+text.Short(home, root))
	}
	for _, root := range c.OnlyNew {
		lines = append(lines, "Not compared, only in the new index: "+text.Short(home, root))
	}
	return lines
}

// Line is the overall change of a root.
func (r Root) Line(home string) string {
	return fmt.Sprintf("%10s  %s before, %s now  %s", growth(r.Delta()), text.Size(r.Old), text.Size(r.New), text.Short(home, r.Path))
}

// Doubt says why the overall change can be wrong, or "".
func (c *Comparison) Doubt() string {
	if t := c.State(Unknown); t.Old == 0 && t.New == 0 {
		return ""
	}
	return "This includes the unknown folders below, so not all of it has to be real."
}

// States adds up the rows of each state.
func (c *Comparison) States() (lines []string) {
	for _, s := range []struct {
		name  string
		state State
	}{{"Added", Added}, {"Removed", Removed}, {"Changed", Changed}, {"Unknown", Unknown}} {
		what := "none"
		if t := c.State(s.state); t.Rows > 0 {
			what = text.Count(int64(t.Rows), "folder") + ", " + t.text(s.state == Unknown)
		}
		lines = append(lines, s.name+": "+what)
	}
	return lines
}

// Title is the title of a section, or "" if it has no rows.
func (c *Comparison) Title(s Selection) string {
	rows := c.Total(s, 0).Rows
	if rows == 0 {
		return ""
	}
	title := map[Selection]string{Growth: "Largest increases", Shrinkage: "Largest decreases",
		Empty: "Added or removed, without a size", Unresolved: "Unknown, because the scans don't say enough"}[s]
	return title + ": " + text.Count(int64(rows), "folder")
}

// More adds up the rows of a section after the first ones. It is empty if there are none.
func (c *Comparison) More(s Selection, shown int) string {
	rest := c.Total(s, shown)
	if rest.Rows == 0 {
		return ""
	}
	return "and " + humanize.Comma(int64(rest.Rows)) + " more, " + rest.text(s == Unresolved)
}

// Place is the path of a row as people read it.
func (r Row) Place(home string) string {
	path := text.Short(home, r.Path)
	if r.FilesOnly {
		path += " (only the files directly in it)"
	}
	return path
}

// Line describes a row, apart from its Evidence.
func (r Row) Line(home string) string {
	if r.State == Unknown {
		return fmt.Sprintf("%10s  %s", r.State, r.Place(home))
	}
	return fmt.Sprintf("%10s  %-7s  %s", growth(r.Delta()), r.State, r.Place(home))
}

// Evidence has the sizes of a row if they aren't in its Line, and why they can be wrong.
func (r Row) Evidence() (lines []string) {
	switch r.State {
	case Changed:
		lines = append(lines, text.Size(r.Old)+" before, "+text.Size(r.New)+" now.")
	case Unknown:
		lines = append(lines, sizes(r.Old, r.New)+".")
		if r.OldMissing != "" {
			lines = append(lines, "Old index: "+Reason(r.OldMissing)+".")
		}
		if r.NewMissing != "" {
			lines = append(lines, "New index: "+Reason(r.NewMissing)+".")
		}
	}
	if r.Incomplete {
		lines = append(lines, "Contents are missing, so the size is a minimum.")
	}
	return lines
}

// text gives both sizes if the difference between them means nothing.
func (t Total) text(unsure bool) string {
	if unsure {
		return sizes(t.Old, t.New)
	}
	return growth(t.Delta())
}

func sizes(before, after int64) string {
	return text.Size(before) + " in the old index and " + text.Size(after) + " in the new one"
}

func growth(n int64) string {
	switch {
	case n > 0:
		return "+" + text.Size(n)
	case n < 0:
		return "-" + text.Size(-n)
	}
	return text.Size(0)
}
