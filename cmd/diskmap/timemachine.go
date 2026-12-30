package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/text"
)

const (
	backupNote = `"Included" means that Time Machine does not report the path as excluded right now. ` +
		"It can say that of a path that it never copies, such as a system folder. It does not mean that a backup exists, ran or can be restored."
	backupLimits = "This is only about these paths. Something inside an included folder can still be excluded."
	backupSwitch = "diskmap can't tell whether Time Machine is turned on."
	backupReview = "Each one and the folders above it are worth reviewing in the Time Machine settings. diskmap can't tell which rule excludes a path."

	modePaths = "paths"
	modeKnown = "known"

	maxProjects = 500
	maxKeptRows = 20 // of each section of the text
)

// The codes of why diskmap expects a path to be kept.
const (
	keptConfig    = "config"
	keptProtected = "protected"
	keptSource    = "mirror-source"
	keptArchive   = "archive"
	keptRecord    = "move-record"
	keptPlans     = "plans"
	keptPin       = "pinned-scan"
	keptIndex     = "current-index"
	keptCopy      = "moved-copy"
	keptProject   = "project"
)

var keptWords = map[string]string{
	keptConfig:    "config file",
	keptProtected: "protected in the config",
	keptSource:    "mirrored folder",
	keptArchive:   "archive of a mirrored folder",
	keptRecord:    "record of moves",
	keptPlans:     "saved plans",
	keptPin:       "pinned scan",
	keptIndex:     "current index",
	keptCopy:      "copy of a finished move",
	keptProject:   "project folder",
}

// notSupportedError marks a command that this system can't run.
type notSupportedError string

func (e notSupportedError) Error() string { return string(e) }

// kept says why a path is expected to be kept. A regenerable one never is, whatever the codes are.
type kept struct {
	why         []string
	regenerable bool
}

func (k *kept) add(other kept) {
	k.regenerable = k.regenerable || other.regenerable
	for _, why := range other.why {
		if !slices.Contains(k.why, why) {
			k.why = append(k.why, why)
		}
	}
}

type place struct {
	path string
	kept
}

type backupRow struct {
	doctor.Backup
	kept
}

// known is what to ask about if no path is named.
type known struct {
	places   []place
	projects *jsonProjects // nil without a classified current index
	index    string        // the current one, empty without one
	all      []index.Project
	noIndex  bool // which is normal before the first scan, so only the text says so
	notes    []jsonMessage
	// incomplete means that the records could not be read, so there can be more places.
	incomplete bool
}

