package tui

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/report"
)

// copyRun is a copy started here. Reports shows it, and then its result, instead of the check of the plan.
type copyRun struct {
	path   string
	cancel context.CancelFunc
	latest chan copyProgress // holds only the newest snapshot
	done   chan struct{}
	lines  []apply.Line // how it ended. This and failed may only be read once done is closed
	failed bool

	// The rest belongs to the UI loop.
	progress copyProgress
	stopping bool
	finished bool
}

type copyProgress struct {
	apply.Progress
	home   string // empty until an entry starts
	copied int    // entries, counted by the copy because snapshots get lost
}

type (
	copyProgressMsg struct {
		run *copyRun
		copyProgress
	}
	copyEndedMsg struct{ run *copyRun }
	copier       = func(ctx context.Context, req apply.Request, code string) (apply.Result, error)
)

// copies reports whether a copy runs.
func (m *model) copies() bool { return m.copying != nil && !m.copying.finished }

// startCopy isn't a tea.Cmd for the same reason as in start.
func (m *model) startCopy(path, code string) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	c := &copyRun{path: path, cancel: cancel, latest: make(chan copyProgress, 1), done: make(chan struct{})}
	m.copying, m.scroll = c, 0
	run, lastUsed, volume := m.copier, m.lastUsed, m.volume
	go func() {
		defer close(c.done)
		defer cancel()
		c.lines, c.failed = c.copy(ctx, code, run, lastUsed, volume)
	}()
	return c.next
}

// copy does what diskmap apply --approve does, and returns what that prints at its end. It reads the plan again, so a
// file that changed since the check on the screen has another code and is refused.
func (c *copyRun) copy(ctx context.Context, code string, run copier, lastUsed report.LastUsed, volume func(root string) (mount.Volume, error)) (lines []apply.Line, failed bool) {
	defer func() {
		if r := recover(); r != nil {
			lines, failed = problem(fmt.Errorf("the copy crashed: %v. Check the plan again to see how far it got", r)), true
		}
	}()
	req, err := apply.NewRequest(ctx, c.path, lastUsed, volume)
	if err != nil {
		return problem(err), true
	}
	now := copyProgress{home: req.Home}
	req.Progress = func(p apply.Progress) {
		now.Progress = p
		if p.Phase == apply.Copied {
			now.copied++
		}
		replace(c.latest, now)
	}
	res, err := run(ctx, req, code)
	lines, err = res.Lines(ctx, req.Home, err)
	if err != nil {
		lines = append(lines, problem(err)...)
	}
	return lines, err != nil
}

// next waits for one event, like job.next.
func (c *copyRun) next() tea.Msg {
	select {
	case p := <-c.latest:
		return copyProgressMsg{c, p}
	case <-c.done:
		return copyEndedMsg{c}
	}
}

// stop is what a signal does to diskmap apply: the unfinished copy is discarded, and done is closed after that.
func (c *copyRun) stop() {
	c.stopping = true
	c.cancel()
}

// copyEnded also checks the plan again, because that shows what a removal covers now.
func (m *model) copyEnded(c *copyRun) tea.Cmd {
	c.finished = true
	m.asking = false
	if m.leaving {
		m.farewell, m.copying = plain(c.lines), nil
		return tea.Quit
	}
	scroll := m.scroll
	check := m.checkPlan(c.path)
	if m.page != reportsPage || m.help {
		m.scroll = scroll
	}
	return check
}

func plain(lines []apply.Line) (texts []string) {
	for _, l := range lines {
		texts = append(texts, strings.Repeat(" ", l.Indent)+l.Text)
	}
	return texts
}

func (m *model) copyKey(key string) {
	switch {
	case key == "esc" && m.copies():
		m.copying.stop()
	case key == "esc":
		m.copying, m.scroll = nil, 0
	default:
		m.scrollBy(key)
	}
}

// typingCode reports whether keys go into the code field.
func (m *model) typingCode() bool {
	v := m.applying
	return m.page == reportsPage && v != nil && v.check != nil && v.check.field != nil
}

// codeField is where the user types the approval code.
type codeField struct {
	typed string
	wrong bool // what was typed when Enter was pressed
}

