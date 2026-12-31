package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/apply"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

// applyRun is a copy, a removal of originals, both in one, or a copy back started here. Reports shows it, and then its
// result, instead of the check of the plan or the move.
type applyRun struct {
	path     string      // of the plan, empty for a copy back
	removing bool        // the originals, instead of copying them
	moves    bool        // whether it copies first and then removes the originals
	back     *apply.Back // the check that a copy back is based on, or nil
	cancel   context.CancelFunc
	latest   chan runProgress // holds only the newest snapshot
	done     chan struct{}

	// These belong to the goroutine of the run, and may only be read once done is closed.
	now     runProgress
	lines   []apply.Line // how it ended
	failed  bool
	left    bool // whether there are originals that a removal can go on with
	removed bool // whether the removal of a move began

	// The rest belongs to the UI loop.
	progress runProgress
	stopping bool
	finished bool
}

type runProgress struct {
	apply.Progress
	stage stage
	home  string // empty until an entry starts
	ended int    // entries that were copied or whose originals went, counted by the run because snapshots get lost
}

// stage is how far a move is. Any other run stays in the first one.
type stage int

const (
	copying stage = iota
	rechecking
	deleting
)

type (
	runProgressMsg struct {
		run *applyRun
		runProgress
	}
	runEndedMsg struct{ run *applyRun }
	checker     = func(ctx context.Context, req apply.Request) (apply.Checked, error)
	copier      = func(ctx context.Context, req apply.Request, code string) (apply.Result, error)
	remover     = func(ctx context.Context, req apply.Request, code string) (apply.Removal, error)
)

// runs reports whether a copy, a removal or a copy back runs.
func (m *model) runs() bool { return m.run != nil && !m.run.finished }

func (c *applyRun) noun() string {
	switch {
	case c.back != nil:
		return "copy back"
	case c.moves:
		return "move"
	case c.removing:
		return "removal"
	}
	return "copy"
}

// deletes reports whether originals can go now, by the latest snapshot that the UI loop has.
func (c *applyRun) deletes() bool { return c.removing || c.progress.stage == deleting }

// startRun does what diskmap apply does with a code. It reads the plan again, so a file that changed since the check on the
// screen has other codes and is refused.
func (m *model) startRun(path, code string, removing bool) tea.Cmd {
	c := &applyRun{path: path, removing: removing}
	copier, remover, shown := m.copier, m.remover, m.applying.check.checkResult
	return m.launch(c, m.planRequest(path), func(ctx context.Context, req apply.Request) ([]apply.Line, error) {
		if shown.finish != "" && !removing { // with a limit that was raised since, it would copy more than the page said
			req.MemoryLimit = shown.limit
		}
		if removing {
			res, err := remover(ctx, req, code)
			c.left = len(res.Left) > 0
			return res.Lines(ctx, req.Home, err)
		}
		res, err := copier(ctx, req, code)
		return res.Lines(ctx, req.Home, err)
	})
}

func (m *model) planRequest(path string) requester {
	lastUsed, volume := m.lastUsed, m.volume
	return func(ctx context.Context) (apply.Request, error) { return apply.NewRequest(ctx, path, lastUsed, volume) }
}

// startMove copies, checks again and deletes the originals, all with one request, so a plan file that changes meanwhile
// can't change what is moved.
func (m *model) startMove(p *planCheck) tea.Cmd {
	c, shown := &applyRun{path: p.path, moves: true}, p.checkResult
	copier, checker, remover := m.copier, m.checker, m.remover
	return m.launch(c, m.planRequest(p.path), func(ctx context.Context, req apply.Request) ([]apply.Line, error) {
		return c.move(ctx, req, shown, copier, checker, remover)
	})
}

