// Package report decides which folders of a classified index are worth a look, and why. It
// changes nothing, neither in the index nor in the folders.
package report

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/text"
)

// Request says what to report on.
type Request struct {
	Path     string       // the index itself, not a link to it
	File     fs.FileInfo  // the only file to accept at Path, or nil for any
	Home     string       // the user's home folder
	Rules    config.Rules // only compared with the stored ones, which apply
	LastUsed LastUsed     // nil if the system has no such dates
	Files    *FileSearch  // nil leaves LargeFiles empty
	// Protected finds the path in the config that protects a row. It is nil if there are none.
	Protected func(path string, filesOnly bool) string
	Inventory bool // fill InventorySections instead of those for build output and Caches
}

// Section is a group of rows.
type Section int

const (
	Stale        Section = iota // build output of projects that are idle for too long
	Active                      // build output of the other projects
	Unclear                     // build output of projects with unknown activity, or without a known owner
	Caches                      // of tools
	Unused                      // user data that was not modified for long
	Review                      // only for a person to decide
	LargeFiles                  // single old files of user data, in folders without a row
	Dependencies                // packages and environments in projects
	Output                      // the other build output
	Stores                      // of tools, whose files several projects use
	OtherCaches                 // of tools, and data of tools that isn't in another section
	Toolchains                  // installed versions
	sections
)

// Why the evidence of a row is unknown, besides the reasons in package index.
const (
	NoOwner     index.Unknown = "no-owner"
	NoLargeFile index.Unknown = "no-large-file"
	NoDate      index.Unknown = "no-date"
	Changed     index.Unknown = "changed"
	CheckFailed index.Unknown = "check-failed"
	NotChecked  index.Unknown = "not-checked"
	NoSpotlight index.Unknown = "not-supported"

	// Only an inventory tells these from NoOwner.
	OwnerNotSeen  index.Unknown = "owner-not-seen"
	NoProjectFile index.Unknown = "no-project-file"
)

// Row is one line of a section. All build output of a project is one row, or in an inventory one
// each in Dependencies and Output.
type Row struct {
	Scan     string // path of the index, which identifies the scan
	Section  Section
	Category index.TagKind
	Dir      int64  // the project, if it is known, or else the folder itself
	Path     string // of Dir, or in LargeFiles of the file
	// FilesOnly means that the row covers just the files directly in the folder.
	FilesOnly  bool
	Rules      []string // of the tags in this row
	Allocated  int64    // a file with several hard links in this row counts once
	Incomplete bool     // Allocated is a minimum, because contents are missing
	// Newest is the last activity of the project, or the time of the newest file. It is zero
	// if unknown. IdleDays are the full days from then to the end of the scan.
	Newest   time.Time
	IdleDays int64
	Unknown  index.Unknown // why some of the evidence is missing, empty if it is complete
	LastUse  LastUse       // only in Unused and LargeFiles
	Routes   []string      // only in LargeFiles: destinations with a mirror for its folder
	InUse    bool          // clearing all of this cache slows down work in progress
	Command  string        // how the tool itself cleans up, if it can
	Tool     string        // only in an inventory and not for build output, empty if unknown
	Version  string        // only in Toolchains
	Versions int           // only there: how many of this tool are in the index
	Inspect  string        // only in Stores and OtherCaches: how the tool prints the folder that it uses, if known
	// Protected is the path in the config that keeps some of the row in place, empty if there is none.
	Protected string

	Explanation string

	builds []int64 // the tagged folders of build output, because Dir can be their project
}

// Total adds up rows. A file with hard links in several of them counts once.
type Total struct {
	Rows      int
	Allocated int64
	Protected int64 // the part of Allocated in protected rows
}

