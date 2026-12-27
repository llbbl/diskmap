package tui

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/index"
)

// Colors only repeat what the text says, because NO_COLOR removes them.
var (
	bold   = lipgloss.NewStyle().Bold(true)
	faint  = lipgloss.NewStyle().Faint(true)
	accent = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Cyan)
	bad    = lipgloss.NewStyle().Foreground(lipgloss.Red)
	levels = map[doctor.Level]lipgloss.Style{
		doctor.OK:      lipgloss.NewStyle().Foreground(lipgloss.Green),
		doctor.Warn:    lipgloss.NewStyle().Foreground(lipgloss.Yellow),
		doctor.Fail:    bad.Bold(true),
		doctor.Unknown: lipgloss.NewStyle().Foreground(lipgloss.Magenta),
	}
)

func (m *model) View() tea.View {
	l := m.layout()
	top := min(m.scroll, max(0, len(l.body)-l.rows))
	if l.focus >= 0 {
		top = max(0, min(l.focus-l.rows/2, len(l.body)-l.rows))
	}
	lines := append(l.head, l.body[top:min(top+l.rows, len(l.body))]...)
	for len(lines) < len(l.head)+l.rows {
		lines = append(lines, "")
	}
	lines = append(lines, l.foot...)
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], m.width, "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}

type layout struct {
	head, body, foot []string
	focus            int // the body line to keep visible, or -1 if the page scrolls instead
	rows             int // screen lines for the body
}

func (m *model) layout() layout {
	l := layout{head: []string{m.tabs(), m.selected()}, focus: -1}
	var hints string
	switch {
	case m.leaving:
		l.body, hints = m.leavingBody(), "esc stay in diskmap"
	case m.asking:
		l.body, hints = m.askingBody()
	case m.help:
		l.body, hints = m.wrap(helpText), "? close  ↑↓ scroll"
	case m.page == browsePage:
		l.body, l.focus, hints = m.browse()
	case m.page == historyPage:
		l.body, l.focus, hints = m.history()
	case m.page == doctorPage:
		l.body, hints = m.doctor(), "? help  r check again  ↑↓ scroll  tab next page  q quit"
	case m.page == importPage:
		l.body, hints = m.importBody()
	default:
		l.body, hints = m.home()
	}
	if m.notice != "" {
		l.foot = m.wrap(m.notice)
		l.foot = l.foot[:min(3, len(l.foot))]
	}
	if s := m.status(); s != "" {
		l.foot = append(l.foot, bold.Render(s))
	}
	l.foot = append(l.foot, faint.Render(hints))

	// On a tiny screen the hints go last, after the header.
	if m.height < len(l.head)+len(l.foot)+1 {
		l.head = nil
	}
	l.foot = l.foot[max(0, len(l.foot)-max(0, m.height-1)):]
	l.rows = max(0, m.height-len(l.head)-len(l.foot))
	return l
}

var pageNames = [pages]string{"Home", "Browse", "History", "Doctor", "Import"}

func (m *model) tabs() string {
	names := make([]string, pages)
	for i, name := range pageNames {
		names[i] = fmt.Sprintf(" %d %s ", i+1, name)
		if page(i) == m.page {
			names[i] = accent.Render(fmt.Sprintf("[%d %s]", i+1, name))
		}
	}
	if all := strings.Join(names, ""); ansi.StringWidth(all) <= m.width {
		return all
	}
	return names[m.page]
}

// selected names the open scan on every page, and says if it is an older one.
func (m *model) selected() string {
	if m.open == nil {
		return faint.Render("No scan open")
	}
	s := "Scan: " + when(m.open.summary) + m.age(m.open.path)
	return s + ", " + clean(strings.Join(m.open.summary.Roots, ", "))
}

func (m *model) age(path string) string {
	switch latest := m.latest(); {
	case latest == nil:
		return "" // unknown while there is no list
	case latest.Path == path:
		return " (latest)"
	}
	return " (older scan)"
}

// status reports the import on every page.
func (m *model) status() string {
	j := m.job
	switch {
	case j == nil || m.page == importPage && !m.help && !m.asking && !m.leaving:
		return ""
	case j.finished && j.err == nil:
		return "Import finished. 5 shows the result."
	case j.finished:
		return "Import ended without a new scan. 5 shows why."
	}
	p := j.progress
	return fmt.Sprintf("Import %s: %s, %s. 5 shows details.", j.phase(), count(p.Files, "file"), p.Elapsed.Round(time.Second))
}

func (j *job) phase() string {
	switch {
	case j.finalizing():
		return "finishing"
	case j.stopping:
		return "stopping"
	case j.progress.Phase == "":
		return "starting"
	}
	return string(j.progress.Phase)
}

