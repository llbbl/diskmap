package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
)

// firstRows is how many rows of each section are shown until the user wants more.
const firstRows = 10

// Unused loads last, because it asks Spotlight, which can be slow.
var (
	shownSections = []report.Section{report.Stale, report.Unclear, report.Caches, report.Unused, report.Review}
	loadSections  = []report.Section{report.Stale, report.Unclear, report.Caches, report.Review, report.Unused}
	fileSections  = []report.Section{report.LargeFiles}
)

// reports is the report on the open scan, or the list of its large old files. Commands take turns
// using it, off the UI loop.
type reports struct {
	ctx      context.Context // ends when the report is dropped
	cancel   context.CancelFunc
	path     string      // of the index
	file     fs.FileInfo // that Browse has open, because rows lead there by folder ID
	home     string
	lastUsed report.LastUsed
	days     int64   // since the last change of a file in the list
	ages     []int64 // that days can be, nil in the report

	mu       sync.Mutex
	report   *report.Report // guarded by mu, nil until the first command opens it
	problems []string       // guarded by mu, about protected paths that could not be checked

	// The rest belongs to the UI loop.
	shown, loads []report.Section
	about        []string // nil until the report is open
	err          error    // why it can't be opened
	sections     map[report.Section]*section
	at           spot
	skip         int // lines of the selected block that are scrolled past, if it doesn't fit
}

// section holds the rows that are loaded so far, and what was true after loading them.
type section struct {
	title        string // empty until the first rows are there
	above, below []string
	rows         []report.Row
	more         string // what is not loaded, empty if nothing
	loading      bool
	err          error
}

// spot is where the cursor can be: a row, the title of a section at -1, what comes after its
// last row, or the top of the page.
type spot struct {
	section report.Section
	row     int
}

// top can be reached, because on a small screen the page only scrolls with the cursor.
var top = spot{-1, -1}

type reportMsg struct {
	reports *reports
	id      report.Section
	about   []string
	section
}

// loadReport starts over with the report on the open scan.
func (m *model) loadReport() tea.Cmd {
	m.dropReport()
	if m.open == nil {
		return nil
	}
	m.report = m.newReports()
	m.report.shown, m.report.loads = shownSections, loadSections
	return m.report.next()
}

// loadFiles starts over with the list of large old files. The report stays as it is behind it.
func (m *model) loadFiles() tea.Cmd {
	m.dropFiles()
	m.scroll = 0
	v := m.newReports()
	m.files = v
	v.shown, v.loads = fileSections, fileSections
	c, err := m.open.reader.Classification()
	v.days, v.ages = cmp.Or(m.days, c.Rules.NASAfterDays), report.Windows(c.Rules.NASAfterDays)
	v.err = cmp.Or(v.err, err)
	return v.next()
}

func (m *model) newReports() *reports {
	ctx, cancel := context.WithCancel(context.Background())
	v := &reports{ctx: ctx, cancel: cancel, path: m.open.path, file: m.open.reader.File(), lastUsed: m.lastUsed,
		sections: map[report.Section]*section{}, at: top}
	v.home, v.err = os.UserHomeDir()
	return v
}

func (m *model) dropReport() {
	m.dropFiles()
	m.end(m.report)
	m.report = nil
}

func (m *model) dropFiles() {
	m.end(m.files)
	m.files = nil
}

// end stops what a report is doing and closes it after that. This isn't a tea.Cmd, because those
// may never run if the program ends right now.
func (m *model) end(v *reports) {
	if v == nil {
		return
	}
	v.cancel()
	m.closing.Go(func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.report != nil {
			_ = v.report.Close() // it was only read
		}
	})
}

// next loads the first rows of a section that has none yet.
func (v *reports) next() tea.Cmd {
	if v.err != nil {
		return nil
	}
	for _, s := range v.loads {
		if v.sections[s] == nil {
			v.sections[s] = &section{}
			return v.load(s, firstRows)
		}
	}
	return nil
}

func (v *reports) load(id report.Section, limit int) tea.Cmd {
	s := v.sections[id]
	s.loading, s.err = true, nil
	offset := len(s.rows)
	return func() tea.Msg {
		msg := reportMsg{reports: v, id: id}
		msg.err = v.read(&msg, offset, limit)
		return msg
	}
}