// Report reads one index, the one that was at the path when it was opened. It must be closed,
// and only one goroutine may use it at a time.
type Report struct {
	index.Classification
	Summary index.Summary
	// RulesChanged means that the rules in the request differ from those stored in the index.
	RulesChanged bool
	// BelowHome means that the scan started below the home folder, so a project above the
	// scanned folder could own its user data.
	BelowHome bool
	// Undecided counts folders that are large enough for Unused and have no known recent file,
	// but miss contents or file times. Rows can be inside them.
	Undecided int

	path      string
	home      string
	inventory bool
	tooling   []string // folders whose rows include the build output in them, only in an inventory
	reader    *index.Reader
	atHome    func(path string) bool                   // the home folder or above it
	protected func(path string, filesOnly bool) string // nil if nothing is

	rows  [sections][]*Row
	links []link                   // sorted by inode, and one per inode and row
	frees [sections]*index.Reclaim // set by Estimate, nil if there is none

	lastUsed LastUsed
	used     [sections][]*Row      // left out by Page because Spotlight has a recent use
	changed  [sections][]*Row      // left out by Page because a file changed recently
	large    map[*Row][]index.File // the largest first
	checked  [sections]int         // rows from the start
	files    int                   // that may still be checked
	wait     time.Duration         // that is left for checks

	days           int64 // since the last change, for LargeFiles
	destinations   map[string]config.Destination
	windows        []Window
	small, undated Total // files that are too small to list, or have no usable time
	inUnits        Total // old files in a repository or package
	folders        Total // rows of Unused, whose files are not in LargeFiles
}

type link struct {
	dev, ino  uint64
	dir       int64
	allocated int64
	mtime     int64
	row       *Row
}

// Open decides on every row except for the last use of user data, which Page checks.
func Open(ctx context.Context, req Request) (*Report, error) {
	reader, err := index.OpenFile(req.Path, req.File)
	if err != nil {
		return nil, err
	}
	r := &Report{path: req.Path, home: req.Home, inventory: req.Inventory, protected: req.Protected, reader: reader, Summary: reader.Summary(), lastUsed: req.LastUsed,
		atHome: classify.HomeOrAbove(req.Home),
		large:  map[*Row][]index.File{}, files: maxFiles, wait: maxWait}
	if err = r.Summary.CheckInternal(); err == nil {
		r.Classification, err = reader.Classification()
	}
	if err == nil {
		r.RulesChanged = r.Rules != req.Rules
		for _, root := range r.Summary.Roots {
			r.BelowHome = r.BelowHome || classify.BelowHome(req.Home, root)
		}
		err = r.load(ctx, req.Files)
	}
	if err == nil && r.protected != nil {
		err = r.protect(ctx)
	}
	if err != nil {
		_ = reader.Close() // it was only read
		return nil, err
	}
	return r, nil
}

// Only leaves one row of Unused, so that Page doesn't ask about the files of any other.
func (r *Report) Only(dir int64, filesOnly bool) {
	r.rows[Unused] = slices.DeleteFunc(r.rows[Unused], func(row *Row) bool { return row.Dir != dir || row.FilesOnly != filesOnly })
}

// Close releases the index.
func (r *Report) Close() error { return r.reader.Close() }

// File is the index that the report was made from, whatever is at its path now.
func (r *Report) File() fs.FileInfo { return r.reader.File() }

func (r *Report) load(ctx context.Context, search *FileSearch) error {
	owners := map[int64]*Row{} // by tagged folder
	kinds := []index.TagKind{index.ToolCache, index.ManualReview}
	if r.inventory {
		kinds = append(kinds, index.Toolchain, index.ToolData)
	}
	for _, kind := range kinds {
		if err := each(ctx, func(offset, limit int) ([]index.Tag, error) {
			return r.reader.Tags(ctx, kind, offset, limit)
		}, func(t index.Tag) bool {
			owners[t.Dir] = r.addTag(t)
			if kind == index.Toolchain || kind == index.ToolData {
				r.tooling = append(r.tooling, t.Path)
			}
			return true
		}); err != nil {
			return err
		}
	}
	if err := r.loadBuilds(ctx, owners); err != nil { // needs r.tooling
		return err
	}
	if r.inventory {
		r.regroup() // before links are counted, which goes by section too
	}
	if err := r.loadFolders(ctx, owners, search); err != nil {
		return err
	}
	for s := range sections {
		if s == LargeFiles {
			continue // sorted already
		}
		slices.SortFunc(r.rows[s], func(a, b *Row) int {
			return cmp.Or(cmp.Compare(b.Allocated, a.Allocated), cmp.Compare(a.Dir, b.Dir))
		})
	}
	return nil
}