func printBackups(ctx context.Context, args []string, ask doctor.AskExcluded, out io.Writer) error {
	flags := newFlags("timemachine", usageTimeMachine)
	asJSON := jsonFlag(flags)
	asSuggestions := flags.Bool("suggest", false, "list build output that you could review for exclusion")
	var least config.Size
	minSizeFlag(flags, &least, "with --suggest, leave out folders smaller than this `size`, such as \"500 MB\" (default 1 GiB)")
	all := flags.Bool("all", false, "with --suggest, show every folder, not only the largest")
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if ask == nil {
		return notSupportedError(doctor.NoTimeMachine)
	}
	if !*asSuggestions && (*all || least != 0) {
		return usageError{errors.New("--min-size and --all need --suggest. usage: " + usageTimeMachine)}
	}
	if *asSuggestions && flags.NArg() > 0 {
		return usageError{errors.New("--suggest goes by the current index, so name no paths with it. usage: " + usageTimeMachine)}
	}
	var paths []string
	for i, arg := range flags.Args() {
		if i > 0 && strings.HasPrefix(arg, "--") { // package flag stops at the first path
			return usageError{errors.New("flags go before the paths, and a path that starts with -- needs ./ in front. usage: " + usageTimeMachine)}
		}
		if arg == "" { // such as from an unset variable, which must not mean the working directory
			return usageError{errors.New("a path is empty. usage: " + usageTimeMachine)}
		}
		path, err := filepath.Abs(arg)
		if err != nil {
			return err
		}
		paths = append(paths, path)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var result envelope
	p := printer{home: home, all: *all}
	switch {
	case *asSuggestions:
		s := suggest(ctx, cfg, home, int64(cmp.Or(least, suggestLeast)), ask)
		result = suggestJSON(s, *all)
		p.suggestions(s)
	case len(paths) == 0:
		k := knownPlaces(ctx, cfg)
		rows := k.merge(doctor.BackupOf(ctx, cfg, k.paths(), ask))
		result = knownJSON(k, rows)
		p.known(k, rows)
	default:
		found := doctor.BackupOf(ctx, cfg, paths, ask)
		result = backupsJSON(found)
		p.backups(found)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("the check stopped: %w", ctx.Err())
	}
	if *asJSON {
		return writeJSON(out, result)
	}
	_, err = io.WriteString(out, p.String())
	return err
}

func (k *known) add(why string, paths ...string) {
	for _, path := range paths {
		k.place(path).add(kept{why: []string{why}})
	}
}

func (k *known) place(path string) *kept {
	i := slices.IndexFunc(k.places, func(p place) bool { return p.path == path })
	if i < 0 {
		i = len(k.places)
		k.places = append(k.places, place{path: path})
	}
	return &k.places[i].kept
}

func (k *known) paths() []string {
	paths := make([]string, len(k.places))
	for i, p := range k.places {
		paths[i] = p.path
	}
	return paths
}

func (k *known) note(format string, args ...any) {
	k.notes = append(k.notes, jsonMessage{codeNote, fmt.Sprintf(format, args...)})
}

// knownPlaces reads the config, the records in data_dir and the current index, and doesn't look for anything else on the disk.
func knownPlaces(ctx context.Context, cfg *config.Config) *known {
	k := &known{}
	k.add(keptConfig, cfg.Path)
	k.add(keptProtected, cfg.Protect.Paths...)
	for _, name := range slices.Sorted(maps.Keys(cfg.Destinations)) {
		d := cfg.Destinations[name]
		for _, source := range slices.Sorted(maps.Keys(d.Mirror)) {
			k.add(keptSource, source)
			k.add(keptArchive, d.Mirror[source])
		}
		if d.RustTargets != "" {
			k.place(d.RustTargets).regenerable = true
		}
	}

	if cfg.DataDir != "" {
		for _, name := range []string{"moves.db", "moves.jsonl"} {
			copies := []string{filepath.Join(cfg.DataDir, name), filepath.Join(filepath.Dir(cfg.Path), name)}
			// With only one of them missing, that one is worth a row too.
			if slices.ContainsFunc(copies, notMissing) {
				k.add(keptRecord, copies...)
			}
		}
		if plans := filepath.Join(cfg.DataDir, "plans"); notMissing(plans) {
			k.add(keptPlans, plans)
		}
	}
	list, err := moves.Read(cfg.DataDir, cfg.Path)
	k.notes = recordWarnings(list.Notes)
	if err != nil {
		k.notes = append(k.notes, recordWarnings([]string{err.Error()})...)
		k.incomplete = true
	}
	for _, m := range list.Moves {
		if m.State == moves.Done || m.State == moves.Returned {
			k.add(keptCopy, m.Destination)
		}
	}
	k.addScans(ctx, cfg.DataDir)
	return k
}

func (k *known) addScans(ctx context.Context, dataDir string) {
	scans, err := history.List(dataDir)
	if err != nil {
		k.note("Scans and project folders are not covered: %v", err)
		k.incomplete = true
		return
	}
	var current string
	for _, s := range scans {
		if s.Pinned {
			k.add(keptPin, s.Path)
		}
		if s.Current {
			k.add(keptIndex, s.Path)
			current = s.Path
		}
	}
	if current == "" {
		k.noIndex = true
		return
	}
	k.index = current
	projects, err := projectsIn(ctx, current)
	if err != nil {
		k.note("Project folders are not covered: %v", err)
		return
	}
	k.all = projects
	k.projects = &jsonProjects{int64(len(projects)), len(projects) > maxProjects}
	for _, p := range projects[:min(len(projects), maxProjects)] {
		k.add(keptProject, p.Path)
	}
}

// projectsIn returns all projects in the index at path, the largest first.
func projectsIn(ctx context.Context, path string) ([]index.Project, error) {
	r, err := index.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() // it was only read
	var all []index.Project
	for {
		page, err := r.Projects(ctx, len(all), index.MaxPage)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < index.MaxPage {
			break
		}
	}
	slices.SortFunc(all, func(a, b index.Project) int {
		return cmp.Or(cmp.Compare(b.Allocated, a.Allocated), cmp.Compare(a.Path, b.Path))
	})
	return all, nil
}

func notMissing(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// merge joins the places that lead to the same path and have the same result. found has one entry for each place.
// It leaves out projects that are gone, as they are after a move, because only the scan still has those.
func (k *known) merge(found []doctor.Backup) (rows []backupRow) {
	at := map[doctor.Backup]int{}
	for i, b := range found {
		same := b
		if b.Resolved != "" {
			same.Path = ""
		}
		row, ok := at[same]
		if !ok {
			row = len(rows)
			at[same] = row
			rows = append(rows, backupRow{Backup: b})
		}
		rows[row].add(k.places[i].kept)
	}
	return slices.DeleteFunc(rows, func(row backupRow) bool {
		return row.Reason == doctor.ReasonMissing && !row.regenerable && slices.Equal(row.why, []string{keptProject})
	})
}

// expected returns the rows with a status that are not regenerable.
func expected(rows []backupRow, status doctor.BackupStatus) (found []backupRow) {
	for _, row := range rows {
		if !row.regenerable && row.Status == status {
			found = append(found, row)
		}
	}
	return found
}

func countBackups(found []doctor.Backup) map[doctor.BackupStatus]int {
	counts := map[doctor.BackupStatus]int{}
	for _, b := range found {
		counts[b.Status]++
	}
	return counts
}

func (p *printer) shown(path string) string { return text.Clean(text.Short(p.home, path)) }

// leadsTo is empty if b leads nowhere else.
func (p *printer) leadsTo(b doctor.Backup) string {
	switch {
	case b.Resolved == "" || b.Resolved == b.Path:
		return ""
	case b.Status == doctor.BackupUnknown: // some of these never got as far as a question
		return "leads to " + p.shown(b.Resolved) + "\n"
	}
	return "leads to " + p.shown(b.Resolved) + ", which is what was asked about\n"
}

// padded fills path up to a column, which only a longer path pushes aside.
func padded(path string, width int) string {
	return path + strings.Repeat(" ", max(0, min(width, 40)-ansi.StringWidth(path))+4)
}

func (p *printer) backups(found []doctor.Backup) {
	p.line(0, "%s", backupNote)
	p.WriteString("\n")
	width := 0
	for _, b := range found {
		if b.Status == doctor.BackupUnknown {
			width = max(width, ansi.StringWidth(p.shown(b.Path)))
		}
	}
	for _, b := range found {
		path := p.shown(b.Path)
		if b.Status == doctor.BackupUnknown {
			path = padded(path, width) + text.Clean(b.Detail)
		}
		_, _ = fmt.Fprintf(p, "  %-8s  %s\n", b.Status, path)
		if to := p.leadsTo(b); to != "" {
			p.WriteString(strings.Repeat(" ", 14) + to)
		}
	}
	counts := countBackups(found)
	p.WriteString("\n")
	p.line(0, "%d included, %d excluded, %d unknown", counts[doctor.BackupIncluded], counts[doctor.BackupExcluded], counts[doctor.BackupUnknown])
	p.line(0, "%s", backupLimits)
	p.line(0, "%s", backupSwitch)
}

func (p *printer) notes(notes []jsonMessage) {
	for _, n := range notes {
		prefix := "Warning: "
		if n.Code == codeNote {
			prefix = "Note: "
		}
		p.WriteString(prefix + text.Clean(n.Message) + "\n") // not wrapped, so that its paths can be copied
	}
}

func (p *printer) known(k *known, rows []backupRow) {
	p.notes(k.notes)
	if k.noIndex {
		p.line(0, "Note: Project folders are not covered: there is no current index")
	}
	p.line(0, "%s", backupNote)
	p.line(0, "This covers the config file, protected paths, mirrored folders and their archives, the record of moves, saved plans, "+
		"pinned scans and the current index, the copies of finished moves, and the project folders in the current index, as far as they exist and can be read.")
	if k.projects != nil && k.projects.Truncated {
		p.line(0, "Of %s project folders, only the %d largest are covered.", humanize.Comma(k.projects.TotalCount), maxProjects)
	}

	excluded := expected(rows, doctor.BackupExcluded)
	p.keptRows("Excluded, and diskmap expects these to be kept", excluded)
	if len(excluded) > 0 {
		p.line(2, "Time Machine reports them as excluded. %s", backupReview)
	}
	p.keptRows("Not known", expected(rows, doctor.BackupUnknown))
	p.WriteString("\n")
	p.line(0, "Included: %s. This is not a backup.", text.Count(int64(len(expected(rows, doctor.BackupIncluded))), "path"))
	p.keptRows("Regenerable, so not expected", slices.DeleteFunc(slices.Clone(rows), func(row backupRow) bool { return !row.regenerable }))
	p.WriteString("\n")
	p.line(0, "%s", backupLimits)
	p.line(0, "%s", backupSwitch)
}

func (p *printer) keptRows(title string, rows []backupRow) {
	if len(rows) == 0 {
		return
	}
	p.WriteString("\n" + title + "\n")
	more := len(rows) - maxKeptRows
	rows = rows[:min(len(rows), maxKeptRows)]
	width := 0
	for _, row := range rows {
		width = max(width, ansi.StringWidth(p.shown(row.Path)))
	}
	for _, row := range rows {
		var about []string
		if row.regenerable {
			about = append(about, string(row.Status))
		}
		for _, why := range row.why {
			about = append(about, keptWords[why])
		}
		p.WriteString("  " + padded(p.shown(row.Path), width) + strings.Join(about, "; ") + "\n")
		if row.Detail != "" {
			p.WriteString("    " + text.Clean(row.Detail) + "\n")
		}
		if to := p.leadsTo(row.Backup); to != "" {
			p.WriteString("    " + to)
		}
	}
	if more > 0 {
		p.WriteString("  and " + humanize.Comma(int64(more)) + " more; `diskmap timemachine --json` lists all\n")
	}
}