// move is what a run does that was approved on the page shown. Whatever that page didn't have ends it before the first
// original goes. Then D on the next check can still delete them.
func (c *applyRun) move(ctx context.Context, req apply.Request, shown checkResult, copier copier, checker checker, remover remover) (lines []apply.Line, err error) {
	step := "copy"
	defer func() {
		if r := recover(); r != nil {
			err = crashed(step, "the plan", r)
		}
		if !c.removed {
			lines = append(lines, apply.Line{Text: apply.Untouched})
		}
	}()
	c.left = len(shown.earlier) > 0
	res, err := copier(ctx, req, shown.code)
	c.left = c.left || len(res.Copied)+len(res.Adopted) > 0
	lines, err = res.Lines(ctx, req.Home, err)
	lines = slices.DeleteFunc(lines, func(l apply.Line) bool { return l.Text == apply.Untouched })
	if err != nil {
		return lines, err
	}
	// Nothing stops a copy that is being put in place, so it can succeed after Esc.
	if ctx.Err() != nil {
		return lines, tooEarly(ctx)
	}

	step = "check after the copy"
	c.enter(rechecking)
	checked, err := checker(ctx, req)
	lines = append(lines, apply.Warnings(unseen(checked.Notes, slices.Concat(shown.notes, res.Notes)))...)
	if err := shown.keeps(ctx, res, checked, err); err != nil {
		return lines, err
	}

	step, c.removed = "removal", true
	c.enter(deleting)
	gone, err := remover(ctx, req, checked.RemovalCode)
	c.left = err != nil
	more, err := gone.Lines(ctx, req.Home, err)
	return append(append(lines, apply.Line{}), more...), err
}

// keeps returns why the originals stay after a copy that had no error, or nil if they can go. checked and err are from the
// check after it.
func (shown checkResult) keeps(ctx context.Context, res apply.Result, checked apply.Checked, err error) error {
	other := slices.IndexFunc(checked.Removable, func(mv record.Move) bool {
		return mv.State != record.Done && !slices.Contains(shown.earlier, mv.ID) &&
			!slices.ContainsFunc(slices.Concat(res.Copied, res.Adopted), func(e moves.Entry) bool { return e.ID == mv.Entry })
	})
	switch {
	case ctx.Err() != nil:
		return tooEarly(ctx)
	case err != nil:
		return fmt.Errorf("the check after the copy failed, so no original was deleted: %w", apply.Explain(ctx, "stopped", err))
	case len(unseen(slices.Concat(res.Notes, checked.Notes), shown.notes)) > 0:
		return errors.New("there is a warning that the check before the copy didn't have, so no original was deleted")
	case checked.Plan != nil || len(checked.Interrupted) > 0:
		return errors.New("the check after the copy doesn't find all of the plan copied, so no original was deleted")
	case other >= 0:
		return fmt.Errorf("something else copied %s with this plan meanwhile, so no original was deleted", clean(checked.Removable[other].Source))
	case checked.RemovalCode == "":
		return errors.New("the check after the copy found no originals to delete")
	}
	return nil
}

func tooEarly(ctx context.Context) error {
	return fmt.Errorf("stopped before the first original was deleted: %w", ctx.Err())
}

// unseen returns the notes that aren't in seen.
func unseen(notes, seen []string) []string {
	return slices.DeleteFunc(slices.Clone(notes), func(note string) bool { return slices.Contains(seen, note) })
}

// enter begins a stage of a move, and shows it before anything of that stage happens.
func (c *applyRun) enter(s stage) {
	c.now = runProgress{stage: s}
	replace(c.latest, c.now)
}

func crashed(step, what string, r any) error {
	return fmt.Errorf("the %s crashed: %v. Check %s again to see how far it got", step, r, what)
}

type (
	requester = func(context.Context) (apply.Request, error)
	runner    = func(context.Context, apply.Request) ([]apply.Line, error)
)

// launch isn't a tea.Cmd for the same reason as in start.
func (m *model) launch(c *applyRun, request requester, run runner) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel, c.latest, c.done = cancel, make(chan runProgress, 1), make(chan struct{})
	m.run, m.scroll = c, 0
	go func() {
		defer close(c.done)
		defer cancel()
		c.lines, c.failed = c.apply(ctx, request, run)
		if c.back != nil && c.failed { // the lines can speak of running the same command again
			c.lines = append(c.lines, apply.Line{Text: "To check this folder again and go on from there, press m on the report in the viewer, or run: diskmap back " +
				clean(c.back.Move.ID)})
		}
	}()
	return c.next
}

// apply returns what the command prints at the end of a run.
func (c *applyRun) apply(ctx context.Context, request requester, run runner) (lines []apply.Line, failed bool) {
	defer func() {
		if r := recover(); r != nil {
			what := "the plan"
			if c.back != nil {
				what = "the folder"
			}
			lines, failed = problem(crashed(c.noun(), what, r)), true
		}
	}()
	req, err := request(ctx)
	if err != nil {
		if c.moves {
			lines = []apply.Line{{Text: apply.Untouched}}
		}
		return append(lines, problem(err)...), true
	}
	home := req.Home
	req.Progress = func(p apply.Progress) {
		c.now.Progress, c.now.home = p, home
		if p.Phase == apply.Copied || p.Phase == apply.Removed {
			c.now.ended++
		}
		replace(c.latest, c.now)
	}
	lines, err = run(ctx, req)
	if err != nil {
		lines = append(lines, problem(err)...)
	}
	return lines, err != nil
}