// protect marks the other rows that have to stay, and takes back what caches say about cleaning up.
func (r *Report) protect(ctx context.Context) error {
	commands := map[string]string{} // the protected path that each of them could clean
	// A protected cache counts whether the scan covered it or not, so this goes by the known places.
	known := classify.CachePaths()
	homes := []string{r.home}
	if real, err := filepath.EvalSymlinks(r.home); err == nil && real != r.home {
		homes = append(homes, real) // the config can name either
	}
	for _, path := range slices.Sorted(maps.Keys(known)) {
		for _, home := range homes {
			if kept := r.protected(filepath.Join(home, path), false); kept != "" && tools[known[path]] != "" {
				commands[tools[known[path]]] = kept
			}
		}
	}
	for _, rows := range r.rows {
		for _, row := range rows {
			if row.Category == index.BuildOutput {
				continue // loadBuilds went by each folder
			}
			if row.Path == "" { // Page sets it for Unused, which is after the totals need it
				var err error
				if row.Path, err = r.reader.Path(ctx, row.Dir); err != nil {
					return err
				}
			}
			row.Protected = r.protected(row.Path, row.FilesOnly)
			if names := r.large[row]; row.Section == LargeFiles && len(names) > 1 {
				for _, f := range names {
					if row.Protected != "" {
						break
					}
					dir, err := r.reader.Path(ctx, f.Dir)
					if err != nil {
						return err
					}
					row.Protected = r.protected(filepath.Join(dir, f.Name), false)
				}
			}
			if row.Section == Caches && row.Protected != "" {
				if row.Command != "" {
					commands[row.Command] = row.Protected
				}
				row.Command, row.Explanation = "", minimum(row)
			}
		}
	}
	for _, row := range r.rows[Caches] {
		// A tool cleans the cache that it is set to use, which can be any of its folders.
		if kept := commands[row.Command]; kept != "" {
			row.Command, row.Explanation = "", ""
			if row.InUse {
				row.Explanation = inUse
			}
			row.Explanation += "No cleanup command, because it could also clean " + text.Short(r.home, kept) + ", which the config protects." + minimum(row)
		}
	}
	return ctx.Err()
}

// each calls fn for every entry of all pages until fn returns false.
func each[T any](ctx context.Context, page func(offset, limit int) ([]T, error), fn func(T) bool) error {
	for offset := 0; ; offset += index.MaxPage {
		if err := memlimit.Check(ctx); err != nil {
			return err
		}
		entries, err := page(offset, index.MaxPage)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !fn(e) {
				return nil
			}
		}
		if len(entries) < index.MaxPage {
			return ctx.Err()
		}
	}
}

// loadBuilds makes one row for each project with build output.
func (r *Report) loadBuilds(ctx context.Context, owners map[int64]*Row) error {
	projects := map[int64]index.Project{}
	if err := each(ctx, func(offset, limit int) ([]index.Project, error) {
		return r.reader.Projects(ctx, offset, limit)
	}, func(p index.Project) bool {
		projects[p.Dir] = p
		return true
	}); err != nil {
		return err
	}
	type key struct {
		project int64
		section Section // only set in an inventory
	}
	rows := map[key]*Row{}
	if err := each(ctx, func(offset, limit int) ([]index.Tag, error) {
		return r.reader.Tags(ctx, index.BuildOutput, offset, limit)
	}, func(t index.Tag) bool {
		if slices.ContainsFunc(r.tooling, func(dir string) bool { return config.Within(dir, t.Path) }) {
			return true
		}
		p, owned := projects[t.Project]
		k := key{project: p.Dir}
		if r.inventory {
			k.section = inventorySection(t.Kind, t.Rule)
		}
		row := rows[k]
		if row == nil || !owned {
			row = &Row{Section: Unclear, Category: t.Kind, Dir: t.Dir, Path: t.Path, Unknown: NoOwner}
			if owned {
				row.Dir, row.Path, row.Unknown = p.Dir, p.Path, p.Unknown
				rows[k] = row
				if p.Unknown == "" {
					r.date(row, p.LastActivity)
					row.Section = Active
					if r.Stale(p) {
						row.Section = Stale
					}
				}
			}
			r.add(row)
		}
		row.Allocated += t.Allocated
		row.builds = append(row.builds, t.Dir)
		if row.Protected == "" && r.protected != nil {
			row.Protected = r.protected(t.Path, false) // the row has only the build folders of its project
		}
		row.Incomplete = row.Incomplete || t.Incomplete
		if !slices.Contains(row.Rules, t.Rule) {
			row.Rules = append(row.Rules, t.Rule)
		}
		owners[t.Dir] = row
		return true
	}); err != nil {
		return err
	}
	for _, s := range []Section{Stale, Active, Unclear} {
		for _, row := range r.rows[s] {
			slices.Sort(row.Rules)
			row.Explanation = "Holds " + strings.Join(row.Rules, ", ") + "."
			if row.Unknown != "" {
				row.Explanation += " Activity unknown: " + Reason(row.Unknown) + "."
			} else {
				row.Explanation += " Last activity " + date(row.Newest) + "."
			}
			row.Explanation += minimum(row)
		}
	}
	return nil
}

