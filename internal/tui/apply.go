package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

// applying is the list of saved plans and the check of one. Reports shows it instead of the report or the preview.
type applying struct {
	listed   bool
	files    []moves.SavedFile
	err      error  // why there is no list
	selected string // the path to start at once the list is there
	at       int
	skip     int        // lines of the selected row that are scrolled past, if it doesn't fit
	check    *planCheck // nil while the list is shown
	modeOff  bool       // whether a stray key at a question switched move mode off, which the check then says
}

type planCheck struct {
	cancel context.CancelFunc
	path   string
	checkResult
	asks     bool // whether the page asks to confirm a copy or a removal
	removing bool // which of them
}

type checkResult struct {
	lines       []apply.Line // the page, nil until it is checked
	removals    []apply.Line // the part of it about removing originals
	code        string       // that approves copying the plan as it was checked, empty if there is nothing to copy
	removalCode string       // that approves deleting the originals in removals, empty if there are none
	work        string       // what code approves, empty if that is only copying
	uses        string       // what the codes are for, empty if there are none
	earlier     []string     // IDs of the moves in removals whose originals aren't all gone yet
	notes       []string     // the warnings of the check, as they are in apply.Checked
	finish      string       // that approves only finishing what was interrupted, if code is empty. It is not for a move
	limit       config.Size  // of the memory, as the check had it
	kept        []apply.Line // originals that a move would leave because of that limit
}

type (
	savedPlansMsg struct {
		list  *applying
		files []moves.SavedFile
		err   error
	}
	planCheckedMsg struct {
		check *planCheck
		checkResult
	}
)

// loadPlans starts over with the list, at the plan with the path selected if it is there.
func (m *model) loadPlans(selected string) tea.Cmd {
	m.scroll = 0
	v := &applying{selected: selected}
	m.applying = v
	return func() tea.Msg {
		cfg, err := config.Load()
		if err != nil {
			return savedPlansMsg{list: v, err: err}
		}
		files, err := moves.List(cfg.DataDir)
		return savedPlansMsg{v, files, err}
	}
}

func (m *model) listedPlans(msg savedPlansMsg) {
	v := msg.list
	v.listed, v.files, v.err = true, msg.files, msg.err
	v.at = max(0, slices.IndexFunc(v.files, func(f moves.SavedFile) bool { return f.Path == v.selected }))
}

func (m *model) checkPlan(path string) tea.Cmd {
	m.dropCheck()
	m.scroll = 0
	ctx, cancel := context.WithCancel(context.Background())
	c := &planCheck{cancel: cancel, path: path}
	m.applying.check = c
	checker, lastUsed, volume := m.checker, m.lastUsed, m.volume
	return func() tea.Msg {
		req, err := apply.NewRequest(ctx, path, lastUsed, volume)
		if err != nil {
			return planCheckedMsg{c, checkResult{lines: problem(err)}}
		}
		return planCheckedMsg{c, checkPage(ctx, req, checker)}
	}
}

// dropCheck stops a check. Nothing waits for its end, because it only reads and a lookup of a lost drive may never return.
func (m *model) dropCheck() {
	if v := m.applying; v != nil && v.check != nil {
		v.check.cancel()
		v.check = nil
	}
}

// leaveCheck stops a check that runs when another page is shown. A finished one stays, but without its question.
func (m *model) leaveCheck() {
	switch v := m.applying; {
	case v == nil || v.check == nil:
	case v.check.lines == nil:
		m.dropCheck()
	default:
		m.closeQuestion()
	}
}

// closeQuestion is for any key but y and esc. The question can have said that the originals stay, so without move mode a y
// that follows, as in a word typed into the wrong window, starts nothing.
func (m *model) closeQuestion() {
	if v := m.applying; v.check.asks {
		v.check.asks = false
		v.modeOff = v.modeOff || m.moveMode
		m.moveMode = false
	}
}

func (m *model) checkedPlan(msg planCheckedMsg) {
	if v := m.applying; v != nil && v.check == msg.check {
		v.check.checkResult = msg.checkResult
	}
}

