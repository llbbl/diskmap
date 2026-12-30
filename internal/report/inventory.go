package report

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// InventorySections are the only ones to show if Request.Inventory is set.
var InventorySections = []Section{Dependencies, Output, Stores, OtherCaches, Toolchains}

// InventoryNote belongs in every inventory.
const InventoryNote = "Stores, caches and toolchains are only looked for in their default places in your home folder. " +
	"A tool can be set to use another one. Sizes are allocated space, not a promise of more free space. " + linksNote

// InventoryBelowHomeNote belongs in an inventory if BelowHome is set.
const InventoryBelowHomeNote = "The scan started below your home folder. Stores, caches and toolchains outside the scanned folder show as none, and a project " +
	"above it could own dependencies and build output in it."

// places says where each rule belongs. Any other build output is in Output, and anything else but a
// toolchain in OtherCaches.
var places = map[string]Section{
	"node_modules":  Dependencies,
	"venv":          Dependencies,
	"poetry-envs":   Dependencies,
	"virtualenvs":   Dependencies,
	"xcode-derived": Output,
	"bun":           Stores,
	"cargo":         Stores,
	"go-mod":        Stores,
	"gradle":        Stores,
	"nuget":         Stores,
	"pnpm":          Stores,
	"uv":            Stores,
}

// contents says what is in a folder whose section doesn't tell.
var contents = map[string]string{
	"poetry-envs":   "For several projects. ",
	"virtualenvs":   "For several projects. ",
	"xcode-derived": "For several projects. ",
	"simulators":    "Simulators with their apps and data, not only a cache. ",
	"docker":        "Images, containers and volumes, not only a cache. ",
}

// inspect has only commands that print a folder and leave it alone. "npm config get cache" writes a
// log into that cache, and "pnpm store path" makes a file in the project to try a link.
var inspect = map[string]string{
	"go-build": "go env GOCACHE",
	"go-mod":   "go env GOMODCACHE",
	"uv":       "uv cache dir",
}

func inventorySection(kind index.TagKind, rule string) Section {
	if kind == index.Toolchain { // uv is a store too
		return Toolchains
	}
	if s, ok := places[rule]; ok {
		return s
	}
	if kind == index.BuildOutput {
		return Output
	}
	return OtherCaches
}

