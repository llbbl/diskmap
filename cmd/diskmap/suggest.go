package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
)

const (
	modeSuggest  = "suggest"
	suggestLeast = config.Size(1 << 30)

	suggestNote = "Each was a target, virtual environment or node_modules folder of a known project in the scan and still has its marker file, so its contents can usually be built again. " +
		"Other build folders, such as dist, are never listed. " +
		"None is protected in the config, and Time Machine does not report them as excluded now. diskmap changes no Time Machine setting."
	suggestSizes  = "Sizes are what the folders took up on disk at the scan, not what a backup would shrink by. The scan can be old, so look at a folder before you decide."
	suggestChoice = "Whether to exclude a folder is your choice, in the Time Machine settings. An exclusion affects future backups only."
)

// The codes of why a folder is not suggested.
const (
	heldProtected  = "protected"
	heldKept       = "kept"
	heldNoProject  = "no-project"
	heldIncomplete = "incomplete"
	heldRepository = "holds-repository"
	heldChanged    = "changed"
)

// heldWords also gives the order in the text.
var heldWords = []struct{ code, words string }{
	{heldProtected, "protected in the config"},
	{heldKept, "that could be in or around places to keep"},
	{heldNoProject, "without a known project"},
	{heldIncomplete, "with contents missing from the scan"},
	{heldRepository, "with a repository inside"},
	{heldChanged, "without clear evidence on the disk now"},
}

var uncheckedWords = []struct{ code, words string }{
	{string(doctor.ReasonMissing), "no longer there"},
	{string(doctor.ReasonNotConnected), "on a drive that is not connected"},
	{string(doctor.ReasonNoAnswer), "without an answer in time"},
	{string(doctor.ReasonUnreadable), "unreadable"},
	{string(doctor.ReasonToolFailed), "that Time Machine could not be asked about"},
	{string(doctor.ReasonUnmatched), "without a clear answer"},
}

// evidence is by the rule of the tag, and what is not here is never a candidate. The marker is relative to the folder.
var evidence = map[string]struct{ marker, words string }{
	"target":       {"CACHEDIR.TAG", "has CACHEDIR.TAG"},
	"venv":         {"pyvenv.cfg", "has pyvenv.cfg"},
	"node_modules": {"../package.json", "package.json beside it"},
}

// candidate is a folder of build output.
type candidate struct {
	path, rule string
	project    index.Project
	allocated  int64
	reason     string // why it is not suggested, or not checked
	to         doctor.Backup
}

type suggestions struct {
	index                             string // empty without a current one
	finishedAt                        time.Time
	least                             int64
	rows, excluded, unchecked, notNow []candidate
	asked                             []doctor.Backup
	notes                             []jsonMessage
}

// suggest finds what could be reviewed for exclusion. The result is incomplete if ctx was cancelled.
func suggest(ctx context.Context, cfg *config.Config, home string, least int64, ask doctor.AskExcluded) *suggestions {
	k := knownPlaces(ctx, cfg)
	s := &suggestions{index: k.index, least: least, notes: k.notes}
	roots := append([]string{home}, cfg.Scan.Roots...)
	for _, d := range cfg.Destinations {
		if d.Root != "" {
			roots = append(roots, d.Root)
		}
	}
	var all []candidate
	if k.noIndex {
		k.note("Build output is not covered: there is no current index")
	} else if k.index != "" {
		var scanned []string
		var err error
		all, scanned, err = s.builds(ctx, k.all)
		switch {
		case errors.Is(err, index.ErrUnclassified):
			k.note("Build output is not covered: %v. To classify it, run: %s", err, classify.Command(k.index))
		case err != nil:
			k.note("Build output is not covered: %v", err)
		}
		roots = append(roots, scanned...)
	}
	held := k.holder(ctx, cfg, roots)
	s.notes = k.notes

	var open []candidate
	var paths []string
	for _, c := range all {
		c.reason = cmp.Or(held(c.path), c.reason)
		if c.reason != "" {
			s.notNow = append(s.notNow, c)
			continue
		}
		open, paths = append(open, c), append(paths, c.path)
	}
	s.asked = doctor.BackupOf(ctx, cfg, paths, ask)
	for i, b := range s.asked {
		c := open[i]
		c.to = b
		if b.Status == doctor.BackupExcluded {
			s.excluded = append(s.excluded, c)
			continue
		}
		if b.Status != doctor.BackupIncluded {
			c.reason = string(b.Reason)
			s.unchecked = append(s.unchecked, c)
			continue
		}
		c.reason = held(b.Resolved)
		if c.reason == "" && isVolume(ctx, b.Resolved) {
			c.reason = heldKept
		}
		// The scan says nothing about where a link leads that replaced a folder.
		if c.reason == "" && (!slices.Equal(plan.Keys(b.Resolved), plan.Keys(b.Path)) || !unchanged(ctx, b.Resolved, evidence[c.rule].marker)) {
			c.reason = heldChanged
		}
		if c.reason != "" {
			s.notNow = append(s.notNow, c)
		} else {
			s.rows = append(s.rows, c)
		}
	}
	return s
}