func (r *Report) add(row *Row) {
	row.Scan = r.path
	r.rows[row.Section] = append(r.rows[row.Section], row)
}

func (r *Report) date(row *Row, newest time.Time) {
	row.Newest, row.IdleDays = newest, max(0, r.AsOf.Unix()-newest.Unix())/(24*60*60)
}

// recorded reports whether the index says which contents are missing and when the scan ended.
// Without that, an old newest file proves nothing.
func (r *Report) recorded() bool { return r.Summary.Missing != nil && !r.Summary.FinishedAt.IsZero() }

// future reports whether a file time is too late to be right.
func (r *Report) future(t time.Time) bool { return t.After(r.AsOf.Add(24 * time.Hour)) }

func date(t time.Time) string { return t.Local().Format("2006-01-02") }

func minimum(row *Row) string {
	if row.Incomplete {
		return " Contents are missing, so the size is a minimum."
	}
	return ""
}

const inUse = "In use, don't clear wholesale. "

// CommandNote belongs next to any Command.
const CommandNote = "Each command cleans the cache that its tool is set to use, which may not be the listed folder."

// tools says how each tool cleans up. Those that have no command for it aren't here.
var tools = map[string]string{
	"npm":      "npm cache clean --force",
	"go-build": "go clean -cache",
	"go-mod":   "go clean -modcache",
	"pnpm":     "pnpm store prune",
	"uv":       "uv cache prune",
	"bun":      "bun pm cache rm",
	"nuget":    "dotnet nuget locals global-packages --clear",
}

func (r *Report) addTag(t index.Tag) *Row {
	row := &Row{Section: Review, Category: t.Kind, Dir: t.Dir, Path: t.Path, Rules: []string{t.Rule},
		Allocated: t.Allocated, Incomplete: t.Incomplete, FilesOnly: t.Rule == index.OwnFiles}
	switch {
	case !r.recorded():
		row.Unknown = index.NotRecorded
	case t.Incomplete:
		row.Unknown = index.Incomplete
	case t.Mtime.IsZero() || r.future(t.Mtime):
		row.Unknown = index.Undated
	default:
		r.date(row, t.Mtime)
	}
	if t.Kind == index.ManualReview {
		row.Explanation = "Programs keep their data here. Review it by hand."
	} else {
		row.Section, row.Command = Caches, tools[t.Rule]
		switch t.Rule {
		case "go-build":
			row.InUse, row.Explanation = true, "Its cleanup command clears all but the fuzz cache."
		case "go-mod", "nuget":
			row.InUse, row.Explanation = true, "Its cleanup command clears all of it."
		case "pnpm":
			row.InUse, row.Explanation = true, "Its cleanup command removes only packages that no project uses."
		case "uv":
			row.InUse, row.Explanation = true, "Its cleanup command removes only unused entries and cached environments."
		case "bun":
			row.Explanation = "Its cleanup command clears all of it."
		case "poetry-envs":
			row.Explanation = "Environments, not downloads. A project may still use them."
		case "cargo", "gradle":
			row.InUse, row.Explanation = true, "No cleanup command is known."
		case "npm":
			row.Explanation = "Its cleanup command removes only downloaded packages (_cacache), not _npx or _logs."
		default:
			row.Explanation = "No cleanup command is known."
		}
		if row.InUse {
			row.Explanation = inUse + row.Explanation
		}
	}
	row.Explanation += minimum(row)
	r.add(row)
	return row
}