// checkPage returns what diskmap apply prints about a plan, apart from its command lines. It runs off the UI loop, also
// because Removals looks up drives.
func checkPage(ctx context.Context, req apply.Request, checker func(context.Context, apply.Request) (apply.Checked, error)) checkResult {
	const stopped = "the check was stopped"
	checked, err := checker(ctx, req)
	if ctx.Err() != nil {
		return checkResult{lines: problem(apply.Explain(ctx, stopped, ctx.Err()))} // nobody waits for the drives anymore
	}
	lines, code, work := checked.Earlier(req.Home), "", ""
	if checked.Plan != nil && len(checked.Plan.Seen) > 0 {
		work = checked.Work()
	}
	if err != nil {
		lines = append(lines, problem(apply.Explain(ctx, stopped, err))...)
	} else {
		var approval []apply.Line
		approval, code = checked.Approval(req.File)
		if code != "" && checked.Plan != nil {
			lines = append(lines, planLines(checked.Plan, req.Home)...)
		}
		// The viewer can have deleted originals just now.
		lines = append(lines, slices.DeleteFunc(approval, func(l apply.Line) bool { return l.Text == apply.Untouched })...)
	}
	removals := checked.Removals(req.Home, req.Volume)
	if len(removals) > 0 {
		lines = append(append(lines, apply.Line{}), removals...)
	}
	var uses []string
	if code != "" {
		use := "Press c to copy, which keeps the originals."
		if work != "" {
			use = "Press c to " + work + ". The originals stay."
		}
		uses = append(uses, use)
	}
	finish := checked.FinishCode()
	if finish != "" {
		uses = append(uses, "Press c to finish only what was interrupted. What is too large for the memory limit isn't copied, and the originals stay.")
	}
	if checked.RemovalCode != "" {
		uses = append(uses, "Press D to delete the originals of what was copied.")
	}
	var earlier []string
	for _, mv := range checked.Removable {
		if mv.State != record.Done {
			earlier = append(earlier, mv.ID)
		}
	}
	return checkResult{lines, removals, code, checked.RemovalCode, work, strings.Join(uses, " "), earlier, checked.Notes, finish, req.MemoryLimit, checked.Kept(req.Home)}
}

// problem keeps the lines of an error from apply.Explain.
func problem(err error) (lines []apply.Line) {
	for i, line := range strings.Split("Problem: "+err.Error(), "\n") {
		lines = append(lines, apply.Line{Indent: min(2*i, 2), Text: clean(strings.TrimPrefix(line, "  ")), Whole: true})
	}
	return lines
}

// planLines says the same as printer.plan in cmd/diskmap, so a change to one belongs in the other too.
func planLines(p *moves.Plan, home string) (lines []apply.Line) {
	add := func(indent int, text string) {
		lines = append(lines, apply.Line{Indent: indent, Text: clean(text)})
	}
	whole := func(indent int, text string) {
		lines = append(lines, apply.Line{Indent: indent, Text: clean(text), Whole: true})
	}
	whole(0, "Index "+p.Index)
	add(0, p.About)
	if len(p.Entries) == 0 {
		add(0, "")
		add(0, moves.Nothing)
	}
	for _, d := range p.Targets() {
		add(0, "")
		whole(0, p.Title(d))
		add(2, d.Status())
		add(2, p.Frees(d))
		for _, e := range p.To(d) {
			whole(2, e.Line(home))
			whole(14, e.Target())
			for _, line := range e.Evidence() {
				add(14, line)
			}
		}
	}
	add(0, "")
	if title := p.SeenTitle(); title != "" {
		add(0, title)
		add(2, p.SeenNote())
	}
	for _, e := range p.Seen {
		whole(2, e.Line(home))
		for i, line := range e.SeenAt() {
			lines = append(lines, apply.Line{Indent: 14, Text: clean(line), Whole: i == 0})
		}
	}
	if len(p.Seen) > 0 {
		add(0, "")
	}
	for _, line := range append(p.Total(), moves.Note) {
		add(0, line)
	}
	return lines
}

