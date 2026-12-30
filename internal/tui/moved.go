package tui

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

// moved is the list of moved folders and the check of one. Reports shows it instead of the report.
type moved struct {
	home     string
	listed   bool
	list     record.List
	err      error  // why there is no list
	selected string // the ID to start at once the list is there
	at       int
	skip     int        // lines of the selected row that are scrolled past, if it doesn't fit
	check    *backCheck // nil while the list is shown
}

// backCheck says whether a move can be copied back.
type backCheck struct {
	cancel context.CancelFunc
	move   record.Move  // as it was in the list
	lines  []apply.Line // the page, nil until it is checked
	back   apply.Back   // its Code is empty if y does nothing
}

type (
	movedMsg struct {
		moved *moved
		list  record.List
		err   error
	}
	backCheckedMsg struct {
		check *backCheck
		lines []apply.Line
		back  apply.Back
	}
	returner = func(ctx context.Context, req apply.Request, id, code string) (apply.Back, error)
)

// loadMoved starts over with the list, at the move with the ID selected if it is there.
func (m *model) loadMoved(selected string) tea.Cmd {
	m.dropBackCheck()
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/" // which leaves paths as they are
	}
	v := &moved{home: home, selected: selected}
	m.moved = v
	return func() tea.Msg {
		cfg, err := config.Load()
		if err != nil {
			return movedMsg{moved: v, err: err}
		}
		list, err := record.Read(cfg.DataDir, cfg.Path)
		return movedMsg{v, list, err}
	}
}

func (m *model) listedMoved(msg movedMsg) {
	v := msg.moved
	v.listed, v.list, v.err = true, msg.list, msg.err
	v.at = max(0, slices.IndexFunc(v.list.Moves, func(mv record.Move) bool { return mv.ID == v.selected }))
}

func (m *model) checkBack(mv record.Move) tea.Cmd {
	m.dropBackCheck()
	m.scroll = 0
	ctx, cancel := context.WithCancel(context.Background())
	c := &backCheck{cancel: cancel, move: mv}
	m.moved.check = c
	home, volume := m.moved.home, m.volume
	return func() tea.Msg {
		var b apply.Back
		cfg, err := config.Load()
		if err == nil {
			b, err = apply.CheckBack(ctx, cfg, volume, mv.ID)
		}
		if err != nil {
			err = apply.Explain(ctx, "the check was stopped", err)
			return backCheckedMsg{check: c, lines: append(apply.Warnings(b.Notes), problem(err)...)}
		}
		return backCheckedMsg{c, backPage(b, home), b}
	}
}

// dropBackCheck stops a check. As with dropCheck, nothing waits for its end.
func (m *model) dropBackCheck() {
	if v := m.moved; v != nil && v.check != nil {
		v.check.cancel()
		v.check = nil
	}
}

// leaveBackCheck stops a check that runs when another page is shown. A finished one stays.
func (m *model) leaveBackCheck() {
	if v := m.moved; v != nil && v.check != nil && v.check.lines == nil {
		m.dropBackCheck()
	}
}

func (m *model) checkedBack(msg backCheckedMsg) {
	if v := m.moved; v != nil && v.check == msg.check {
		v.check.lines, v.check.back = msg.lines, msg.back
	}
}

// backPage returns what diskmap back prints about a move, but with the key instead of the code and the command line.
func backPage(b apply.Back, home string) []apply.Line {
	lines := append(apply.Warnings(b.Notes), b.Lines(home)...)
	if b.Code == "" {
		return lines
	}
	lines = slices.DeleteFunc(lines, func(l apply.Line) bool { return l.Text == "Approval code: "+b.Code })
	use := map[string]string{apply.RunCopy: "copy this back", apply.RunFinish: "finish it", apply.RunCleanUp: "remove that folder"}[b.Next]
	return append(lines, apply.Line{Text: "Press y to " + use + ". Esc goes back."})
}

func (m *model) movedKey(key string) tea.Cmd {
	v := m.moved
	switch {
	case m.run != nil:
		m.runKey(key)
		return nil
	case key == "y" && v.check != nil && v.check.back.Code != "":
		if m.jobRuns("copy back") {
			return nil
		}
		return m.startBack(v.check.back)
	case key == "esc" && v.check != nil:
		m.dropBackCheck()
		m.scroll = 0
		return nil
	case key == "esc":
		m.moved, m.scroll = nil, 0
		return nil
	case v.check != nil || len(v.list.Moves) == 0:
		m.scrollBy(key)
		return nil
	case key == "enter":
		return m.checkBack(v.list.Moves[v.at])
	}
	m.moveInList(key, &v.at, &v.skip, len(v.list.Moves), m.movedRow)
	return nil
}

// movedAgain repeats the check, or reads the list again. During a copy back it does neither.
func (m *model) movedAgain() tea.Cmd {
	v := m.moved
	switch {
	case m.runs():
		return nil
	case m.run != nil:
		mv := m.run.back.Move
		m.run = nil
		return m.checkBack(mv)
	case v.check != nil:
		return m.checkBack(v.check.move)
	}
	m.scroll = 0
	if len(v.list.Moves) > 0 {
		return m.loadMoved(v.list.Moves[v.at].ID)
	}
	return m.loadMoved(v.selected)
}

// startBack passes the code of the check on the screen, so apply.CopyBack refuses what has changed since.
func (m *model) startBack(b apply.Back) tea.Cmd {
	home, volume, returner := m.moved.home, m.volume, m.returner
	request := func(context.Context) (apply.Request, error) {
		limit, err := config.MemoryLimit()
		return apply.Request{Home: home, Volume: volume, MemoryLimit: limit}, err
	}
	return m.launch(&applyRun{back: &b}, request, func(ctx context.Context, req apply.Request) ([]apply.Line, error) {
		res, err := returner(ctx, req, b.Move.ID, b.Code)
		lines := append(apply.Warnings(res.Notes), res.Outcome(err)...)
		if err != nil {
			err = apply.Explain(ctx, "stopped", err)
		}
		return lines, err
	})
}

