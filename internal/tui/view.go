package tui

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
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
	var estimates bool
	switch {
	case m.leaving:
		l.body, hints = m.leavingBody(), "esc stay in diskmap  ctrl+c close the viewer now"
	case m.asking:
		l.body, hints = m.askingBody()
	case m.help:
		l.body, hints = m.wrap(helpText), "? close  ↑↓ scroll"
	case m.page == browsePage:
		l.body, l.focus, hints = m.browse()
		estimates = true
	case m.page == reportsPage:
		l.body, l.focus, hints = m.reports()
	case m.page == historyPage:
		l.body, l.focus, hints = m.history()
	case m.page == doctorPage:
		l.body, hints = m.doctor(), "? help  r check again  ↑↓ scroll  tab next page  q quit"
	case m.page == newPage:
		l.body, hints = m.newBody()
	default:
		l.body, hints = m.home()
	}
	if m.notice != "" {
		l.foot = m.wrap(m.notice)
		l.foot = l.foot[:min(3, len(l.foot))]
	}
	for _, s := range []string{m.status(), m.runStatus()} {
		if s != "" {
			l.foot = append(l.foot, bold.Render(s))
		}
	}
	if m.moveMode { // next to the hints, because a small screen cuts the lines above
		line := "Move mode is on."
		if m.yMoves() {
			line = "Move mode on: y deletes originals."
		}
		l.foot = append(l.foot, bold.Render(line))
	}
	l.foot = append(l.foot, faint.Render(hints))
	if estimates {
		l.foot = append(m.estimateLines(m.height-1-len(l.foot)), l.foot...)
	}

	// On a tiny screen the hints go last, after the header.
	if m.height < len(l.head)+len(l.foot)+1 {
		l.head = nil
	}
	l.foot = l.foot[max(0, len(l.foot)-max(0, m.height-1)):]
	l.rows = max(0, m.height-len(l.head)-len(l.foot))
	return l
}

// yMoves reports whether y would start a move on this screen.
func (m *model) yMoves() bool {
	v := m.applying
	return m.moveMode && m.page == reportsPage && !m.help && !m.asking && !m.leaving && m.run == nil && (m.job == nil || m.job.finished) &&
		v != nil && v.check != nil && !v.check.asks && v.check.code != ""
}

var pageNames = [pages]string{"Home", "Browse", "Reports", "History", "Doctor", "New scan"}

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
	for _, s := range m.scans {
		if tag := destinationTag(s.summary); s.Path == path && tag != "" {
			return tag
		}
	}
	switch latest := m.latest(); {
	case latest == nil:
		return "" // unknown while there is no list
	case latest.Path == path:
		return " (latest)"
	}
	return " (older scan)"
}

// destinationTag is empty for a scan that isn't one of a destination.
func destinationTag(s index.Summary) string {
	if s.Destination == "" {
		return ""
	}
	return " (destination " + clean(s.Destination) + ")"
}

// status reports the job on every page.
func (m *model) status() string {
	j := m.job
	switch {
	case j == nil || m.page == newPage && !m.help && !m.asking && !m.leaving:
		return ""
	case j.finished && j.err == nil && j.pending != nil:
		return j.title() + " finished, but not classified. 6 shows why."
	case j.finished && j.err == nil:
		return j.title() + " finished. 6 shows the result."
	case j.finished:
		return j.title() + " ended without a new index. 6 shows why."
	}
	p := j.progress
	return fmt.Sprintf("%s %s: %s, %s. 6 shows details.", j.title(), j.phase(), count(p.Files, "file"), p.Elapsed.Round(time.Second))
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
			"Press 5 for Doctor, which says how to fix the setup, or r to try again.", "")
	}
	latest := m.latest()
	if t := m.open; t != nil {
		s := t.summary
		date := when(s)
		if at := scanTime(s); !at.IsZero() {
			date += " (" + humanize.RelTime(at, m.now(), "ago", "from now") + ")"
		}
		lines = append(lines, bold.Render("Selected scan"+m.age(t.path)),
			field("Date", date),
			field("Source", clean(s.Source)),
			field("Roots", clean(strings.Join(s.Roots, ", "))),
			field("Allocated", size(s.Allocated)),
			field("Contents", count(s.Files, "file")+" in "+count(s.Dirs, "folder")))
		lines = append(append(lines, coverage(s)...), field("Index", clean(t.path)))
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
			"Press 6 to scan the disk or import a gdu export.", "Press 5 to check the setup first.")
	case latest == nil:
		lines = append(lines, "current.db is missing or doesn't lead to a finished scan.", "Press 4 to choose one of the others.")
	case latest.err != nil:
		lines = append(lines, "The latest scan can't be opened: "+errText(latest.err), "Press 4 to choose another one.")
	default:
		lines = append(lines, "No scan is open. Press o to open the latest one.")
		hints = "? help  o open latest  r refresh  tab next page  q quit"
	}
	return m.wrap(lines...), hints
}