func (m *model) home() ([]string, string) {
	var lines []string
	hints := "? help  r refresh  tab next page  q quit"
	if m.listErr != nil {
		lines = append(lines, bad.Render("Problem: ")+errText(m.listErr),
			"Press 4 for Doctor, which says how to fix the setup, or r to try again.", "")
	}
	latest := m.latest()
	if t := m.open; t != nil {
		s := t.summary
		date := when(s)
		if at := scanTime(s); !at.IsZero() {
			date += " (" + humanize.RelTime(at, m.now(), "ago", "from now") + ")"
		}
		missing := "not recorded in this index"
		if s.Missing != nil {
			by := "the scan"
			if s.Source == "gdu" {
				by = "gdu"
			}
			missing = "contents of " + count(s.Missing[index.Unreadable], "folder") + " that " + by + " could not read"
		}
		lines = append(lines, bold.Render("Selected scan"+m.age(t.path)),
			field("Date", date),
			field("Source", clean(s.Source)),
			field("Roots", clean(strings.Join(s.Roots, ", "))),
			field("Allocated", size(s.Allocated)),
			field("Contents", count(s.Files, "file")+" in "+count(s.Dirs, "folder")),
			field("Missing", missing),
			field("Index", clean(t.path)))
		if latest != nil && latest.Path != t.path && latest.err == nil {
			lines = append(lines, "", "The latest scan is from "+when(latest.summary)+". Press o to open it.")
			hints = "? help  o open latest  r refresh  tab next page  q quit"
		}
		return m.wrap(lines...), hints
	}
	switch {
	case m.loading || m.pending != "":
		lines = append(lines, "Loading…")
	case m.listErr != nil:
	case len(m.scans) == 0:
		lines = append(lines, "No scans yet.", "",
			"Press 5 to import a gdu export.", "Press 4 to check the setup first.")
	case latest == nil:
		lines = append(lines, "current.db is missing or doesn't lead to a finished scan.", "Press 3 to choose one of the others.")
	case latest.err != nil:
		lines = append(lines, "The latest scan can't be opened: "+errText(latest.err), "Press 3 to choose another one.")
	default:
		lines = append(lines, "No scan is open. Press o to open the latest one.")
		hints = "? help  o open latest  r refresh  tab next page  q quit"
	}
	return m.wrap(lines...), hints
}

func (m *model) browse() (lines []string, focus int, hints string) {
	t := m.open
	if t == nil {
		return m.wrap("No scan is open.", "Press 3 to choose one, or 5 to import one."), -1, "? help  tab next page  q quit"
	}
	if t.inspect {
		return m.inspect(t.sel), -1, "? help  esc back  ↑↓ scroll  q quit"
	}
	order := "size"
	if t.by == index.ByName {
		order = "name"
	}
	hints = "? help  ↑↓ move  → open  ← back  enter details  s sort (by " + order + ")  q quit"
	rows, at := t.rows()
	for i, r := range rows {
		if i < at-m.height || i > at+m.height {
			lines = append(lines, "") // off the screen
			continue
		}
		mark := "  "
		if i == at {
			mark = "> "
		}
		line := mark + m.entry(r)
		if i == at {
			line = accent.Render(line)
		}
		lines = append(lines, line)
	}
	return lines, at, hints
}

// entry puts the name last, so a long one can't push the numbers off the screen.
func (m *model) entry(r row) string {
	wide := m.width >= 70
	indent := strings.Repeat("  ", min(r.depth, m.width/8))
	if r.note {
		pad := 12
		if wide {
			pad = 42
		}
		return strings.Repeat(" ", min(pad, m.width/4)) + indent + noteText(r.n, m.open.summary)
	}
	e := r.n.Entry
	line := fmt.Sprintf("%10s  ", size(e.Allocated))
	if wide {
		files := ""
		if e.Dir != 0 {
			files = count(e.Files, "file")
		}
		line += fmt.Sprintf("%16s  %-10s  ", files, date(e.Mtime))
	}
	name := clean(e.Name)
	folder := strings.TrimSuffix(name, "/") + "/"
	if e.Missing != "" {
		folder += " (" + missingText(e.Missing) + ")"
	}
	switch {
	case e.Dir == 0:
		return line + indent + "  " + name
	case r.n.open:
		return line + indent + "- " + folder
	}
	return line + indent + "+ " + folder
}

func noteText(n *node, s index.Summary) string {
	switch {
	case n.cancel != nil:
		return "Loading…"
	case n.err != nil:
		return "Can't read this folder. Enter tries again. " + errText(n.err)
	case n.all && n.Missing != "":
		return "Contents missing or incomplete: " + missingText(n.Missing)
	case len(n.kids) > 0:
		return humanize.Comma(int64(len(n.kids))) + " shown. Enter loads more."
	case n.all && n.parent == nil:
		return "This scan has no folders."
	case n.all && s.Scope != nil:
		return "This folder is empty."
	case n.all && s.Missing != nil:
		return "Nothing recorded here: empty, or left out by gdu"
	case n.all:
		return "Nothing recorded here: empty, or not readable during the scan"
	}
	return "Not loaded. Enter loads it."
}