func (m *model) movedView() (lines []string, focus int, hints string) {
	v := m.moved
	hints = "esc back  r read again  ? help  tab next page  q quit"
	switch {
	case m.run != nil:
		return m.runView()
	case v.check != nil:
		return m.backCheckView(v.check)
	case !v.listed:
		return []string{"Reading the record of moves…"}, -1, hints
	case v.err != nil:
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to try again, or 5 for Doctor."), -1, hints
	}
	var notes []string
	for _, l := range apply.Warnings(v.list.Notes) {
		notes = append(notes, m.wrapLine(l)...)
	}
	switch {
	case len(v.list.Moves) == 0 && notes != nil:
		return append(notes, m.indent(0, "The file that could be read has no moves.")...), -1, hints
	case len(v.list.Moves) == 0:
		return m.wrap("Nothing was moved yet. Moves of rust-targets are not in this list."), -1, hints
	}
	lines, focus = m.listLines(v.at, v.skip, len(v.list.Moves), m.movedRow)
	if notes != nil {
		notes = append(cut(notes, 3), "") // the check of a move has all of them, and can be scrolled
	}
	return append(notes, lines...), len(notes) + focus, "esc back  ↑↓ move  enter check  r read again  ? help  q quit"
}

// movedRow is one line, and where the copy is below it if the row is selected.
func (m *model) movedRow(i int) []string {
	v := m.moved
	mv := v.list.Moves[i]
	place := movedPlace(v.home, mv)
	line := fmt.Sprintf("%-16s  %-8s  %8s  ", time.Unix(0, mv.At[record.Copying]).Format("2006-01-02 15:04"), mv.State, size(mv.Bytes))
	if mv.Returning() {
		line += "copy back not finished  "
	}
	row := []string{line + place}
	if i != v.at {
		return row
	}
	details := apply.MoveLines(v.home, mv)[1:]
	if ansi.StringWidth(row[0])+2 > m.width {
		about := []apply.Line{{Indent: 14, Text: place, Whole: true}}
		if mv.Returning() {
			about = append(about, apply.Line{Indent: 14, Text: "The copy back isn't finished."})
		}
		details = append(about, details...)
	}
	for _, l := range details {
		row = append(row, m.wrapLine(l)...)
	}
	return row
}

func movedPlace(home string, mv record.Move) string {
	return clean(moves.Entry{Source: mv.Source, Kind: mv.Kind}.Place(home))
}

func (m *model) backCheckView(c *backCheck) (lines []string, focus int, hints string) {
	if c.lines == nil {
		lines = append(m.wrapLine(apply.Line{Text: "Copy back of " + movedPlace(m.moved.home, c.move), Whole: true}), "")
		return append(lines, m.indent(0, "Checking the archived copy and the original place… This can take a while. Esc stops it.")...),
			-1, "esc stop  ? help  tab next page  q quit"
	}
	for _, l := range c.lines {
		lines = append(lines, m.wrapLine(l)...)
	}
	if c.back.Code != "" {
		hints = map[string]string{apply.RunCopy: "y copy back  ", apply.RunFinish: "y finish  ", apply.RunCleanUp: "y clean up  "}[c.back.Next]
	}
	// On a small screen, the warning can be out of sight.
	if hints != "" && slices.ContainsFunc(c.back.Warnings, func(w apply.Obstacle) bool { return w.Code == apply.BackVolume }) {
		hints = strings.TrimSpace(hints) + " despite warning  "
	}
	return lines, -1, hints + "esc back  ↑↓ scroll  r check again  ? help  q quit"
}

// backRunView shows a copy back, and then what diskmap back prints at its end.
func (m *model) backRunView() (lines []string, focus int, hints string) {
	c := m.run
	add := func(all ...apply.Line) {
		for _, l := range all {
			lines = append(lines, m.wrapLine(l)...)
		}
	}
	add(apply.Line{Text: "Copy back of " + movedPlace(m.moved.home, c.back.Move), Whole: true}, apply.Line{})
	if c.finished {
		add(c.lines...)
		return lines, -1, "esc list  ↑↓ scroll  r check again  ? help  q quit"
	}
	hints = "esc stop safely  1-6 other pages  ? help  q quit"
	if c.stopping {
		add(apply.Line{Text: c.stopText()}, apply.Line{})
		hints = "1-6 other pages  ? help  q quit"
	}
	switch p := c.progress; {
	case p.home != "":
		add(p.Copying(p.home)...)
		add(apply.Line{Indent: 2, Text: p.state()})
	case c.back.Next != apply.RunCopy:
		add(apply.Line{Text: "Checking the original place and what is left in the staging folder… This can take a while."})
	default:
		add(apply.Line{Text: "Checking the archived copy and the original place… This can take a while."})
	}
	add(apply.Line{}, apply.Line{Text: "The archived copy stays. Leaving this page doesn't stop the copy back."})
	return lines, -1, hints
}

// backStop says what a stop of a copy back does. Only a new copy is discarded, not what an earlier one left. Only a new one
// reports progress, and a run can make one although the check said otherwise.
func (c *applyRun) backStop() string {
	if c.back.Next != apply.RunCopy && c.progress.home == "" {
		return "What is at the original place already stays there."
	}
	return "The unfinished copy is discarded, unless its files are being put in place already. Then the rest follows."
}