// builds returns the candidates in the index that are large enough, the largest first, and the scanned folders.
func (s *suggestions) builds(ctx context.Context, projects []index.Project) (found []candidate, roots []string, err error) {
	r, err := index.Open(s.index)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = r.Close() }() // it was only read
	s.finishedAt, roots = r.Summary().FinishedAt, r.Summary().Roots
	owners := map[int64]index.Project{}
	for _, p := range projects {
		owners[p.Dir] = p
	}
	in := map[int64]int{} // the position in found, by folder
	for offset, more := 0, true; more; offset += index.MaxPage {
		tags, err := r.Tags(ctx, index.BuildOutput, offset, index.MaxPage)
		if err != nil {
			return nil, roots, err
		}
		more = len(tags) == index.MaxPage
		for _, t := range tags {
			if t.Allocated < s.least { // the largest come first
				more = false
				break
			}
			if evidence[t.Rule].marker == "" {
				continue
			}
			c := candidate{path: t.Path, rule: t.Rule, project: owners[t.Project], allocated: t.Allocated}
			switch {
			case c.project.Path == "":
				c.reason = heldNoProject
			case t.Incomplete:
				c.reason = heldIncomplete
			}
			in[t.Dir] = len(found)
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		return nil, roots, nil
	}
	// A repository inside, such as an editable package in a virtual environment, can be the only copy of someone's work.
	repository := func(dir int64, name string) {
		if i, ok := in[dir]; ok && strings.EqualFold(name, ".git") {
			found[i].reason = cmp.Or(found[i].reason, heldRepository)
		}
	}
	if err := r.EachDir(ctx, func(id, parent int64, name string) error {
		repository(parent, name)
		if i, ok := in[parent]; ok {
			in[id] = i
		}
		return nil
	}); err != nil {
		return nil, roots, err
	}
	if err := r.EachUnusual(ctx, math.MaxInt64, func(f index.File) error {
		repository(f.Dir, f.Name)
		return nil
	}); err != nil {
		return nil, roots, err
	}
	return found, roots, nil
}

// holder returns a function that says why a path has to stay in the backups, if it does. Nothing may hold one of
// roots or a project, but can be in them. If a place to keep can't be checked, it holds back every path.
func (k *known) holder(ctx context.Context, cfg *config.Config, roots []string) func(path string) string {
	var places []string
	if cfg.DataDir != "" {
		places = append(places, cfg.DataDir)
	}
	for _, p := range k.places {
		if slices.ContainsFunc(p.why, func(why string) bool { return why != keptProject }) {
			places = append(places, p.path)
		}
	}
	protected, problems, err := plan.Protection(ctx, cfg.Protect.Paths)
	for _, problem := range problems {
		k.notes = append(k.notes, jsonMessage{codeUnprotected, problem})
	}
	kept, unchecked, keptErr := plan.Protection(ctx, places)
	if err != nil || keptErr != nil { // only if ctx was cancelled
		return func(string) string { return heldKept }
	}
	if n := int64(len(unchecked)); n > 0 {
		k.note("%s that diskmap expects to be kept can't be checked. To see which, run: diskmap timemachine", text.Count(n, "place"))
	}

	var whole [][]string
	limited, cancel := context.WithTimeout(ctx, backupLimit)
	defer cancel()
	for _, root := range roots {
		whole = append(whole, plan.Keys(root))
		if to, err := plan.Wait(limited, func() (string, error) { return filepath.EvalSymlinks(root) }); err == nil {
			whole = append(whole, plan.Keys(to))
		}
	}
	for _, p := range k.all {
		whole = append(whole, plan.Keys(p.Path))
	}
	unsure := k.incomplete || len(problems)+len(unchecked) > 0
	return func(path string) string {
		keys := plan.Keys(path)
		switch {
		case protected != nil && protected(path, false) != "":
			return heldProtected
		case unsure, kept != nil && kept(path, false) != "",
			slices.ContainsFunc(whole, func(root []string) bool { return under(keys, root) }):
			return heldKept
		}
		return ""
	}
}