// next waits for one event, like job.next.
func (c *applyRun) next() tea.Msg {
	select {
	case p := <-c.latest:
		return runProgressMsg{c, p}
	case <-c.done:
		return runEndedMsg{c}
	}
}

// stop is what a signal does to diskmap apply. An unfinished copy is discarded, and a removal ends before the next original
// goes, also within an entry. done is closed after that.
func (c *applyRun) stop() {
	c.stopping = true
	c.cancel()
}

// runEnded also checks the plan again, because that shows what a removal covers now, or reads the list of moves again.
func (m *model) runEnded(c *applyRun) tea.Cmd {
	c.finished = true
	m.asking = false
	if m.leaving {
		m.farewell, m.run = c.outcome(), nil
		return tea.Quit
	}
	elsewhere, scroll := m.page != reportsPage || m.help, m.scroll
	var next tea.Cmd
	if c.back != nil {
		next, m.scroll = m.loadMoved(c.back.Move.ID), 0
	} else {
		next = m.checkPlan(c.path)
	}
	if elsewhere {
		m.scroll = scroll
	}
	return next
}

// outcome is for the terminal, once done is closed.
func (c *applyRun) outcome() []string {
	texts := plain(c.lines)
	if c.left {
		goal := "go on with what is left"
		if c.moves && !c.removed {
			goal = "delete the originals of what was copied"
		}
		texts = append(texts, "To "+goal+", press D on the check of this plan in the viewer, or run: diskmap apply <plan> --remove <code>")
	}
	return texts
}

func plain(lines []apply.Line) (texts []string) {
	for _, l := range lines {
		texts = append(texts, strings.Repeat(" ", l.Indent)+l.Text)
	}
	return texts
}

func (m *model) runKey(key string) {
	switch {
	case key == "esc" && m.runs():
		m.run.stop()
	case key == "esc":
		m.run, m.scroll = nil, 0
	default:
		m.scrollBy(key)
	}
}

// approval returns the code that approves a copy or a removal, or "" if there is nothing to do.
func (c *planCheck) approval(removing bool) string {
	if removing {
		return c.removalCode
	}
	return cmp.Or(c.code, c.finish)
}

// ask shows the page on which y starts a copy or a removal.
func (m *model) ask(removing bool) {
	noun := "copy"
	if removing {
		noun = "removal"
	}
	c := m.applying.check
	if c.approval(removing) != "" && !m.jobRuns(noun) {
		c.asks, c.removing, m.scroll = true, removing, 0
	}
}

// jobRuns reports whether a scan or an import runs, and says that noun has to wait for it.
func (m *model) jobRuns(noun string) bool {
	if m.job == nil || m.job.finished {
		return false
	}
	m.notice = "The " + m.job.noun() + " is still running. A " + noun + " can start once it has ended."
	return true
}

func (m *model) answer(key string) tea.Cmd {
	c := m.applying.check
	switch key {
	case "y":
		c.asks = false
		return m.startRun(c.path, c.approval(c.removing), c.removing)
	case "esc":
		c.asks, m.scroll = false, 0
	default:
		if _, scrolls := move(key, 0, 1, 1); scrolls {
			m.scrollBy(key)
		} else {
			m.closeQuestion()
			m.scroll = 0
		}
	}
	return nil
}

func (m *model) questionView(c *planCheck) (lines []string, focus int, hints string) {
	path := apply.Line{Text: "Saved plan " + clean(c.path), Whole: true}
	about := []apply.Line{{Text: "Press y to copy what is in the plan, as diskmap apply does. Esc goes back."}, {}, path, {},
		{Text: "Each folder is checked again right before its turn, and its copy is read back and compared. The originals stay."}}
	if c.work != "" {
		about[0].Text = "Press y to " + c.work + ", as diskmap apply does. Esc goes back."
		about = append(about, apply.Line{Text: "What is already there is read and compared on both sides, and nothing is written to it."})
	}
	hints = "y copy"
	if c.code == "" {
		about[0].Text = "Press y to finish only what was interrupted. What is too large for the memory limit isn't copied, nor is anything else that is new. Esc goes back."
		hints = "y finish"
	}
	if c.removing {
		about = append([]apply.Line{{Text: "Press y to delete these originals. This can't be undone. Esc goes back."}, {}, path, {}}, c.removals...)
		// The code and what follows it are only for the command.
		if i := slices.Index(about, apply.Line{Text: "Removal code: " + c.removalCode}); i > 0 {
			about = about[:i]
		}
		hints = "y delete"
	}
	for _, l := range about {
		lines = append(lines, m.wrapLine(l)...)
	}
	return lines, -1, hints + "  esc back  ↑↓ scroll  ? help  q quit"
}