func (m *model) openCodeField() {
	switch c := m.applying.check; {
	case c.code == "":
	case m.job != nil && !m.job.finished:
		m.notice = "The " + m.job.noun() + " is still running. A copy can start once it has ended."
	default:
		c.field = &codeField{}
	}
}

func (m *model) codeKey(msg tea.KeyPressMsg) tea.Cmd {
	c := m.applying.check
	f := c.field
	switch msg.String() {
	case "enter":
		if f.typed != c.code {
			f.wrong = f.typed != ""
			return nil
		}
		c.field = nil
		return m.startCopy(c.path, f.typed)
	case "esc":
		c.field = nil
		return nil
	case "backspace":
		_, n := utf8.DecodeLastRuneInString(f.typed)
		f.typed = f.typed[:len(f.typed)-n]
	case "ctrl+u":
		f.typed = ""
	default:
		f.typed += msg.Text
	}
	f.wrong = false
	return nil
}

func (m *model) codeView(c *planCheck) (lines []string, focus int, hints string) {
	lines = append(m.wrapLine(apply.Line{Text: "Saved plan " + clean(c.path), Whole: true}), "")
	lines = append(lines, m.wrap("This copies what is in the plan, as diskmap apply does. Each folder is checked again right before its turn, "+
		"and its copy is read back and compared. The originals stay.", "", "To start, type the approval code: "+c.code, "")...)
	lines = append(lines, m.wrapLine(apply.Line{Text: "> " + clean(c.field.typed) + "_", Whole: true})...)
	focus = len(lines) - 1
	if c.field.wrong {
		lines = append(lines, "")
		lines = append(lines, m.wrap(bad.Render("Problem: ")+"that isn't the approval code, so nothing was copied.")...)
		focus = len(lines) - 1
	}
	return lines, focus, "enter copy  ctrl+u clear  esc back  ctrl+c quit"
}

func (m *model) copyView() (lines []string, focus int, hints string) {
	c := m.copying
	add := func(all ...apply.Line) {
		for _, l := range all {
			lines = append(lines, m.wrapLine(l)...)
		}
	}
	add(apply.Line{Text: "Saved plan " + clean(c.path), Whole: true}, apply.Line{})
	if c.finished {
		add(c.lines...)
		add(apply.Line{})
		switch v := m.applying.check; {
		case v == nil:
			add(apply.Line{Text: "Press r to check the plan again. That shows what a removal of originals covers."})
		case v.lines == nil:
			add(apply.Line{Text: "Checking what a removal of originals covers…"})
		case len(v.removals) == 0:
			add(apply.Line{Text: "No removal code to show. Press esc for the new check of the plan."})
		default:
			add(v.removals...)
		}
		return lines, -1, "esc back  ↑↓ scroll  r check again  ? help  q quit"
	}

	hints = "esc stop safely  1-6 other pages  ? help  q quit"
	if c.stopping {
		add(apply.Line{Text: stoppingCopy}, apply.Line{})
		hints = "1-6 other pages  ? help  q quit"
	}
	p := c.progress
	if p.home == "" {
		add(apply.Line{Text: "Checking the plan, the folders and earlier copies… This can take a while."})
		return lines, -1, hints
	}
	add(p.Copying(p.home)...)
	add(apply.Line{Indent: 2, Text: p.state()}, apply.Line{},
		apply.Line{Text: "Copied and checked so far: " + count(int64(p.copied), "folder") + "."}, apply.Line{Text: "The originals stay. Leaving this page doesn't stop the copy."})
	return lines, -1, hints
}

const stoppingCopy = "Stopping safely… The unfinished copy is discarded. What was copied and checked before stays."

func (p copyProgress) state() string {
	switch p.Phase {
	case apply.Started:
		return "Checking it once more"
	case apply.Copied:
		return "Copied and checked"
	}
	return p.Read()
}

// copyStatus reports the copy on every other page.
func (m *model) copyStatus() string {
	c := m.copying
	switch {
	case c == nil || m.page == reportsPage && !m.help && !m.asking && !m.leaving:
		return ""
	case c.finished && c.failed:
		return "Copy ended with a problem. 3 shows the result."
	case c.finished:
		return "Copy ended. 3 shows the result."
	case c.stopping:
		return "Copy stopping. 3 shows details."
	case c.progress.home == "":
		return "Copy starting. 3 shows details."
	}
	return "Copy: " + c.progress.state() + ". 3 shows details."
}