type node struct {
	parent, allocated, newest int64
	row                       *Row
	unclear                   bool // contents or file times are missing here or below
	untimed                   bool // a file directly in it has no time
	search                    bool // user data that is not in Unused, so folders inside it can be
	undecided                 bool // counted here or above
	unit                      bool // its contents only work together, or could: a repository or package
	within                    bool // below a unit, or a .git
	user                      bool // user data with everything below it
	files                     bool // only the files directly in it are user data
	hiding                    bool // a project file or .git directly in it could be missing
	owning                    bool // it has a .git
}

// isUnit reports whether the name of a folder has an extension, as those of packages such as
// photo libraries and disk images do. One that starts with a digit is more likely a date.
func isUnit(name string) bool {
	ext := filepath.Ext(strings.TrimLeft(name, "."))
	first, _ := utf8.DecodeRuneInString(strings.TrimPrefix(ext, "."))
	return unicode.IsLetter(first)
}

// loadFolders finds the rows of Unused, those of LargeFiles if search is set, and the hard links
// and large files of all rows.
func (r *Report) loadFolders(ctx context.Context, owners map[int64]*Row, search *FileSearch) error {
	nodes := make([]node, 1)    // by folder ID; 0 is above all roots
	above := map[int64]string{} // paths of the home folder and those above it, which are no units
	if err := r.reader.EachTotal(ctx, func(id, parent int64, name string, allocated, newest int64) error {
		if parent < 0 || id <= parent || parent >= int64(len(nodes)) {
			return fmt.Errorf("folder %d has an invalid parent %d", id, parent)
		}
		if id%1024 == 1 {
			if err := memlimit.Check(ctx); err != nil {
				return err
			}
		}
		nodes = append(nodes, make([]node, int(id)+1-len(nodes))...)
		n := node{parent: parent, allocated: allocated, newest: newest, unclear: !r.recorded()}
		path, checked := "", parent == 0
		if checked {
			path = filepath.Clean(name)
			for dir := filepath.Dir(path); dir != filepath.Dir(dir) && !r.atHome(dir); dir = filepath.Dir(dir) {
				n.within = n.within || isUnit(filepath.Base(dir))
			}
		} else if dir, ok := above[parent]; ok {
			path, checked = filepath.Join(dir, name), true
		}
		if checked && r.atHome(path) {
			above[id] = path
			n.within = false
		} else {
			n.unit = isUnit(filepath.Base(name))
		}
		if strings.EqualFold(name, ".git") {
			n.within, nodes[parent].unit, nodes[parent].owning = true, parent != 0, true
		}
		nodes[id] = n
		return nil
	}); err != nil {
		return err
	}
	if err := r.reader.EachMissing(ctx, func(dir int64, _ index.Reason, names []string) error {
		if dir < 1 || dir >= int64(len(nodes)) {
			return fmt.Errorf("folder %d has missing contents, but isn't in the index", dir)
		}
		// Without those files, a repository or project looks like user data.
		hidden := names == nil || slices.ContainsFunc(names, classify.Decisive)
		nodes[dir].unclear, nodes[dir].unit = true, nodes[dir].unit || hidden
		nodes[dir].hiding = nodes[dir].hiding || hidden
		return nil
	}); err != nil {
		return err
	}
	var large []index.File
	if err := r.reader.EachUnusual(ctx, LargeFile, func(f index.File) error {
		if f.Dir < 1 || f.Dir >= int64(len(nodes)) {
			return fmt.Errorf("a file is in folder %d, which isn't in the index", f.Dir)
		}
		if f.Mtime == 0 {
			nodes[f.Dir].unclear, nodes[f.Dir].untimed = true, true
		}
		if f.Ino != 0 {
			r.links = append(r.links, link{dev: f.Dev, ino: f.Ino, dir: f.Dir, allocated: f.Allocated, mtime: f.Mtime})
			if len(r.links)%1024 == 0 {
				if err := memlimit.Check(ctx); err != nil {
					return err
				}
			}
		}
		if strings.EqualFold(f.Name, ".git") {
			nodes[f.Dir].unit, nodes[f.Dir].owning = true, true
		}
		if f.Size > LargeFile {
			large = append(large, f)
		}
		return nil
	}); err != nil {
		return err
	}
	for id := len(nodes) - 1; id > 0; id-- {
		p := &nodes[nodes[id].parent]
		p.unclear = p.unclear || nodes[id].unclear
	}
	for id := range above {
		nodes[id].unit = false
	}
	for id := 1; id < len(nodes); id++ {
		p := &nodes[nodes[id].parent]
		nodes[id].within = nodes[id].within || p.within || p.unit
	}
	lowest := int64(r.Rules.MinUnusedSize)
	if search != nil {
		lowest = min(lowest, LargeFile)
	}
	if err := r.findUnused(ctx, nodes, owners, lowest); err != nil {
		return err
	}

	// A folder without a row of its own is part of the one above, whose row is already set.
	for id := 1; id < len(nodes); id++ {
		n := &nodes[id]
		if n.row = owners[int64(id)]; n.row == nil {
			if row := nodes[n.parent].row; row != nil && !row.FilesOnly {
				n.row = row
			}
		}
	}
	for _, f := range large {
		if row := nodes[f.Dir].row; row != nil && row.Section == Unused {
			r.large[row] = append(r.large[row], f)
		}
	}
	for _, files := range r.large {
		slices.SortStableFunc(files, func(a, b index.File) int { return cmp.Compare(b.Size, a.Size) })
	}
	if search != nil {
		r.dateLinks(large) // needs the links of all folders
	}
	r.countLinksOnce(nodes)
	if r.inventory {
		return r.splitUnowned(ctx, nodes, above)
	}
	if search != nil {
		r.days, r.destinations = cmp.Or(search.Days, r.Rules.NASAfterDays), search.Destinations
		return r.loadFiles(ctx, nodes, large)
	}
	return ctx.Err()
}

