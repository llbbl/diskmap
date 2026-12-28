package tui

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// comparison is two scans side by side. History shows it instead of the list.
type comparison struct {
	cancel   context.CancelFunc // called when the comparison is dropped
	old, new diff.Input         // with the files that were read, once there is a result
	home     string
	reading  sync.Mutex // held while the indexes are open

	// The rest belongs to the UI loop.
	result *diff.Comparison // nil until both are compared
	err    error
	rows   map[diff.Selection][]diff.Row // that are loaded
	at     place
	skip   int // lines of the selected block that are scrolled past, if it doesn't fit
}

// place is where the cursor can be: a row, the title of a section at -1, or what comes after its
// last loaded row. What is above the sections is in diff.All.
type place struct {
	section diff.Selection
	row     int
}

var header = place{diff.All, -1}

type comparedMsg struct {
	comparison *comparison
	result     *diff.Comparison
	err        error
}

// target is a folder to show once the scan it is in is open.
type target struct {
	dir     int64
	path    string // of dir
	open    bool   // show what is in it, too
	summary index.Summary
}

// ended is when the scan ended, or else when its index was started.
func (s scan) ended() time.Time {
	if end := s.summary.FinishedAt; !end.IsZero() {
		return end
	}
	return index.NameTime(s.Path)
}

// marked reports whether s is the scan that was marked, and not another one at its path.
func (m *model) marked(s scan) bool {
	return m.mark != nil && s.err == nil && s.Path == m.mark.Path && index.SameFile(s.file, m.mark.file)
}

// pick marks the scan at the cursor, or compares it with the marked one.
func (m *model) pick() tea.Cmd {
	if m.cursor >= len(m.scans) {
		return nil
	}
	s := m.scans[m.cursor]
	switch {
	case s.err != nil:
		m.notice = "This scan can't be compared: " + errText(s.err)
		return nil
	case m.mark == nil:
		m.mark = &s
		return nil
	case m.marked(s):
		m.mark = nil
		return nil
	}
	before, after := *m.mark, s
	// If the times are equal, the order is that of the list, with the latest scan last.
	if c := cmp.Compare(before.ended().Unix(), after.ended().Unix()); c > 0 ||
		c == 0 && (before.Current || !after.Current && before.Path > after.Path) {
		before, after = after, before
	}
	return m.compare(diff.Input{Path: before.Path, File: before.file}, diff.Input{Path: after.Path, File: after.file})
}

func (m *model) compare(before, after diff.Input) tea.Cmd {
	m.dropComparison()
	m.openFrom = homePage // a scan that is still being opened must not lead away from here
	m.scroll = 0
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/" // which leaves paths as they are
	}
	ctx, cancel := context.WithCancel(context.Background())
	v := &comparison{cancel: cancel, old: before, new: after, home: home}
	m.comparison = v
	return func() tea.Msg {
		v.reading.Lock()
		defer v.reading.Unlock()
		if err := ctx.Err(); err != nil {
			return comparedMsg{v, nil, err}
		}
		c, err := diff.OpenFiles(ctx, before, after)
		return comparedMsg{v, c, err}
	}
}

// dropComparison stops a comparison. Quitting waits until its indexes are closed.
func (m *model) dropComparison() {
	v := m.comparison
	if v == nil {
		return
	}
	m.comparison = nil
	m.forgetTarget()
	m.stop(v.cancel, &v.reading)
}

// stop cancels what holds running while it works. Quitting waits until that has ended.
func (m *model) stop(cancel context.CancelFunc, running *sync.Mutex) {
	cancel()
	m.closing.Go(func() {
		running.Lock()
		defer running.Unlock()
	})
}

// forgetTarget stops opening a scan for a folder in it.
func (m *model) forgetTarget() {
	if m.target != nil {
		m.opening++
		m.pending, m.target = "", nil
	}
}

func (m *model) compared(msg comparedMsg) {
	v := msg.comparison
	if v != m.comparison {
		return
	}
	if v.err = msg.err; v.err == nil {
		v.show(msg.result)
	}
}

