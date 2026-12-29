package report

import (
	"fmt"
	"slices"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// InventorySections are the only ones to show if Request.Inventory is set.
var InventorySections = []Section{Dependencies, Output, Stores, OtherCaches}

// InventoryNote belongs in every inventory.
const InventoryNote = "Installed toolchains aren't listed yet. Stores and caches are only looked for in their default places in your home folder. " +
	"A tool can be set to use another one. " + SizeNote

// InventoryBelowHomeNote belongs in an inventory if BelowHome is set.
const InventoryBelowHomeNote = "The scan started below your home folder. Stores and caches outside the scanned folder show as none, and a project " +
	"above it could own dependencies and build output in it."

// places says where each rule belongs. Any other build output is in Output, and any other cache in OtherCaches.
var places = map[string]Section{
	"node_modules": Dependencies,
	"venv":         Dependencies,
	"bun":          Stores,
	"cargo":        Stores,
	"go-mod":       Stores,
	"gradle":       Stores,
	"nuget":        Stores,
	"pnpm":         Stores,
	"uv":           Stores,
}

// inspect has only commands that print a folder and leave it alone. "npm config get cache" writes a
// log into that cache, and "pnpm store path" makes a file in the project to try a link.
var inspect = map[string]string{
	"go-build": "go env GOCACHE",
	"go-mod":   "go env GOMODCACHE",
	"uv":       "uv cache dir",
}

func inventorySection(kind index.TagKind, rule string) Section {
	if s, ok := places[rule]; ok {
		return s
	}
	if kind == index.BuildOutput {
		return Output
	}
	return OtherCaches
}

// regroup moves build output and caches to the sections of an inventory, without any advice on cleaning up.
func (r *Report) regroup() {
	for _, from := range []Section{Stale, Active, Unclear, Caches} {
		for _, row := range r.rows[from] {
			rule := row.Rules[0]
			row.Section = inventorySection(row.Category, rule)
			if from == Caches {
				row.Command, row.InUse, row.Explanation, row.Inspect = "", false, "", inspect[rule]
				if rule != "other" && rule != index.OwnFiles {
					row.Tool, row.Explanation = rule, rule+". "
				}
				if row.Unknown == "" {
					row.Explanation += "Newest file " + date(row.Newest) + "."
				} else {
					row.Explanation += "Newest file unknown: " + Reason(row.Unknown) + "."
				}
				row.Explanation += minimum(row)
			}
			r.add(row)
		}
		r.rows[from] = nil
	}
}

// Inventory adds up all sections of an inventory.
type Inventory struct {
	Allocated int64       // a file counts once, whatever sections it is in
	Shared    int64       // the part of Dependencies with hard links in Stores
	Clones    bool        // Dependencies can have clones, which the index doesn't show and which count every time
	Cause     index.Cause // why Allocated is a minimum, empty if nothing is known to be missing
}

// Inventory needs Request.Inventory.
func (r *Report) Inventory() (i Inventory) {
	var rows []*Row
	for _, s := range InventorySections {
		rows = append(rows, r.rows[s]...)
	}
	dependencies, stores := r.rows[Dependencies], r.rows[Stores]
	i.Allocated = r.allocated(rows)
	i.Shared = max(0, r.allocated(dependencies)+r.allocated(stores)-r.allocated(slices.Concat(dependencies, stores)))
	i.Clones = len(dependencies) > 0
	if len(rows) > 0 && r.Summary.Missing == nil {
		i.Cause = index.CauseNotRecorded
	} else if slices.ContainsFunc(rows, func(row *Row) bool { return row.Incomplete }) {
		i.Cause = index.CauseIncomplete
	}
	return i
}

// InventoryText returns the title of an inventory, a line for each section and what to say below them.
func (r *Report) InventoryText(i Inventory) (title string, lines, notes []string) {
	title = "Developer tooling: none"
	for _, s := range InventorySections {
		name, _, _ := r.Text(s)
		if t := r.Total(s, 0); t.Rows == 0 {
			lines = append(lines, fmt.Sprintf("%-20s  %8s", name, "none"))
		} else {
			title = "Developer tooling: " + text.Size(i.Allocated) + ", each file counted once"
			lines = append(lines, fmt.Sprintf("%-20s  %8s  %s", name, text.Size(t.Allocated), r.held(s)))
		}
	}
	if i.Shared > 0 {
		notes = append(notes, text.Size(i.Shared)+" of the project dependencies are hard links to files in a shared store. They are in the size of both, but only once in the total.")
	}
	if i.Clones {
		notes = append(notes, "pnpm, uv and bun can clone files into projects, such as on APFS. A scan can't see clones, so those count in every place and the total can be too high.")
	}
	if i.Cause != "" {
		notes = append(notes, index.Reclaim{Causes: []index.Cause{i.Cause}}.Unsure())
	}
	return title, lines, notes
}

// held counts the folders of a section, whose rows can have several.
func (r *Report) held(s Section) string {
	var folders, projects, unowned int64
	for _, row := range r.rows[s] {
		switch {
		case row.Unknown == NoOwner:
			unowned++
		case row.Category == index.BuildOutput:
			projects++
			folders += int64(len(row.builds))
		default:
			folders++
		}
	}
	switch {
	case projects == 0 && unowned > 0:
		return text.Count(unowned, "folder") + " of unknown owner"
	case projects == 0:
		return text.Count(folders, "folder")
	}
	held := text.Count(folders, "folder") + " in " + text.Count(projects, "project")
	if unowned > 0 {
		held += ", " + humanize.Comma(unowned) + " of unknown owner"
	}
	return held
}