func (v *reports) read(msg *reportMsg, offset, limit int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	// Nothing closes what a command opens after the report was dropped.
	if err := v.ctx.Err(); err != nil {
		return err
	}
	if v.report == nil {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		protected, problems, err := moves.Protection(v.ctx, cfg.Protect.Paths)
		if err != nil {
			return err
		}
		req := report.Request{Path: v.path, File: v.file, Home: v.home, Rules: cfg.Rules, LastUsed: v.lastUsed, Protected: protected}
		if v.ages != nil {
			req.Files = &report.FileSearch{Days: v.days, Destinations: cfg.Destinations}
		}
		if v.report, err = report.Open(v.ctx, req); err != nil {
			return err
		}
		v.problems = problems
	}
	r := v.report
	msg.about = append([]string{r.About()}, v.problems...)
	if r.RulesChanged {
		msg.about = append(msg.about, report.RulesNote, "  "+classify.Command(v.path))
	}
	rows, err := r.Page(v.ctx, msg.id, offset, limit)
	if err == nil {
		err = r.Estimate(v.ctx, msg.id)
	}
	if err != nil {
		rows = nil
	}
	msg.rows, msg.more = rows, r.More(msg.id, offset+len(rows))
	msg.title, msg.above, msg.below = r.Text(msg.id)
	return err
}

func (m *model) reported(msg reportMsg) tea.Cmd {
	v := msg.reports
	if v != m.report && v != m.files {
		return nil
	}
	if msg.about == nil {
		v.err = msg.err
		if errors.Is(msg.err, index.ErrReplaced) {
			return m.refresh() // opens the file that is there now, in Browse too
		}
		return nil
	}
	v.about = msg.about
	msg.rows = append(v.sections[msg.id].rows, msg.rows...)
	*v.sections[msg.id] = msg.section
	if msg.id == v.at.section {
		v.skip = 0 // another block can be where the cursor is
	}
	return v.next()
}

// spots lists where the cursor can be once the report is open, and the position where it is.
func (v *reports) spots() (spots []spot, at int) {
	spots = append(spots, top)
	for _, id := range v.shown {
		s := v.sections[id]
		if !s.shown(id) {
			continue
		}
		last := len(s.rows)
		if s.more == "" && s.err == nil {
			last--
		}
		for i := -1; i <= last; i++ {
			if id == v.at.section && i <= v.at.row {
				at = len(spots)
			}
			spots = append(spots, spot{id, i})
		}
	}
	return spots, at
}

// shown leaves out what is not loaded, and unclear build output if there is none.
func (s *section) shown(id report.Section) bool {
	return s != nil && s.title != "" && (id != report.Unclear || len(s.rows) > 0 || s.err != nil)
}

func (m *model) reportKey(key string) (done bool, cmd tea.Cmd) {
	v := cmp.Or(m.files, m.report)
	switch {
	case key == "a": // also without an open scan
		return true, m.loadPlans("")
	case key == "m":
		m.scroll = 0
		return true, m.loadMoved("")
	case m.files != nil && (key == "esc" || key == "f"):
		m.dropFiles()
		m.scroll = 0
		return true, nil
	case v == nil || v.err != nil:
		return false, nil
	case key == "p":
		return true, m.loadPreview(map[string]bool{})
	case key == "f":
		return true, m.loadFiles()
	case key == "d" && m.files != nil:
		m.days = v.ages[(slices.Index(v.ages, v.days)+1)%len(v.ages)]
		return true, m.loadFiles()
	case v.about == nil:
		return false, nil
	}
	spots, at := v.spots()
	v.at = spots[at]
	_, from, to := m.reportLines(v)
	if m.scrollIn(key, &v.skip, to-from) {
		return true, nil
	}
	if to, ok := move(key, at, len(spots), m.pageStep()); ok {
		if to != at {
			v.at, v.skip = spots[to], 0
		}
		return true, nil
	}
	if key != "enter" || v.at.row < 0 {
		return false, nil
	}
	s := v.sections[v.at.section]
	if v.at.row < len(s.rows) {
		row := s.rows[v.at.row]
		if row.Section == report.LargeFiles {
			return true, m.reveal(goal{dir: row.Dir, path: filepath.Dir(row.Path), file: filepath.Base(row.Path)}, reportsPage)
		}
		return true, m.reveal(goal{dir: row.Dir, path: row.Path, open: row.FilesOnly}, reportsPage)
	}
	if s.loading {
		return true, nil
	}
	v.skip = 0
	return true, v.load(v.at.section, pageSize)
}