func (v *comparison) show(c *diff.Comparison) {
	v.result, v.rows, v.at, v.skip = c, map[diff.Selection][]diff.Row{}, header, 0
	v.old.File, v.new.File = c.OldFile, c.NewFile
	for _, s := range diff.Sections {
		v.err = cmp.Or(v.err, v.load(s, firstRows))
	}
}

func (v *comparison) load(s diff.Selection, limit int) error {
	rows, err := v.result.Page(s, len(v.rows[s]), limit)
	v.rows[s] = append(v.rows[s], rows...)
	return err
}

// places lists where the cursor can be, and the position where it is.
func (v *comparison) places() (places []place, at int) {
	places = append(places, header)
	for _, s := range diff.Sections {
		if v.result.Title(s) == "" {
			continue
		}
		last := len(v.rows[s])
		if v.result.More(s, last) == "" {
			last--
		}
		for i := -1; i <= last; i++ {
			if s == v.at.section && i <= v.at.row {
				at = len(places)
			}
			places = append(places, place{s, i})
		}
	}
	return places, at
}

func (m *model) compareKey(key string) tea.Cmd {
	v := m.comparison
	switch key {
	case "esc":
		m.dropComparison()
		m.scroll = 0
		return nil
	case "x":
		if v.result == nil || v.err != nil {
			return m.compare(v.new, v.old)
		}
		m.forgetTarget()
		v.old, v.new = v.new, v.old
		v.show(v.result.Swapped())
		return nil
	}
	if v.result == nil || v.err != nil {
		m.scrollBy(key)
		return nil
	}
	places, at := v.places()
	v.at = places[at]
	_, from, to := m.compareLines()
	if m.scrollIn(key, &v.skip, to-from) {
		return nil
	}
	if to, ok := move(key, at, len(places), m.pageStep()); ok {
		if to != at {
			v.at, v.skip = places[to], 0
		}
		return nil
	}
	if key != "enter" || v.at.row < 0 {
		return nil
	}
	v.skip = 0
	if rows := v.rows[v.at.section]; v.at.row < len(rows) {
		return m.showRow(rows[v.at.row])
	}
	v.err = v.load(v.at.section, pageSize)
	return nil
}

// showRow shows the folder of a row in Browse, in the new scan if it is there.
func (m *model) showRow(row diff.Row) tea.Cmd {
	v := m.comparison
	in, to := v.new, &target{row.NewDir, row.Path, row.FilesOnly, v.result.New}
	if row.NewDir == 0 {
		in, to = v.old, &target{row.OldDir, row.Path, row.FilesOnly, v.result.Old}
	}
	if m.open == nil || m.open.path != in.Path || !index.SameFile(m.open.reader.File(), in.File) || !to.in(m.open.reader) {
		return m.openFile(in, to)
	}
	return m.reveal(goal{dir: to.dir, path: to.path, open: to.open}, historyPage)
}

// in reports whether r has the scan of the target. The file alone doesn't tell, because a new one
// can get the inode number of one that was deleted.
func (t *target) in(r *index.Reader) bool { return reflect.DeepEqual(r.Summary(), t.summary) }

// half is how many lines are visible on each side of the cursor, whatever else is on the screen.
func (m *model) half() int { return max(0, m.height-8) / 2 }

// scrollIn moves inside the selected block as long as it has lines in that direction that don't fit.
func (m *model) scrollIn(key string, skip *int, lines int) bool {
	hidden := max(0, lines-2*m.half()-1)
	*skip = min(*skip, hidden)
	switch {
	case key == "home" || key == "g" || key == "pgup":
		*skip = 0 // the cursor may be on the first block already
		return false
	case (key == "down" || key == "j") && *skip < hidden:
		*skip++
	case (key == "up" || key == "k") && *skip > 0:
		*skip--
	default:
		return false
	}
	return true
}

// focus returns the line to keep visible for a selected block.
func (m *model) focus(skip, from, to int) int {
	skip = min(skip, to-from-1)
	return from + skip + min((to-from-skip)/2, m.half())
}