func (m *model) applyKey(key string) tea.Cmd {
	v := m.applying
	switch {
	case m.run != nil:
		m.runKey(key)
		return nil
	case v.check != nil && v.check.asks:
		return m.answer(key)
	case key == "M" && (v.check == nil || v.check.lines != nil || m.moveMode): // during a check, y could follow before its page is seen
		m.moveMode, m.scroll, v.modeOff = !m.moveMode, 0, false // what the mode changes on a check is at its top
		return nil
	case key == "y" && m.moveMode && v.check != nil && v.check.code != "":
		if m.jobRuns("move") {
			return nil
		}
		return m.startMove(v.check)
	case key == "c" && v.check != nil:
		m.ask(false)
		return nil
	case key == "D" && v.check != nil:
		m.ask(true)
		return nil
	case key == "esc" && v.check != nil:
		m.dropCheck()
		v.modeOff = false
		return nil
	case key == "esc":
		m.applying, m.scroll = nil, 0
		return nil
	case v.check != nil || len(v.files) == 0:
		m.scrollBy(key)
		return nil
	case key == "enter":
		return m.checkPlan(v.files[v.at].Path)
	}
	m.moveInList(key, &v.at, &v.skip, len(v.files), m.savedPlanRow)
	return nil
}

// moveInList moves the cursor at in a list of n rows, or skip within the selected row if that doesn't fit.
func (m *model) moveInList(key string, at, skip *int, n int, row func(int) []string) {
	if m.scrollIn(key, skip, len(row(*at))) {
		return
	}
	if to, ok := move(key, *at, n, m.pageStep()); ok && to != *at {
		*at, *skip = to, 0
	}
}

// listLines returns the lines of such a list, and which one to keep visible.
func (m *model) listLines(at, skip, n int, row func(int) []string) (lines []string, focus int) {
	from, to := 0, 0
	for i := range n {
		block := row(i)
		if i == at {
			from, to = len(lines), len(lines)+len(block)
		}
		lines = append(lines, withCursor(block, i == at, false)...)
	}
	return lines, m.focus(skip, from, to)
}

// applyAgain repeats the check, or reads the list again. During a copy or removal it does neither.
func (m *model) applyAgain() tea.Cmd {
	v := m.applying
	switch {
	case m.runs():
		return nil
	case m.run != nil:
		path := m.run.path
		m.run = nil
		return m.checkPlan(path)
	case v.check != nil:
		m.closeQuestion()
		return m.checkPlan(v.check.path)
	case len(v.files) > 0:
		return m.loadPlans(v.files[v.at].Path)
	}
	return m.loadPlans(v.selected)
}

func (m *model) applyView() (lines []string, focus int, hints string) {
	v := m.applying
	hints = "esc back  r read again  ? help  tab next page  q quit"
	switch {
	case m.run != nil:
		return m.runView()
	case v.check != nil && v.check.asks:
		return m.questionView(v.check)
	case v.check != nil:
		return m.checkView(v.check)
	case !v.listed:
		return []string{"Reading the saved plans…"}, -1, hints
	case v.err != nil:
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to try again, or 5 for Doctor."), -1, hints
	case len(v.files) == 0:
		return m.wrap("No saved plans yet.", "To save one, press p on the report and then s."), -1, hints
	}
	lines, focus = m.listLines(v.at, v.skip, len(v.files), m.savedPlanRow)
	return lines, focus, "esc back  ↑↓ move  enter check  M move mode  r read again  ? help  q quit"
}

// savedPlanRow is one line, and more below it if the row is selected.
func (m *model) savedPlanRow(i int) []string {
	f, saved := m.applying.files[i], "date unknown"
	if !f.Saved.IsZero() {
		saved = f.Saved.Format("2006-01-02 15:04")
	}
	about := fmt.Sprintf("%10s  %-11s", size(f.Size), count(int64(f.Folders), "folder"))
	if f.Err != nil {
		about = fmt.Sprintf("%-23s", "Can't be read")
	}
	row := []string{fmt.Sprintf("%-16s  %s  %s", saved, about, clean(filepath.Base(f.Path)))}
	if i == m.applying.at {
		row = append(row, m.wrapLine(apply.Line{Indent: 4, Text: clean(f.Path), Whole: true})...)
		if f.Err != nil {
			row = append(row, m.indent(4, "Problem: "+errText(f.Err))...)
		}
	}
	return row
}