func (m *model) reports() (lines []string, focus int, hints string) {
	if m.applying != nil {
		return m.applyView()
	}
	if m.moved != nil {
		return m.movedView()
	}
	if m.preview != nil {
		return m.previewView()
	}
	v, back := cmp.Or(m.files, m.report), ""
	hints = "? help  enter Browse  f large files  p plan  a saved  m moved  r again  q quit"
	if m.files != nil {
		back = "esc report  "
		hints = back + "↑↓ move  enter show in Browse  d next age  r again  ? help  q quit"
	}
	switch {
	case v == nil && m.pending != "":
		return []string{"Loading…"}, -1, hints
	case v == nil:
		return m.wrap("No scan is open.", "Press 4 to choose one, or 6 to make one."), -1, "? help  a saved plans  m moved folders  tab next page  q quit"
	case errors.Is(v.err, index.ErrUnclassified) && m.classifies(v.path):
		return m.wrap("This scan is being classified. The report is here after that."), -1, back + "? help  tab next page  q quit"
	case errors.Is(v.err, index.ErrUnclassified):
		return m.wrap("This scan is not classified yet, so there is nothing to report. Browse still shows all of it.", "",
			"To classify it, run: "+clean(classify.Command(v.path)), "Then press r."), -1, back + "? help  r try again  tab next page  q quit"
	case v.err != nil:
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to try again, or 5 for Doctor."), -1, back + "? help  r try again  tab next page  q quit"
	case v.about == nil && m.files != nil:
		return m.wrap("Large files not modified for more than " + count(v.days, "day") + ": reading the scan and checking when they were last used… This can take several seconds."),
			-1, back + "d next age  ? help  tab next page  q quit"
	case v.about == nil:
		return []string{"Reading the scan…"}, -1, hints
	}
	lines, from, to := m.reportLines(v)
	return lines, m.focus(v.skip, from, to), hints
}

// reportLines returns the whole page, and which of its lines are selected. The notes of a section
// belong to the block before them, so that the cursor reaches them.
func (m *model) reportLines(v *reports) (lines []string, from, to int) {
	spots, at := v.spots()
	sel := spots[at]
	add := func(at spot, block []string) {
		if at == sel {
			from, to = len(lines), len(lines)+len(block)
		}
		lines = append(lines, withCursor(block, at == sel, at.row < 0 && at != top)...)
	}
	note := report.SizeNote
	if v.ages != nil {
		note = report.FilesNote
	}
	var about []string
	for _, line := range append(slices.Clone(v.about), note) {
		about = append(about, m.indent(0, clean(line))...)
	}
	add(top, about)
	for _, id := range v.shown {
		s := v.sections[id]
		if !s.shown(id) {
			if id == report.Unused {
				lines = append(lines, "")
				lines = append(lines, m.indent(2, "User data that may be unused: checking when large files were last used… This can take several seconds.")...)
			}
			continue
		}
		lines = append(lines, "")
		blocks := [][]string{m.indent(0, clean(s.title))}
		notes := func(notes []string) {
			last := &blocks[len(blocks)-1]
			for _, note := range notes {
				*last = append(*last, m.indent(4, clean(note))...)
			}
		}
		notes(s.above)
		for i, row := range s.rows {
			blocks = append(blocks, m.reportRow(row, spot{id, i} == sel))
		}
		if s.err != nil || s.more != "" {
			blocks = append(blocks, m.indent(2, s.rest()))
		}
		notes(s.below)
		for i, block := range blocks {
			add(spot{id, i - 1}, block)
		}
	}
	return lines, from, to
}

// withCursor puts the cursor before a block if it is selected, or else the space for it.
func withCursor(block []string, selected, title bool) (lines []string) {
	for i, line := range block {
		switch {
		case i == 0 && selected:
			line = accent.Render("> " + line)
		case i == 0 && title:
			line = bold.Render("  " + line)
		default:
			line = "  " + line
		}
		lines = append(lines, line)
	}
	return lines
}

func (s *section) rest() string {
	switch {
	case s.loading:
		return "Loading…"
	case s.err != nil:
		return "Can't read more rows. Enter tries again. " + errText(s.err)
	}
	return s.more + ". Enter loads more."
}

// reportRow is one line, and the evidence below it if the row is selected.
func (m *model) reportRow(row report.Row, selected bool) []string {
	amount := size(row.Allocated)
	if row.Incomplete {
		amount = "≥ " + amount
	}
	line := fmt.Sprintf("%11s  ", amount)
	if age := row.Age(); age != "" {
		line += fmt.Sprintf("%-14s  ", age)
	}
	if row.Protected != "" {
		line += "protected  "
	}
	place := clean(row.Place(m.report.home))
	if !selected {
		return []string{line + place}
	}
	lines := append(m.inFull(line+place, place), m.indent(13, clean(row.Explanation))...)
	if row.Command != "" {
		lines = append(lines, m.indent(13, "Command: "+clean(row.Command))...)
		lines = append(lines, m.indent(13, report.CommandNote)...)
	}
	return lines
}

// inFull returns the line of a selected row, and its place below if the screen cuts that off.
func (m *model) inFull(line, place string) []string {
	lines := []string{line}
	if ansi.StringWidth(line)+2 > m.width {
		lines = append(lines, m.indent(13, place)...)
	}
	return lines
}

// indent wraps text to lines that fit the screen after n spaces and the cursor.
func (m *model) indent(n int, text string) []string {
	n = min(n, m.width/5)
	space := strings.Repeat(" ", n)
	lines := strings.Split(ansi.Wrap(text, max(1, m.width-n-2), "/-"), "\n")
	for i := range lines {
		lines[i] = space + lines[i]
	}
	return lines
}
