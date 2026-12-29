package report

import (
	"fmt"
	"maps"
	"slices"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// RulesNote belongs next to the command that classifies the index, if RulesChanged is set.
const RulesNote = "The [rules] in the config are different now. This report uses those stored in the index. To apply the new ones, run:"

// SizeNote belongs in every report.
const SizeNote = "Sizes are allocated space, not a promise of what would be freed. " + linksNote

const linksNote = "A file with hard links in " +
	"several rows is in the size of each, but only once in the total of a section. This report changed nothing."

// FilesNote belongs next to LargeFiles instead.
const FilesNote = "Sizes are allocated space, not a promise of what would be freed. A file with several hard links is " +
	"listed once. This report changed nothing."

// BelowHomeNote belongs next to Unused and LargeFiles, if BelowHome is set.
const BelowHomeNote = "The scan started below your home folder, so these could belong to a project above the scanned folder."

// About says what the ages in the report refer to.
func (r *Report) About() string {
	if end := r.Summary.FinishedAt; r.AsOf.Equal(end) {
		return "Scanned " + end.Format("2006-01-02 15:04") + ". Ages are counted up to then."
	}
	return "The end of the scan is unknown or in the future. Ages are counted up to " + r.AsOf.Format("2006-01-02 15:04") + "."
}

// Text returns the title of a section and what to say above and below its rows. It can hold
// text from the index. For Unused and LargeFiles, Page comes first, because it leaves out rows.
// What removing the rows would free is only there after Estimate.
func (r *Report) Text(s Section) (title string, above, below []string) {
	if e := r.frees[s]; e != nil {
		what := "all of it"
		if slices.ContainsFunc(r.rows[s], func(row *Row) bool { return row.Protected != "" }) {
			what = "what is eligible"
		}
		frees := "Removing " + what + " would free about " + text.Size(e.Reclaimable) + "."
		if kept := e.Allocated - e.Reclaimable; kept > 0 {
			frees += " " + text.Size(kept) + " stays in use through hard links elsewhere."
		}
		above = append(above, frees)
		if unsure := e.Unsure(); unsure != "" {
			above = append(above, unsure)
		}
		above = append(above, text.Caveat)
	}
	switch s {
	case Stale:
		title = "Stale build output: " + savings(r.Total(Stale, 0), "project") + ", idle for more than " + text.Count(r.Rules.StaleDays, "day")
		below = append(below, "Active projects, not listed: "+total(r.Total(Active, 0), "project"))
		reasons := r.Reasons()
		for _, reason := range slices.Sorted(maps.Keys(reasons)) {
			what, noun := "Unknown activity", "project"
			if reason == NoOwner {
				what, noun = "Unknown owner", "folder"
			}
			below = append(below, fmt.Sprintf("%s, so not called stale: %s. Reason: %s.", what, total(reasons[reason], noun), Reason(reason)))
		}
	case Active:
		title = "Build output of active projects"
	case Unclear:
		title = "Build output with unknown activity or owner"
	case Caches:
		title = "Tool caches: " + savings(r.Total(Caches, 0), "folder")
	case Unused:
		title = "User data that may be unused: " + savings(r.Total(Unused, 0), "folder")
		above = append(above, fmt.Sprintf("Folders of at least %s, not modified for more than %s. Check them before you act.",
			text.Size(int64(r.Rules.MinUnusedSize)), text.Count(r.Rules.NASAfterDays, "day")))
		if known, unknown := r.LastUses(s); known.Rows+unknown.Rows > 0 {
			above = append(above, fmt.Sprintf("Large files last used long ago: %s. Last use unknown: %s.", savings(known, "folder"), savings(unknown, "folder")))
		}
		if r.BelowHome {
			above = append(above, BelowHomeNote)
		}
		used, changed := r.LeftOut(s)
		if used.Rows > 0 {
			below = append(below, "Left out, used recently according to Spotlight now: "+total(used, "folder"))
		}
		if changed.Rows > 0 {
			below = append(below, "Left out, a large file changed since the scan: "+total(changed, "folder"))
		}
		if r.Undecided > 0 {
			below = append(below, "Undecided, because contents or usable file times are missing: "+text.Count(int64(r.Undecided), "folder"))
		}
	case Review:
		title = "Review by hand: " + total(r.Total(Review, 0), "folder")
	case LargeFiles:
		title = "Large old files: " + savings(r.Total(s, 0), "file")
		above, below = r.filesText()
	case Dependencies:
		title = "Project dependencies"
	case Output:
		title = "Build output"
	case Stores:
		title = "Shared stores"
		above = append(above, "Several projects can use these, so they have no owner.")
	case OtherCaches:
		title = "Caches"
		above = append(above, "Every other folder in ~/Library/Caches and ~/.cache is here, also of programs that aren't developer tools.")
	case Toolchains:
		title = "Installed toolchains"
		above = append(above, "The newest file is often from the installation or the release. It doesn't say when a version was last used.")
	}
	return title, above, below
}

func (r *Report) filesText() (above, below []string) {
	limit := text.Size(int64(r.Rules.MinUnusedSize))
	size := "over 100 MB"
	if int64(r.Rules.MinUnusedSize) > LargeFile {
		size = "of at least " + limit
	} else if r.Rules.MinUnusedSize > 0 {
		size += ", with at least " + limit + " allocated,"
	}
	above = append(above, fmt.Sprintf("Single files %s in your user data, not modified for more than %s. Check them before you act.",
		size, text.Count(r.days, "day")))
	for _, w := range r.windows {
		above = append(above, fmt.Sprintf("Not modified for more than %s: %s", text.Count(w.Days, "day"), total(w.Total, "file")))
	}
	above = append(above, "These counts go by modification time only. They include files that are left out below for a recent use or change.")
	if r.Total(LargeFiles, 0).Rows > 0 {
		known, unknown := r.LastUses(LargeFiles)
		files := r.FileTotals()
		above = append(above, fmt.Sprintf("Last used long ago: %s. Last use unknown or not checked: %s.", savings(known, "file"), savings(unknown, "file")),
			fmt.Sprintf("With an archive route: %s. Without one: %s. This only tells whether a mirror in the config covers the folder of the file.",
				savings(files.Routed, "file"), savings(files.Unrouted, "file")))
	}
	if r.BelowHome {
		above = append(above, BelowHomeNote)
	}
	undated := "their modification time is missing or in the future"
	if !r.recorded() {
		undated = Reason(index.NotRecorded)
	}
	used, changed := r.LeftOut(LargeFiles)
	for _, left := range []struct {
		why, noun string
		Total
	}{
		{"Left out, used recently according to Spotlight now", "file", used},
		{"Left out, changed since the scan", "file", changed},
		{"Not judged, because " + undated, "file", r.undated},
		{"Also old, but not listed because only 100 MB to " + limit + " are allocated", "file", r.small},
		{"Also old, but not listed because they are in a repository, in a folder with an extension like a package, or in one with missing contents", "file", r.inUnits},
	} {
		if left.Rows > 0 {
			below = append(below, left.why+": "+total(left.Total, left.noun))
		}
	}
	if r.folders.Rows > 0 {
		below = append(below, "Not looked into, because \"diskmap report\" judges them as a whole: "+total(r.folders, "folder")+
			". If it leaves one out for a recent use, the other old files in it are in neither list.")
	}
	return above, below
}

// More adds up the rows of a section after the first ones. It is empty if there are none.
func (r *Report) More(s Section, shown int) string {
	rest := r.Total(s, shown)
	if rest.Rows == 0 {
		return ""
	}
	size := text.Size(rest.Allocated)
	if s != Unclear && s != Review && !slices.Contains(InventorySections, s) {
		size = parts(rest)
	}
	more := "and " + humanize.Comma(int64(rest.Rows)) + " more, " + size
	if s == Unused || s == LargeFiles {
		more += ", not checked for a recent use"
	}
	return more
}

// Age says how old the evidence of a row is, if that is why the row is in its section, or in an
// inventory how long the project is idle.
func (row Row) Age() string {
	switch row.Section {
	case Stale:
		return text.Count(row.IdleDays, "day") + " idle"
	case Unused, LargeFiles:
		return text.Count(row.IdleDays, "day") + " old"
	case Dependencies, Output:
		if row.Category == index.BuildOutput && row.Unknown == "" {
			return "project idle " + text.Count(row.IdleDays, "day")
		}
	}
	return ""
}

// Place is the path of a row as people read it.
func (row Row) Place(home string) string {
	path := text.Short(home, row.Path)
	if row.FilesOnly {
		path += " (only the files directly in it)"
	}
	return path
}

// savings is total for rows that could be cleaned up or moved, so it names what is protected.
func savings(t Total, noun string) string {
	if t.Rows == 0 {
		return "none"
	}
	return text.Count(int64(t.Rows), noun) + ", " + parts(t)
}

func parts(t Total) string {
	if t.Protected == 0 {
		return text.Size(t.Allocated)
	}
	return fmt.Sprintf("%s total, %s protected, %s eligible for cleanup",
		text.Size(t.Allocated), text.Size(t.Protected), text.Size(t.Allocated-t.Protected))
}

func total(t Total, noun string) string {
	if t.Rows == 0 {
		return "none"
	}
	return text.Count(int64(t.Rows), noun) + ", " + text.Size(t.Allocated)
}