// findUnused goes down from each user data folder to the outermost ones that qualify, so that
// one new file doesn't hide old folders next to it. A unit qualifies as a whole or not at all.
// Smaller folders than lowest aren't marked as user data.
func (r *Report) findUnused(ctx context.Context, nodes []node, owners map[int64]*Row, lowest int64) error {
	smallest := int64(r.Rules.MinUnusedSize)
	// The largest come first, and nothing inside a folder is larger than the folder.
	if err := each(ctx, func(offset, limit int) ([]index.Tag, error) {
		return r.reader.Tags(ctx, index.UserData, offset, limit)
	}, func(t index.Tag) bool {
		if t.Allocated < lowest || t.Dir >= int64(len(nodes)) {
			return false
		}
		n := &nodes[t.Dir]
		n.user, n.files = n.user || t.Rule != index.OwnFiles, n.files || t.Rule == index.OwnFiles
		if n.within {
			return true
		}
		if t.Rule != index.OwnFiles {
			n.search = true
			return true
		}
		if t.Allocated < smallest {
			return true
		}
		var newest int64
		if !t.Mtime.IsZero() {
			newest = t.Mtime.Unix()
		}
		old, undecided := r.judge(newest, t.Incomplete || n.untimed || !r.recorded())
		if old && !n.unit {
			owners[t.Dir] = r.addUnused(t.Dir, t.Allocated, t.Mtime, true)
		} else if undecided {
			r.Undecided++
		}
		return true
	}); err != nil {
		return err
	}
	for id := 1; id < len(nodes); id++ {
		n, p := &nodes[id], &nodes[nodes[id].parent]
		n.search, n.undecided, n.user = n.search || p.search, p.undecided, n.user || p.user
		if !n.search || n.within || n.allocated < smallest {
			n.search = false
			continue
		}
		old, undecided := r.judge(n.newest, n.unclear)
		if old {
			n.search = false
			owners[int64(id)] = r.addUnused(int64(id), n.allocated, time.Unix(n.newest, 0), false)
		} else if undecided && !n.undecided {
			n.undecided = true
			r.Undecided++
		}
	}
	return nil
}