func (m *model) checkView(c *planCheck) (lines []string, focus int, hints string) {
	lines = append(m.wrapLine(apply.Line{Text: "Saved plan " + clean(c.path), Whole: true}), "")
	if c.lines == nil {
		return append(lines, m.indent(0, "Checking the plan, the folders and earlier copies… This can take a while. Esc stops it.")...),
			-1, "esc stop  ? help  tab next page  q quit"
	}
	if m.moveMode {
		top := m.indent(0, c.moveText())
		if c.code != "" && len(c.kept) > 0 {
			top = append(top, m.indent(0, "But the originals of these stay, because of the memory limit:")...)
			for _, l := range c.kept {
				top = append(top, m.wrapLine(l)...)
			}
		}
		lines = slices.Concat(top, []string{""}, lines)
	} else if m.applying.modeOff {
		lines = slices.Concat(m.indent(0, modeOffText), []string{""}, lines)
	}
	movable, confirm := m.moveMode && c.code != "", " Nothing starts before you confirm it."
	if movable {
		confirm = " Only y starts without asking."
	}
	for _, l := range c.lines {
		if movable && l.Text == moves.Note {
			continue // the originals don't stay then
		}
		if movable && strings.HasPrefix(l.Text, "In a run of a saved plan, ") {
			l.Text = strings.Replace(l.Text, ", so keep the originals.", ".", 1)
		}
		lines = append(lines, m.wrapLine(l)...)
	}
	if c.uses != "" {
		lines = append(append(lines, ""), m.indent(0, c.uses+confirm+" The codes are only for diskmap apply.")...)
	}
	remove := ""
	if c.removalCode != "" {
		remove = "D delete originals  "
	}
	switch {
	case movable:
		hints = "esc back  y move  c copy  " + remove + "r check again  ? help  q quit"
		if ansi.StringWidth(hints) > m.width {
			hints = "y move  c copy  " + strings.Replace(remove, " originals", "", 1) + "? help  q quit"
		}
		return lines, -1, hints
	case c.code != "":
		remove = "c copy  " + remove
	case c.finish != "":
		remove = "c finish  " + remove
	}
	return lines, -1, "esc back  ↑↓ scroll  " + remove + "r check again  ? help  q quit"
}

const modeOffText = "Move mode is off now, because a key that doesn't answer the question closed it. To switch it on again, press M."

// moveText says what y is for on this check in move mode.
func (c *planCheck) moveText() string {
	if c.code == "" {
		text := "Move mode: there is nothing here that y could move."
		if c.removalCode != "" {
			text += " D deletes the originals of what was copied earlier, once you confirm it."
		}
		return text + " M switches this off."
	}
	text := "Move mode: y copies what is in this plan, verifies the copies, and then deletes the originals, without asking again."
	if c.work != "" {
		text += " What is already there is compared instead of copied, and its originals are deleted too."
	}
	if n := len(c.earlier); n > 0 {
		text += " It also deletes the originals of " + count(int64(n), "folder") + " copied earlier with this plan."
	}
	return text + "\nIf the copy or the check after it has a problem or a new warning, or you press Esc before the removal begins, all originals stay. " +
		"If the removal stops or can't finish a folder, D goes on with what is left. M switches this off."
}

// wrapLine cuts a Whole line anywhere, because breaking it between words would drop spaces, and names can differ only in those.
func (m *model) wrapLine(l apply.Line) []string {
	if !l.Whole {
		return m.indent(l.Indent, l.Text)
	}
	n := min(l.Indent, m.width/5)
	lines := strings.Split(ansi.Hardwrap(l.Text, max(1, m.width-n-2), true), "\n")
	for i := range lines {
		lines[i] = strings.Repeat(" ", n) + lines[i]
	}
	return lines
}