func missingText(r index.Reason) string {
	switch r {
	case index.Unreadable:
		return "could not be read"
	case index.Vanished:
		return "disappeared during the scan"
	case index.Excluded:
		return "excluded from the scan"
	case index.OtherFilesystem:
		return "on another filesystem"
	case index.Virtual:
		return "virtual filesystem"
	case index.Placeholder:
		return "only in the cloud"
	case index.Duplicate:
		return "indexed under its other path"
	}
	return clean(string(r))
}

func (m *model) inspect(n *node) []string {
	kind, modified := "file, link or other item", "unknown"
	if !n.Mtime.IsZero() {
		modified = n.Mtime.Format("2006-01-02 15:04:05")
	}
	lines := []string{bold.Render(clean(n.Name)), ""}
	if n.Dir != 0 {
		kind = "folder"
	}
	lines = append(lines, field("Kind", kind), field("Allocated", size(n.Allocated)), field("Size", size(n.Size)))
	if n.Dir != 0 {
		lines = append(lines, field("Contents", count(n.Files, "file")), field("Newest file", modified))
		if n.Missing != "" {
			lines = append(lines, field("Missing", missingText(n.Missing)))
		}
	} else {
		lines = append(lines, field("Modified", modified))
	}
	return m.wrap(append(lines, field("Path", clean(n.path())))...)
}

func (m *model) history() (lines []string, focus int, hints string) {
	hints = "? help  ↑↓ move  enter open  r refresh  tab next page  q quit"
	switch {
	case m.listErr != nil:
		return m.wrap(bad.Render("Problem: ")+errText(m.listErr), "Press 4 for Doctor, or r to try again."), -1, hints
	case m.loading && len(m.scans) == 0:
		return []string{"Loading…"}, -1, hints
	case len(m.scans) == 0:
		return m.wrap("No scans yet.", "Press 5 to import a gdu export."), -1, hints
	}
	for i, s := range m.scans {
		var tags string
		if s.Current {
			tags += " (latest)"
		}
		if m.open != nil && m.open.path == s.Path {
			tags += " (open)"
		}
		if m.pending == s.Path {
			tags += " (opening…)"
		}
		line := fmt.Sprintf("%-16s  %10s", when(s.summary), size(s.summary.Allocated)) + tags
		if s.err != nil {
			line = "Can't be read" + tags
		}
		if i != m.cursor {
			lines = append(lines, "  "+line)
			continue
		}
		focus = len(lines)
		lines = append(lines, accent.Render("> "+line))
		details := []string{errText(s.err)}
		if s.err == nil {
			details = []string{
				clean(s.summary.Source) + ", " + count(s.summary.Files, "file") + " in " + count(s.summary.Dirs, "folder"),
				clean(strings.Join(s.summary.Roots, ", ")),
			}
		}
		for _, d := range append(details, clean(filepath.Base(s.Path))) {
			lines = append(lines, "    "+d)
		}
	}
	return lines, focus, hints
}

func (m *model) doctor() []string {
	var lines []string
	switch {
	case m.checking:
		lines = append(lines, "Checking the setup… This can take several seconds and changes nothing.", "")
	case m.findings != nil:
		lines = append(lines, "Checked at "+m.checkedAt.Format("15:04:05")+".", "")
	}
	for _, f := range m.findings {
		lines = append(lines, levels[f.Level].Render(fmt.Sprintf("%-8s", f.Level))+clean(f.Subject)+": "+clean(f.Message))
		if f.Fix != "" {
			lines = append(lines, "         "+clean(f.Fix))
		}
	}
	return m.wrap(lines...)
}

func (m *model) importBody() (lines []string, hints string) {
	switch j, f := m.job, m.form; {
	case j != nil && j.finished:
		hints = "? help  n another import  tab next page  q quit"
		if j.err == nil {
			hints = "? help  o open it  n another import  tab next page  q quit"
		}
		return m.wrap(j.outcome()...), hints
	case j != nil:
		hints = "? help  x stop  1-4 other pages  q quit"
		if j.stopping || j.finalizing() {
			hints = "? help  1-4 other pages  q quit"
		}
		return m.wrap(j.details()...), hints
	case f.plan != nil:
		return m.wrap(bold.Render("Import this export?"), "",
			field("Export", clean(f.plan.Path)),
			field("Size", size(f.plan.size)),
			field("Modified", f.plan.modified.Format("2006-01-02 15:04")),
			field("Into", clean(f.plan.DataDir)), "",
			"This adds a new index there and makes it the latest. Earlier ones are kept."), "y start  esc change the path  ? help"
	default:
		lines = []string{"Path of a gdu export, made with: gdu -n -x -o scan.json <folder>", "", accent.Render("> " + clean(f.path) + "_")}
		if f.checking {
			lines = append(lines, "", "Checking…")
		}
		if f.err != nil {
			lines = append(lines, "", bad.Render("Problem: ")+errText(f.err))
		}
		return m.wrap(lines...), "enter check  ctrl+u clear  esc home  tab next page  ctrl+c quit"
	}
}