// judge decides by the time of the newest file, 0 if unknown. Without a recent one, missing
// contents or times leave it undecided.
func (r *Report) judge(newest int64, unclear bool) (old, undecided bool) {
	at := time.Unix(newest, 0)
	if newest != 0 && r.future(at) {
		return false, true
	}
	old = newest != 0 && r.Older(at, r.Rules.NASAfterDays)
	return old && !unclear, unclear && (old || newest == 0)
}

func (r *Report) addUnused(dir, allocated int64, newest time.Time, filesOnly bool) *Row {
	rule := "folder"
	if filesOnly {
		rule = index.OwnFiles
	}
	row := &Row{Section: Unused, Category: index.UserData, Dir: dir, Rules: []string{rule},
		Allocated: allocated, FilesOnly: filesOnly, Unknown: NotChecked}
	r.date(row, newest)
	r.add(row)
	return row
}

// countLinksOnce corrects rows of several folders, whose sizes each include a shared file.
func (r *Report) countLinksOnce(nodes []node) {
	r.links = slices.DeleteFunc(r.links, func(l link) bool { return nodes[l.dir].row == nil })
	for i := range r.links {
		r.links[i].row = nodes[r.links[i].dir].row
	}
	// The folder that a tag is on, because its size counts all links below it once.
	tagged := func(dir int64) int64 {
		for nodes[dir].parent != 0 && nodes[nodes[dir].parent].row == nodes[dir].row {
			dir = nodes[dir].parent
		}
		return dir
	}
	for i := range r.links {
		r.links[i].dir = tagged(r.links[i].dir)
	}
	slices.SortFunc(r.links, func(a, b link) int {
		return cmp.Or(cmp.Compare(a.dev, b.dev), cmp.Compare(a.ino, b.ino), cmp.Compare(a.row.Dir, b.row.Dir),
			cmp.Compare(a.row.Section, b.row.Section), cmp.Compare(a.dir, b.dir))
	})
	kept := r.links[:0]
	var last link
	for _, l := range r.links {
		if l.dev != last.dev || l.ino != last.ino || l.row != last.row {
			kept = append(kept, l)
		} else if l.dir != last.dir {
			l.row.Allocated -= l.allocated
		}
		last = l
	}
	r.links = kept
}

// Total adds up the rows of a section from offset on.
func (r *Report) Total(s Section, offset int) Total {
	return r.total(r.rows[s][min(max(0, offset), len(r.rows[s])):])
}

// LeftOut adds up the rows that Page left out of a section, because Spotlight has a recent use
// or because a large file changed since the scan.
func (r *Report) LeftOut(s Section) (used, changed Total) {
	return r.total(r.used[s]), r.total(r.changed[s])
}

// LastUses splits the total of a section by whether the last use of all large files is known.
// Those that Page has not checked are unknown.
func (r *Report) LastUses(s Section) (known, unknown Total) {
	return r.split(s, func(row *Row) bool { return row.Unknown == "" })
}

func (r *Report) split(s Section, by func(*Row) bool) (yes, no Total) {
	var rows [2][]*Row
	for _, row := range r.rows[s] {
		i := 1
		if by(row) {
			i = 0
		}
		rows[i] = append(rows[i], row)
	}
	return r.total(rows[0]), r.total(rows[1])
}

// Reasons adds up the rows of Unclear by why they are there.
func (r *Report) Reasons() map[index.Unknown]Total {
	rows := map[index.Unknown][]*Row{}
	for _, row := range r.rows[Unclear] {
		rows[row.Unknown] = append(rows[row.Unknown], row)
	}
	totals := map[index.Unknown]Total{}
	for reason, rows := range rows {
		totals[reason] = r.total(rows)
	}
	return totals
}