// under reports whether the path with these keys is dir or below it.
func under(dir, path []string) bool {
	return len(dir) <= len(path) && slices.Equal(dir, path[:len(dir)])
}

// isVolume is also true if there is no answer, because then the folder could be one.
func isVolume(ctx context.Context, path string) bool {
	limited, cancel := context.WithTimeout(ctx, backupLimit)
	defer cancel()
	v, err := plan.Wait(limited, func() (mount.Volume, error) { return mount.Lookup(path) })
	return err != nil || v.Mounted
}

// unchanged reports whether path is still a folder with its marker, and no repository was put directly into it.
func unchanged(ctx context.Context, path, marker string) bool {
	limited, cancel := context.WithTimeout(ctx, backupLimit)
	defer cancel()
	names, err := plan.Wait(limited, func() ([]string, error) {
		if st, err := os.Lstat(path); err != nil || !st.IsDir() {
			return nil, cmp.Or(err, fs.ErrInvalid)
		}
		if st, err := os.Lstat(filepath.Join(path, marker)); err != nil || !st.Mode().IsRegular() {
			return nil, cmp.Or(err, fs.ErrInvalid)
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }() // it was only read
		return f.Readdirnames(-1)
	})
	return err == nil && !slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, ".git") })
}

func allocated(all []candidate) (total int64) {
	for _, c := range all {
		total += c.allocated
	}
	return total
}

func (p *printer) suggestions(s *suggestions) {
	if s.index != "" {
		p.WriteString("Index " + text.Clean(s.index) + "\n")
		p.line(2, "Scanned %s", minute(s.finishedAt))
	}
	p.notes(s.notes)
	p.line(0, "Folders of %s or more that you could review for exclusion. %s", text.Size(s.least), suggestNote)
	p.WriteString("\n")

	rows := s.rows
	if !p.all {
		rows = rows[:min(len(rows), topRows)]
	}
	width := 0
	for _, c := range rows {
		width = max(width, ansi.StringWidth(p.shown(c.path)))
	}
	for _, c := range rows {
		_, _ = fmt.Fprintf(p, "  %10s  %s%s project %s, %s\n", text.Size(c.allocated), padded(p.shown(c.path), width),
			c.project.Kind, p.shown(c.project.Path), evidence[c.rule].words)
		if to := p.leadsTo(c.to); to != "" {
			p.WriteString(strings.Repeat(" ", 14) + to)
		}
	}
	if len(rows) == 0 {
		p.line(2, "none")
	}
	if more := int64(len(s.rows) - len(rows)); more > 0 {
		p.WriteString("  and " + text.Count(more, "more folder") + "; `diskmap timemachine --suggest --all` lists all\n")
	}

	p.WriteString("\n")
	p.line(0, "%s", suggestSizes)
	excluded := text.Count(int64(len(s.excluded)), "folder")
	if size := allocated(s.excluded); size > 0 {
		excluded += ", " + text.Size(size)
	}
	p.line(0, "Already excluded: %s", excluded)
	p.leftOut("Not checked", s.unchecked, uncheckedWords)
	p.leftOut("Not suggested", s.notNow, heldWords)
	p.line(0, "%s", suggestChoice)
	p.line(0, "%s", backupSwitch)
}

// leftOut counts the folders by reason, and lists them with --all.
func (p *printer) leftOut(title string, all []candidate, reasons []struct{ code, words string }) {
	var counts []string
	var rows strings.Builder
	for _, reason := range reasons {
		var n int64
		for _, c := range all {
			if c.reason == reason.code {
				n++
				rows.WriteString("  " + p.shown(c.path) + "    " + reason.words + "\n")
			}
		}
		if n > 0 {
			counts = append(counts, text.Count(n, "folder")+" "+reason.words)
		}
	}
	p.line(0, "%s: %s", title, cmp.Or(strings.Join(counts, ", "), "0 folders"))
	if p.all {
		p.WriteString(rows.String())
	}
}