func (j *job) details() []string {
	p := j.progress
	state := "Reading the export."
	switch {
	case j.finalizing() && j.stopping:
		state = "The request to stop came too late. The import is finishing and will complete."
	case j.finalizing():
		state = "Finishing: folder totals, SQLite indexes, then publishing. This part can't be stopped."
	case j.stopping:
		state = "Stopping safely…"
	case p.Phase == "":
		state = "Starting…"
	}
	read := size(p.InputBytes)
	if p.InputSize > 0 {
		read += fmt.Sprintf(" of %s (%d%%)", size(p.InputSize), p.InputBytes*100/p.InputSize)
	}
	return []string{bold.Render(state), "",
		field("Export", clean(j.Path)),
		field("Into", clean(j.DataDir)),
		field("Elapsed", p.Elapsed.Round(time.Second).String()),
		field("Export read", read),
		field("Found", count(p.Files, "file")+" in "+count(p.Dirs, "folder")),
		field("Allocated", size(p.Allocated)+", counting every hard link"),
		field("Missing", "contents of "+count(p.Warnings, "folder")+" that gdu could not read"),
	}
}

func (m *model) askingBody() ([]string, string) {
	if m.job.finalizing() {
		return m.wrap(bold.Render("The import is finishing and can't be stopped now."), "",
			"x    quit as soon as it is done", "esc  stay in diskmap"), "x quit when done  esc stay"
	}
	return m.wrap(bold.Render("An import is running."), "",
		"x    stop it safely and quit. The earlier scans stay as they are", "esc  stay and let it run"), "x stop and quit  esc stay"
}

func (m *model) leavingBody() []string {
	state := "Stopping the import safely."
	if m.job.finalizing() {
		state = "The import is finishing and can't be stopped now."
	}
	return m.wrap(bold.Render(state), "", "diskmap quits as soon as it has ended.")
}

const helpText = `Everywhere
  1-5, tab, shift+tab  change page
  r                    refresh the list of scans, such as after a CLI import
  esc                  back, then Home
  q, ctrl+c            quit
Home
  o                    open the latest scan
Browse
  ↑ ↓ j k              move. pgup, pgdown, home and end also work
  → l enter            open a folder
  ← h backspace        close a folder, or go to the one it is in
  enter                show the details of a file, or load more
  i                    show the details of a file or folder
  s                    sort by size or name
History
  enter                open the selected scan
Doctor
  r                    check again
Import
  enter, then y        check the path, then start
  x                    stop a running import
  o, n                 open the result, or import another

Sizes are the space allocated on disk. A file with several hard links counts once in each folder's total.
While you type a path, letters and digits go into it. Use tab, esc or ctrl+c.`

// wrap splits texts into lines that fit the screen.
func (m *model) wrap(texts ...string) []string {
	wrapped := ansi.Wrap(strings.Join(texts, "\n"), max(1, m.width), "/-")
	return strings.Split(wrapped, "\n")
}

func field(name, value string) string { return fmt.Sprintf("%-12s %s", name, value) }

// clean makes s safe to show on one line. Everything that isn't printable is escaped, such
// as control characters, invalid UTF-8 and characters that change the text direction.
func clean(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[0])
		case strconv.IsPrint(r), unicode.Is(unicode.Zs, r):
			b.WriteRune(r)
		default:
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		}
		s = s[n:]
	}
	return b.String()
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	// Joined errors are on separate lines.
	return clean(strings.ReplaceAll(err.Error(), "\n", "; "))
}

func size(n int64) string { return humanize.IBytes(uint64(max(0, n))) }

func count(n int64, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return humanize.Comma(n) + " " + noun
}

func unreadable(n int64) string {
	return "Missing: the contents of " + count(n, "folder") + " that gdu could not read."
}

func date(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Format("2006-01-02")
}

func scanTime(s index.Summary) time.Time {
	if !s.FinishedAt.IsZero() {
		return s.FinishedAt
	}
	return s.StartedAt
}

func when(s index.Summary) string {
	at := scanTime(s)
	if at.IsZero() {
		return "date unknown"
	}
	return at.Format("2006-01-02 15:04")
}