func (m *model) runView() (lines []string, focus int, hints string) {
	c := m.run
	if c.back != nil {
		return m.backRunView()
	}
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
			if c.removing || c.removed {
				add(apply.Line{Text: "The plan was checked again after that:"}, apply.Line{})
			}
			add(v.removals...)
			if v.removalCode != "" {
				add(apply.Line{}, apply.Line{Text: "To delete the originals, press esc for the new check of the plan, and D there."})
			}
		}
		return lines, -1, "esc back  ↑↓ scroll  r check again  ? help  q quit"
	}

	hints = "esc stop safely  1-6 other pages  ? help  q quit"
	if c.stopping {
		add(apply.Line{Text: c.stopText()}, apply.Line{})
		hints = "1-6 other pages  ? help  q quit"
	}
	p := c.progress
	if p.home == "" {
		start := "Checking the plan, the folders and earlier copies… This can take a while."
		if c.deletes() {
			start = "Checking the record of copies…"
		} else if p.stage == rechecking {
			start = "Everything is copied. Checking the plan again before the first original goes… This can take a while."
		}
		add(apply.Line{Text: start})
		return lines, -1, hints
	}
	if c.deletes() {
		add(p.Comparing(p.home)...)
		add(apply.Line{Indent: 2, Text: p.state()}, apply.Line{},
			apply.Line{Text: "Finished so far: the originals of " + count(int64(p.ended), "folder") + "."},
			apply.Line{Text: "A stop takes effect before the next original goes, also within a folder. What was removed stays removed. " +
				"Leaving this page doesn't stop the removal."})
		return lines, -1, hints
	}
	done := "Copied and checked"
	if p.Entry.Adopt {
		done = "Copied or recorded"
	}
	then := "The originals stay."
	if c.moves && !c.stopping {
		then = "Once everything is copied and checked, the originals are deleted. Esc before that keeps all of them."
	}
	add(p.Copying(p.home)...)
	add(apply.Line{Indent: 2, Text: p.state()}, apply.Line{},
		apply.Line{Text: done + " so far: " + count(int64(p.ended), "folder") + "."}, apply.Line{Text: then + " Leaving this page doesn't stop the " + c.noun() + "."})
	return lines, -1, hints
}

func (c *applyRun) stopText() string {
	switch {
	case c.back != nil:
		return "Stopping safely… " + c.backStop()
	case c.deletes():
		return "Stopping safely… What was removed stays removed. The other originals stay."
	case c.progress.stage == rechecking:
		return "Stopping safely… What was copied stays, and so do the originals."
	}
	text := "Stopping safely… The unfinished copy is discarded. What was copied and checked before stays."
	if c.moves {
		text += " The originals stay too."
	}
	return text
}

func (p runProgress) state() string {
	switch p.Phase {
	case apply.Started:
		return "Checking it once more"
	case apply.Copied:
		if p.Entry.Adopt {
			return "Compared and recorded"
		}
		return "Copied and checked"
	case apply.Removed:
		return "Removed"
	}
	return p.Read()
}

// runStatus reports the run on every other page.
func (m *model) runStatus() string {
	c := m.run
	if c == nil || m.page == reportsPage && !m.help && !m.asking && !m.leaving {
		return ""
	}
	noun := c.noun()
	title := strings.ToUpper(noun[:1]) + noun[1:]
	switch {
	case c.finished && c.failed:
		return title + " ended with a problem. 3 shows the result."
	case c.finished:
		return title + " ended. 3 shows the result."
	case c.stopping:
		return title + " stopping. 3 shows details."
	case c.progress.home == "" && c.progress.stage != copying:
		return title + ": checking again. 3 shows details."
	case c.progress.home == "":
		return title + " starting. 3 shows details."
	}
	return title + ": " + c.progress.state() + ". 3 shows details."
}