func (r *Report) total(rows []*Row) Total {
	// A file that several of these rows share is protected if one of them is, because its space stays in use.
	kept := slices.DeleteFunc(slices.Clone(rows), func(row *Row) bool { return row.Protected == "" })
	return Total{Rows: len(rows), Allocated: r.allocated(rows), Protected: r.allocated(kept)}
}

func (r *Report) allocated(rows []*Row) (total int64) {
	if len(rows) == 0 {
		return 0
	}
	in := make(map[*Row]bool, len(rows))
	for _, row := range rows {
		in[row] = true
		total += row.Allocated
	}
	var last link
	for _, l := range r.links {
		if !in[l.row] {
			continue
		}
		if l.dev == last.dev && l.ino == last.ino {
			total -= l.allocated
		}
		last = l
	}
	return total
}

// Page returns up to limit rows of a section, the largest first, after skipping offset of
// them. A shorter page is the last. For Unused and LargeFiles it first checks the last use of
// all rows up to the end of the page, and leaves out those used recently.
func (r *Report) Page(ctx context.Context, s Section, offset, limit int) ([]Row, error) {
	if s < 0 || s >= sections || offset < 0 || limit < 1 || limit > index.MaxPage || offset > math.MaxInt-limit {
		return nil, fmt.Errorf("invalid page: section %d, offset %d, limit %d", s, offset, limit)
	}
	if err := memlimit.Check(ctx); err != nil {
		return nil, err
	}
	if s == Unused || s == LargeFiles {
		if err := r.checkUse(ctx, s, offset+limit); err != nil {
			return nil, err
		}
	}
	rows := r.rows[s]
	var page []Row
	for _, row := range rows[min(offset, len(rows)):min(offset+limit, len(rows))] {
		shown := *row
		if row.Protected != "" {
			shown.Explanation = strings.TrimSpace(row.Explanation + " The config protects " + text.Short(r.home, row.Protected) + ".")
		}
		page = append(page, shown)
	}
	return page, ctx.Err()
}

// Estimate finds out what removing the rows of Stale, Caches or Unused would free, for Text to say.
// Protected rows don't count, and other sections get no estimate. Page comes first, because it
// leaves out rows of Unused.
func (r *Report) Estimate(ctx context.Context, s Section) error {
	if s != Stale && s != Caches && s != Unused || r.frees[s] != nil {
		return nil
	}
	var folders, filesOnly []int64
	for _, row := range r.rows[s] {
		switch {
		case row.Protected != "":
		case row.FilesOnly:
			filesOnly = append(filesOnly, row.Dir)
		case s == Stale:
			folders = append(folders, row.builds...)
		default:
			folders = append(folders, row.Dir)
		}
	}
	if len(folders)+len(filesOnly) == 0 {
		return nil
	}
	e, err := r.reader.Reclaim(ctx, folders, filesOnly)
	if err != nil {
		return err
	}
	r.frees[s] = &e
	return nil
}

// Estimated returns the result of Estimate, or nil if there is none.
func (r *Report) Estimated(s Section) *index.Reclaim { return r.frees[s] }

// Reason explains why evidence is unknown, to complete a sentence.
func Reason(u index.Unknown) string {
	switch u {
	case index.NotRecorded:
		return "the index doesn't say what is missing or when the scan ended"
	case index.Incomplete:
		return "some contents are missing"
	case index.Enclosed:
		return "a repository above the scanned folder could own it"
	case index.Undated:
		return "no file has a usable time"
	case NoOwner:
		return "no project is known to own it"
	case OwnerNotSeen:
		return "a project file could be in contents that the scan left out"
	case NoProjectFile:
		return "no project file found above it"
	case NoLargeFile:
		return "no file over 100 MB to ask Spotlight about"
	case NoDate:
		return "Spotlight has no date for some files"
	case Changed:
		return "a large file changed, is gone, is behind a link or can't be read"
	case CheckFailed:
		return "Spotlight could not be asked"
	case NotChecked:
		return "the limit on files or time was reached"
	case NoSpotlight:
		return "this system has no Spotlight"
	}
	return string(u)
}