// regroup moves build output, caches, toolchains and other data of tools to the sections of an inventory, without any advice on cleaning up.
func (r *Report) regroup() {
	versions := map[string]int{}
	for _, row := range r.rows[Caches] {
		if row.Category == index.Toolchain {
			versions[row.Rules[0]]++
		}
	}
	for _, from := range []Section{Stale, Active, Unclear, Caches} {
		for _, row := range r.rows[from] {
			rule := row.Rules[0]
			row.Section = inventorySection(row.Category, rule)
			if from == Caches {
				row.Command, row.InUse, row.Explanation = "", false, ""
				switch {
				case row.Category == index.Toolchain:
					row.Tool, row.Version, row.Versions = rule, filepath.Base(row.Path), versions[rule]
					row.Explanation = rule + " " + row.Version
					if row.Versions > 1 {
						row.Explanation += ", 1 of " + text.Count(int64(row.Versions), "version")
					}
					row.Explanation += ". "
				case rule != "other" && rule != index.OwnFiles:
					row.Tool, row.Inspect, row.Explanation = rule, inspect[rule], rule+". "+contents[rule]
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

// splitUnowned finds out why build output has no owner. It stays NoOwner in a repository, which can have no
// project file, and in places where a project file makes no project.
func (r *Report) splitUnowned(ctx context.Context, nodes []node, above map[int64]string) error {
	for id := range above { // a repository of settings owns nothing else in the home folder
		nodes[id].owning = false
		if err := r.reader.EachIn(ctx, id, func(e index.Entry) error {
			nodes[id].owning = nodes[id].owning || e.Dir == 0 && classify.ProjectFile(e.Name)
			return nil
		}); err != nil {
			return err
		}
	}
	foreign := classify.Foreign(r.home)
	for _, row := range slices.Concat(r.rows[Dependencies], r.rows[Output]) {
		if row.Unknown != NoOwner || row.Dir >= int64(len(nodes)) || foreign(filepath.Dir(row.Path)) {
			continue
		}
		// Python makes a __pycache__ next to any script, so one without a project says nothing.
		owned, hidden, id := row.Rules[0] == "__pycache__", r.Summary.Missing == nil, row.Dir
		for nodes[id].parent != 0 {
			id = nodes[id].parent
			owned, hidden = owned || nodes[id].owning, hidden || nodes[id].hiding
		}
		_, whole := above[id] // or else the folders above the scanned one are missing too
		switch {
		case hidden || !whole:
			row.Unknown = OwnerNotSeen
		case owned:
			continue
		default:
			row.Unknown = NoProjectFile
		}
		row.Explanation = "Holds " + row.Rules[0] + ". Owner unknown: " + Reason(row.Unknown) + "." + minimum(row)
	}
	return ctx.Err()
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
	if s == Toolchains {
		tools := map[string]bool{}
		for _, row := range r.rows[s] {
			tools[row.Tool] = true
		}
		return text.Count(int64(len(r.rows[s])), "version") + " of " + text.Count(int64(len(tools)), "tool")
	}
	var folders, projects, unowned, shared int64
	for _, row := range r.rows[s] {
		switch {
		case row.Unowned():
			unowned++
		case row.Category == index.BuildOutput:
			projects++
			folders += int64(len(row.builds))
		default:
			shared++
		}
	}
	if s != Dependencies && s != Output {
		return text.Count(shared, "folder")
	}
	var held []string
	if projects > 0 {
		held = append(held, text.Count(folders, "folder")+" in "+text.Count(projects, "project"))
	}
	for _, other := range []struct {
		n    int64
		what string
	}{{unowned, " of unknown owner"}, {shared, " of several projects"}} {
		switch {
		case other.n == 0:
		case len(held) == 0:
			held = append(held, text.Count(other.n, "folder")+other.what)
		default:
			held = append(held, humanize.Comma(other.n)+other.what)
		}
	}
	return strings.Join(held, ", ")
}

// Unowned reports whether a row is build output without a known project.
func (row Row) Unowned() bool {
	return row.Unknown == NoOwner || row.Unknown == OwnerNotSeen || row.Unknown == NoProjectFile
}

// MaybeUnused adds up the rows of Dependencies and Output with evidence that they may be unused.
type MaybeUnused struct {
	Idle      Total         // of projects idle for more than the rules say, and Rows counts projects
	NoProject Total         // folders without a project file above them
	Protected Total         // folders that the config keeps out of the other two
	Held      index.Reclaim // of the folders in Idle and NoProject together
}

// MaybeUnused needs Request.Inventory. A toolchain, store or cache is never in it, because file times
// say nothing about its use.
func (r *Report) MaybeUnused(ctx context.Context) (m MaybeUnused, err error) {
	var idle, projectless, protected []*Row
	var folders []int64
	projects, kept := map[int64]bool{}, map[int64]bool{}
	rows := slices.Concat(r.rows[Dependencies], r.rows[Output])
	for _, row := range rows { // a project can have a row in each section
		kept[row.Dir] = kept[row.Dir] || row.Protected != ""
	}
	for _, row := range rows {
		stale := row.Category == index.BuildOutput && row.Unknown == "" && r.Older(row.Newest, r.Rules.StaleDays)
		switch {
		case !stale && row.Unknown != NoProjectFile:
			continue
		case kept[row.Dir]:
			protected = append(protected, row)
			m.Protected.Rows += len(row.builds)
			continue
		case stale:
			idle = append(idle, row)
			projects[row.Dir] = true
		default:
			projectless = append(projectless, row)
		}
		folders = append(folders, row.builds...)
	}
	m.Idle = Total{Rows: len(projects), Allocated: r.allocated(idle)}
	m.NoProject = r.total(projectless)
	m.Protected.Allocated = r.allocated(protected)
	if len(folders) > 0 {
		m.Held, err = r.reader.Reclaim(ctx, folders, nil)
	}
	return m, err
}

// MaybeUnusedText returns the title and lines of a section, or no lines if there is nothing to say.
func (r *Report) MaybeUnusedText(m MaybeUnused) (title string, lines []string) {
	if m.Idle.Rows > 0 {
		lines = append(lines, "Dependencies and build output of "+text.Count(int64(m.Idle.Rows), "project")+" idle for over "+
			text.Count(r.Rules.StaleDays, "day")+": "+text.Size(m.Idle.Allocated))
	}
	if n := m.NoProject.Rows; n > 0 {
		them := "them"
		if n == 1 {
			them = "it"
		}
		lines = append(lines, text.Count(int64(n), "folder")+" with no project file found above "+them+": "+text.Size(m.NoProject.Allocated))
	}
	if len(lines) > 0 {
		most := ""
		if slices.Contains(m.Held.Causes, index.CauseNoLinkCounts) { // links outside the scan are unknown
			most = "At most "
		}
		lines = append(lines, most+text.Size(m.Held.Reclaimable)+" of this is held only by these folders.")
		if unsure := m.Held.Unsure(); unsure != "" {
			lines = append(lines, unsure)
		}
		lines = append(lines, text.Caveat)
	}
	if m.Protected.Rows > 0 {
		lines = append(lines, "Left out, because the config protects them or others of the same project: "+total(m.Protected, "folder"))
	}
	if len(lines) > 0 {
		lines = slices.Insert(lines, 0, "This is only evidence, and nothing here says that any of it can go. Only go.mod, package.json, Cargo.toml and pyproject.toml count as project files.")
	}
	return "May be unused", lines
}