func (m *model) compareView() (lines []string, focus int, hints string) {
	v := m.comparison
	hints = "esc history  ↑↓ move  enter show in Browse  x swap  r compare again  ? help  q quit"
	switch {
	case errors.Is(v.err, index.ErrReplaced):
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to compare what is there now, or esc for the list of scans."), -1, hints
	case v.err != nil:
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to try again, or esc for the list of scans."), -1, hints
	case v.result == nil:
		return m.wrap("Reading and comparing both scans… This can take a while. Esc stops it.", "",
			"Old scan: "+clean(filepath.Base(v.old.Path)), "New scan: "+clean(filepath.Base(v.new.Path))), -1, "esc stop  ? help  tab next page  q quit"
	case m.target != nil:
		hints = "Opening the scan that has this folder…"
	}
	lines, from, to := m.compareLines()
	return lines, m.focus(v.skip, from, to), hints
}

// compareLines returns the whole page, and which of its lines are selected.
func (m *model) compareLines() (lines []string, from, to int) {
	v := m.comparison
	places, at := v.places()
	add := func(p place, block []string) {
		selected := p == places[at]
		if selected {
			from, to = len(lines), len(lines)+len(block)
		}
		lines = append(lines, withCursor(block, selected, p.row < 0 && p != header)...)
	}
	add(header, m.compareHeader())
	for _, s := range diff.Sections {
		title := v.result.Title(s)
		if title == "" {
			continue
		}
		lines = append(lines, "")
		add(place{s, -1}, m.indent(0, title))
		for i, row := range v.rows[s] {
			add(place{s, i}, m.compareRow(row, place{s, i} == places[at]))
		}
		if more := v.result.More(s, len(v.rows[s])); more != "" {
			add(place{s, len(v.rows[s])}, m.indent(2, more+". Enter loads more."))
		}
	}
	return lines, from, to
}

func (m *model) compareHeader() (lines []string) {
	v, c := m.comparison, m.comparison.result
	add := func(n int, line string) { lines = append(lines, m.indent(n, clean(line))...) }
	side := func(name string, in diff.Input, s index.Summary) {
		add(0, name+" scan: "+filepath.Base(in.Path))
		add(2, diff.About(s))
		for _, root := range s.Roots {
			add(2, "Root "+text.Short(v.home, root))
		}
	}
	side("Old", v.old, c.Old)
	side("New", v.new, c.New)
	for _, w := range c.Warnings {
		add(0, "Warning: "+diff.Explain(w))
	}
	for _, line := range c.NotCompared(v.home) {
		add(0, line)
	}
	left, right := limits(c.Old), limits(c.New)
	if !slices.Equal(left, right) {
		add(0, "The scans describe their coverage differently:")
	}
	for _, line := range left {
		if !slices.Contains(right, line) {
			add(2, "Old scan, "+line)
		}
	}
	for _, line := range right {
		if !slices.Contains(left, line) {
			add(2, "New scan, "+line)
		}
	}
	add(0, "")
	add(0, "Overall change")
	for _, r := range c.Roots {
		add(0, "  "+r.Line(v.home))
	}
	if doubt := c.Doubt(); doubt != "" {
		add(2, doubt)
	}
	add(0, "")
	for _, line := range c.States() {
		add(0, line)
	}
	add(0, diff.Note)
	return lines
}

// limits is coverage with the name of the field in every line, so that each stands on its own.
func limits(s index.Summary) []string {
	var name string
	lines := coverage(s)
	for i, line := range lines {
		// This undoes field.
		if label := strings.TrimSpace(line[:nameWidth]); label != "" {
			name = strings.ToLower(label)
		}
		lines[i] = name + ": " + line[nameWidth+1:]
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

// compareRow is one line, and the evidence below it if the row is selected.
func (m *model) compareRow(row diff.Row, selected bool) []string {
	home := m.comparison.home
	line := clean(row.Line(home))
	if !selected {
		if row.Incomplete {
			line += " (size is a minimum)"
		}
		return []string{line}
	}
	lines := m.inFull(line, clean(row.Place(home)))
	for _, line := range row.Evidence() {
		lines = append(lines, m.indent(13, clean(line))...)
	}
	return lines
}