// coverage says what a scan left out. What an index doesn't record is unknown, not nothing.
func coverage(s index.Summary) []string {
	const unknown = "not recorded in this index"
	lines := []string{field("Filesystems", unknown), field("Excluded", unknown)}
	if s.Scope != nil {
		lines = scope(s.Scope.Exclude, s.Scope.OneFilesystem)
	}
	switch {
	case s.Missing == nil:
		return append(lines, field("Missing", unknown))
	case s.Source == "gdu":
		return append(lines, field("Missing", "contents of "+count(s.Missing[index.Unreadable], "folder")+" that gdu could not read"))
	}
	var missing []string
	for _, r := range slices.Sorted(maps.Keys(s.Missing)) {
		missing = append(missing, "contents of "+count(s.Missing[r], "folder")+" "+missingText(r))
	}
	return append(lines, list("Missing", missing, "nothing, every folder was read")...)
}

// scope describes the limits of a scan.
func scope(exclude []string, oneFilesystem bool) []string {
	mounts := "stays on the filesystem of each root"
	if !oneFilesystem {
		mounts = "also enters other filesystems mounted below a root"
	}
	return append([]string{field("Filesystems", mounts)}, list("Excluded", exclude, "nothing")...)
}

// list is a field with one value per line.
func list(name string, values []string, none string) (lines []string) {
	for _, v := range values {
		lines = append(lines, field(name, clean(v)))
		name = ""
	}
	if lines == nil {
		return []string{field(name, none)}
	}
	return lines
}

var orderNames = [...]string{index.BySize: "size", index.ByDate: "date", index.ByName: "name"}

func (m *model) browse() (lines []string, focus int, hints string) {
	t := m.open
	if t == nil {
		return m.wrap("No scan is open.", "Press 4 to choose one, or 6 to make one."), -1, "? help  tab next page  q quit"
	}
	if t.inspect {
		return m.inspect(t.sel), -1, "? help  esc back  ↑↓ scroll  q quit"
	}
	order := orderNames[t.by]
	hints = "? help  ↑↓ move  → open  ← back  i details  e estimate  s sort (by " + order + ")  q quit"
	if m.back != homePage {
		from := map[page]string{reportsPage: "reports", historyPage: "comparison"}[m.back]
		if m.back == reportsPage && m.preview != nil {
			from = "plan"
		} else if m.back == reportsPage && m.files != nil {
			from = "large files"
		}
		hints = "esc " + from + "  → open  ← back  i details  e estimate  s sort (by " + order + ")  ? help"
	}
	if t.goal != nil {
		hints = "Looking for the row… Any key here stops that."
	}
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

// estimateLines is about the selected folder. If it doesn't fit into room lines, the reasons are cut first, because the
// caution matters more.
func (m *model) estimateLines(room int) []string {
	if m.open == nil || m.open.estimate == nil {
		return nil
	}
	e := m.open.estimate
	switch {
	case !e.done:
		return cut(m.wrap("Estimating what removing this folder would free…"), min(3, room))
	case e.err != nil:
		return cut(m.wrap("Can't estimate this folder. e tries again. "+errText(e.err)), min(3, room))
	}
	first := m.wrap(fmt.Sprintf("Would free about %s if removed. %s allocated, %s in size.", size(e.Reclaimable), size(e.Allocated), size(e.Apparent)))
	var why []string
	if s := e.Unsure(); s != "" {
		why = m.wrap(s)
	}
	caution := m.wrap(text.Caveat)
	most := min(room, max(m.height/4, len(first)+min(1, len(why))+len(caution)))
	if rest := most - len(first) - len(caution); rest >= 0 {
		why = cut(why, rest)
	}
	return cut(slices.Concat(first, why, caution), most)
}

// cut keeps the first most lines, and marks that there were more.
func cut(lines []string, most int) []string {
	if len(lines) <= most {
		return lines
	}
	if most <= 0 {
		return nil
	}
	lines = lines[:most]
	lines[most-1] += "…"
	return lines
}

// entry puts the name last, so a long one can't push the numbers off the screen.
func (m *model) entry(r row) string {
	wide := m.width >= 70
	labels := wide && m.open.tagged
	counts := wide && (!labels || m.width >= 100) // there is no room for both on 80 columns
	indent := strings.Repeat("  ", min(r.depth, m.width/8))
	if r.note {
		pad := 12
		if wide {
			pad = 24
		}
		if counts {
			pad += 18
		}
		if labels {
			pad += 19
		}
		return strings.Repeat(" ", min(pad, m.width/4)) + indent + noteText(r.n, m.open.summary)
	}
	e := r.n.Entry
	line := fmt.Sprintf("%10s  ", size(e.Allocated))
	if counts {
		files := ""
		if e.Dir != 0 {
			files = count(e.Files, "file")
		}
		line += fmt.Sprintf("%16s  ", files)
	}
	if labels {
		line += fmt.Sprintf("%-17s  ", ansi.Truncate(labelText(r.n.label), 17, "…"))
	}
	if wide || m.open.by == index.ByDate {
		line += fmt.Sprintf("%-10s  ", date(e.Mtime))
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

// labelText is the tag of a folder, or else the last activity of a project.
func labelText(l index.Label) string {
	switch {
	case l.Tag != "":
		return tagText(l.Tag)
	case l.Project != "":
		return "active " + date(l.LastActivity)
	}
	return ""
}

func tagText(k index.TagKind) string {
	switch k {
	case index.BuildOutput:
		return "build output"
	case index.ToolCache:
		return "tool cache"
	case index.UserData:
		return "user data"
	case index.ManualReview:
		return "review by hand"
	}
	return clean(string(k))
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
	case n.all && s.Scope != nil && len(s.Scope.Exclude) == 0:
		return "This folder is empty."
	case n.all && s.Scope != nil:
		return "Nothing recorded here: empty, or holds only excluded files"
	case n.all && s.Missing != nil:
		return "Nothing recorded here: empty, or left out by gdu"
	case n.all:
		return "Nothing recorded here: empty, or not readable during the scan"
	}
	return "Not loaded. Enter loads it."
}

// missingText completes both "contents of 2 folders ..." and "name/ (...)".
func missingText(r index.Reason) string {
	switch r {
	case index.Unreadable:
		return "could not be read"
	case index.Protected:
		return "protected by macOS"
	case index.Vanished:
		return "disappeared during the scan"
	case index.Excluded:
		return "excluded from the scan"
	case index.ExcludedFiles:
		return "partly excluded"
	case index.OtherFilesystem:
		return "on another filesystem"
	case index.Virtual:
		return "on a virtual filesystem"
	case index.Placeholder:
		return "only in the cloud"
	case index.Duplicate:
		return "indexed under another path"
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
		if l := n.label; l.Tag != "" {
			lines = append(lines, field("Tag", tagText(l.Tag)+", rule "+clean(l.Rule)))
		}
		if l := n.label; l.Project != "" {
			active := date(l.LastActivity)
			if l.Unknown != "" {
				active = "unknown: " + clean(report.Reason(l.Unknown))
			}
			lines = append(lines, field("Project", clean(l.Project)), field("Last active", active))
		}
	} else {
		lines = append(lines, field("Modified", modified))
	}
	return m.wrap(append(lines, field("Path", clean(n.path())))...)
}

func (m *model) history() (lines []string, focus int, hints string) {
	if m.comparison != nil {
		return m.compareView()
	}
	hints = "? help  ↑↓ move  enter open  c compare  r refresh  tab next page  q quit"
	if m.mark != nil {
		hints = "c compare with the marked scan  ↑↓ move  enter open  ? help  q quit"
		if m.cursor < len(m.scans) && m.marked(m.scans[m.cursor]) {
			hints = "c on another scan compares, here it unmarks  ↑↓ move  ? help  q quit"
		}
	}
	switch {
	case m.listErr != nil:
		return m.wrap(bad.Render("Problem: ")+errText(m.listErr), "Press 5 for Doctor, or r to try again."), -1, hints
	case m.loading && len(m.scans) == 0:
		return []string{"Loading…"}, -1, hints
	case len(m.scans) == 0:
		return m.wrap("No scans yet.", "Press 6 to scan the disk or import a gdu export."), -1, hints
	}
	for i, s := range m.scans {
		mark, tags := " ", ""
		if m.marked(s) {
			mark, tags = "*", " (marked)" // a narrow screen has no room for the word
		}
		if s.Current {
			tags += " (latest)"
		}
		tags += destinationTag(s.summary)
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
			lines = append(lines, " "+mark+line)
			continue
		}
		focus = len(lines)
		lines = append(lines, accent.Render(">"+mark+line))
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

func (m *model) newBody() (lines []string, hints string) {
	j, f := m.job, m.form
	switch {
	case j == nil && m.runs():
		return m.wrap("A " + m.run.noun() + " is running. A scan or an import can start once it has ended."), "? help  tab next page  q quit"
	case j != nil && j.finished:
		hints = "? help  n new scan or import  tab next page  q quit"
		if j.err == nil && !j.replaced() {
			hints = "? help  o open it  n new scan or import  tab next page  q quit"
		}
		return m.wrap(j.outcome()...), hints
	case j != nil:
		hints = "? help  x stop  1-5 other pages  q quit"
		if j.stopping || j.finalizing() {
			hints = "? help  1-5 other pages  q quit"
		}
		return m.wrap(j.details()...), hints
	case f.plan != nil:
		title, back := "Import this export?", "change the path"
		if f.plan.scan != nil {
			title, back = "Scan these folders?", "back"
		}
		lines = append([]string{bold.Render(title), ""}, f.plan.about()...)
		return m.wrap(append(lines, "",
			"This adds a new index there and makes it the latest. Earlier ones are kept.")...), "y start  esc " + back + "  ↑↓ scroll  ? help"
	case f.importing:
		lines = []string{"Path of a gdu export, made with: gdu -n -x -o scan.json <folder>", "", accent.Render("> " + clean(f.path) + "_")}
		hints = "enter check  ctrl+u clear  esc back  tab next page  ctrl+c quit"
	default:
		lines = []string{"s    scan the folders set in the config", "i    import a gdu export", "",
			"Both show what will happen and ask before they start."}
		hints = "? help  s scan  i import  tab next page  q quit"
	}
	if f.checking {
		lines = append(lines, "", "Checking…")
	}
	if f.err != nil {
		lines = append(lines, "", bad.Render("Problem: ")+errText(f.err))
		if !f.importing {
			lines = append(lines, "Nothing was scanned. Press s to check again, or 5 for Doctor.")
		}
	}
	return m.wrap(lines...), hints
}

// about lists what a job works on, before and while it runs.
func (p *plan) about() []string {
	if p.scan != nil {
		lines := append(list("Folders", p.scan.Roots, ""), scope(p.scan.Exclude, p.scan.OneFilesystem)...)
		return append(lines, field("Into", clean(p.scan.DataDir)))
	}
	return []string{
		field("Export", clean(p.export.Path)),
		field("Size", size(p.size)),
		field("Modified", p.modified.Format("2006-01-02 15:04")),
		field("Into", clean(p.export.DataDir)),
	}
}

func (j *job) details() []string {
	p := j.progress
	state := "Reading the export."
	if j.scan != nil {
		state = "Scanning. How much is left is unknown."
	}
	switch {
	case j.finalizing() && j.stopping:
		state = "The request to stop came too late. The " + j.noun() + " is finishing and will complete."
	case p.Phase == classifying && !j.stopping:
		state = "Classifying: finding projects, build output, caches and user data. The new index is safe, also if you stop this."
	case j.finalizing():
		state = "Finishing: folder totals, SQLite indexes, then publishing. This part can't be stopped."
	case j.stopping && j.scan != nil:
		state = "Stopping safely… A drive that doesn't respond or a question from the system can delay this."
	case j.stopping:
		state = "Stopping safely…"
	case p.Phase == "":
		state = "Starting…"
	}
	lines := []string{bold.Render(state), "", field("Elapsed", p.Elapsed.Round(time.Second).String())}
	if j.scan == nil && p.Phase != classifying {
		read := size(p.InputBytes)
		if p.InputSize > 0 {
			read += fmt.Sprintf(" of %s (%d%%)", size(p.InputSize), p.InputBytes*100/p.InputSize)
		}
		lines = append(lines, field("Export read", read))
	}
	missing := "contents of " + count(p.Warnings, "folder") + " that gdu could not read"
	if j.scan != nil {
		missing = "contents of " + count(p.Warnings, "folder") + " " + missingText(index.Unreadable)
	}
	allocated := size(p.Allocated)
	if p.Phase != classifying { // the finished index counts a file once
		allocated += ", counting every hard link"
	}
	lines = append(lines,
		field("Found", count(p.Files, "file")+" in "+count(p.Dirs, "folder")),
		field("Allocated", allocated),
		field("Missing", missing), "")
	return append(lines, j.about()...)
}

func (m *model) askingBody() ([]string, string) {
	if m.runs() && m.run.deletes() {
		return m.wrap(bold.Render("The removal of originals is still running."), "",
			"x    stop it safely and quit. What was removed stays removed",
			"     The other originals stay, and another removal goes on with them",
			"esc  stay and let it run"), "x stop and quit  esc stay"
	}
	if m.runs() && m.run.back != nil {
		return m.wrap(bold.Render("The copy back is still running."), "",
			"x    stop it safely and quit", "esc  stay and let it run", "", "After a stop: "+m.run.backStop()), "x stop and quit  esc stay"
	}
	if m.runs() && m.run.moves {
		return m.wrap(bold.Render("The move is still running. No original was deleted yet."), "",
			"x    stop it safely and quit. All originals stay, and so does what was copied",
			"     D on this plan can delete the originals of that later",
			"esc  stay and let it run. The originals go once everything is copied"), "x stop and quit  esc stay"
	}
	if m.runs() {
		return m.wrap(bold.Render("The copy is still running."), "",
			"x    stop it safely and quit. What was copied and checked stays",
			"     The next run starts the folder that is being copied again",
			"esc  stay and let it run"), "x stop and quit  esc stay"
	}
	noun := m.job.noun()
	if m.job.finalizing() {
		return m.wrap(bold.Render("The "+noun+" is finishing and can't be stopped now."), "",
			"x    quit as soon as it is done", "esc  stay in diskmap"), "x quit when done  esc stay"
	}
	if m.job.progress.Phase == classifying {
		return m.wrap(bold.Render("The new index is finished and is being classified."), "",
			"x    stop that and quit. The index stays, but without a classification", "esc  stay and let it run"), "x stop and quit  esc stay"
	}
	return m.wrap(bold.Render("The "+noun+" is still running."), "",
		"x    stop it safely and quit. The earlier scans stay as they are", "esc  stay and let it run"), "x stop and quit  esc stay"
}

func (m *model) leavingBody() []string {
	if m.farewell != nil {
		return []string{"diskmap quits now."}
	}
	if m.runs() {
		return m.wrap(bold.Render(m.run.stopText()), "", "diskmap quits as soon as the "+m.run.noun()+" has ended.", quitSooner)
	}
	noun := m.job.noun()
	state := "Stopping the " + noun + " safely."
	if m.job.finalizing() {
		state = "The " + noun + " is finishing and can't be stopped now."
	} else if m.job.progress.Phase == classifying {
		state = "Stopping the classification safely. The new index stays."
	}
	return m.wrap(bold.Render(state), "", "diskmap quits as soon as it has ended.", quitSooner)
}

const quitSooner = "Ctrl-C closes the viewer and waits without it. Another Ctrl-C then ends diskmap at once, which can leave something unfinished behind."

const helpText = `Everywhere
  1-6, tab, shift+tab  change page
  r                    refresh the list of scans, such as after a scan in the CLI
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
  e                    estimate what removing the folder would free
  s                    sort by size, by date with the longest unchanged first, or by name
Reports
  ↑ ↓ j k              move, and show the evidence of a row
  enter                show the folder in Browse, or load more. esc leads back
  f                    show single large old files that the report doesn't list
  p                    show the plan: what could be moved to archive storage
  a                    list the saved plans
  m                    list the moved folders, to copy one back
  r                    make the report again
Large files
  ↑ ↓ j k              move, and show the evidence of a row
  enter                show the file in Browse, or load more. esc leads back
  d                    go to the next age: another number of days since the last change
  p, r                 show the plan, or make the list again
  esc, f               stop the check, or back to the report
Plan
  ↑ ↓ j k              move, and show the target and evidence of a row
  enter                show the folder in Browse, or show more rows. esc leads back
  space                leave a folder out of the plan, or put it back
  s                    save the plan to a file in data_dir
  a                    list the saved plans, once this one is saved
  r                    check the folders again. What you left out stays out
  esc                  stop the check or go back, and forget what you left out
Saved plans
  ↑ ↓ j k              move, and show the path of a plan
  enter                check a plan, and show its codes. This changes nothing
  c                    copy what is in the checked plan, once you press y. The originals stay
  D                    delete the originals of what was copied, once you press y. The copies stay
  M                    switch move mode on or off, on the list or on a checked plan. It is off at every start, and a line on every
                       page shows that it is on. A key that closes the question of c or D without an answer switches it off too
  y                    in move mode, on a checked plan: copy, verify, then delete the originals, without asking again
  r                    read the list or check the plan again
  esc                  stop the check, the copy, the removal or the move, or go back. Before a move has copied everything, all originals stay
Moved folders
  ↑ ↓ j k              move, and show where the copy of a folder is
  enter                check if a folder can be copied back. This changes nothing
  y                    copy the checked folder back, or finish that. The archived copy stays
  r                    read the list or check the folder again
  esc                  stop the check or the copy back, or go back
History
  enter                open the selected scan
  c                    mark a scan, then c on another one compares both. c on the marked one unmarks it
Comparison
  ↑ ↓ j k              move, and show more about a row
  enter                show the folder in Browse, or load more. esc leads back
  x                    swap the old and the new side
  r                    compare again
  esc                  back to History
Doctor
  r                    check again
New scan
  s, then y            check the folders in the config, then scan them
  i, enter, then y     enter the path of a gdu export, check it, then import it
  x                    stop a running scan or import
  o, n                 open the result, or start over

The date in Browse is the last change of a file, or of the newest file in a folder. A scan doesn't record when a file was last opened.
In a classified scan, Browse shows the tag of a folder, or when a project was last active.
Only a scan, an import, saving a plan, a copy, a removal, a move and a copy back write anything. Only a removal, once you confirm it, and a move delete originals.
diskmap never runs the commands in a report.
While a copy, a removal, a move or a copy back runs you can use the other pages. Quitting asks first, and then stops it safely.
Sizes are the space allocated on disk. A file with several hard links counts once in each folder's total.
While you type a path, letters and digits go into it. Use tab, esc or ctrl+c.`

// wrap splits texts into lines that fit the screen.
func (m *model) wrap(texts ...string) []string {
	wrapped := ansi.Wrap(strings.Join(texts, "\n"), max(1, m.width), "/-")
	return strings.Split(wrapped, "\n")
}

// nameWidth is the space for the name of a field.
const nameWidth = 12

func field(name, value string) string { return fmt.Sprintf("%-*s %s", nameWidth, name, value) }

func clean(s string) string { return text.Clean(s) }

func errText(err error) string {
	if err == nil {
		return ""
	}
	// Joined errors are on separate lines.
	return clean(strings.ReplaceAll(err.Error(), "\n", "; "))
}

func size(n int64) string { return text.Size(n) }

func count(n int64, noun string) string { return text.Count(n, noun) }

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
