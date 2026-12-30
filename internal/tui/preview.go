package tui

import (
	"context"
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	moves "github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
)

// preview is what could be moved from the open scan. Reports shows it instead of the report.
type preview struct {
	cancel  context.CancelFunc // of the check, and later of the save
	home    string
	running sync.Mutex // held while it checks or saves
	ended   *savedMsg  // how the save ended, for when the viewer quits first. running guards it

	// The rest belongs to the UI loop.
	plan    *moves.Plan     // nil until the folders are checked
	left    map[string]bool // the IDs of the entries that are left out
	err     error           // why there is no plan
	dataDir string          // of the config that the plan is based on
	saving  bool
	saved   string // the path of the file
	saveErr error
	shown   int // rows of what is left to decide
	at      int // the selected block
	skip    int // its lines that are scrolled past, if it doesn't fit
}

// block is what the cursor can be on: a row, a title with what belongs to it, or the text at either end.
type block struct {
	lines  []string
	title  bool
	gap    bool    // an empty line comes before it
	folder *target // that Enter shows in Browse
	entry  string  // the ID of the plan entry that Space leaves out or puts back
	more   bool    // Enter shows more rows
}

type checkedMsg struct {
	preview *preview
	plan    *moves.Plan
	dataDir string
	err     error
}

type savedMsg struct {
	preview *preview
	plan    *moves.Plan // with what Save found out about the destinations
	path    string
	err     error
}

// loadPreview starts over with a plan for the open scan, without the entries with the IDs in left.
func (m *model) loadPreview(left map[string]bool) tea.Cmd {
	m.dropPreview()
	m.scroll = 0
	ctx, cancel := context.WithCancel(context.Background())
	v := &preview{cancel: cancel, shown: firstRows, left: left}
	m.preview = v
	if v.home, v.err = os.UserHomeDir(); v.err != nil {
		return nil
	}
	req := moves.Request{Index: m.open.path, File: m.open.reader.File(), Home: v.home, LastUsed: m.lastUsed, Volume: m.volume}
	return func() tea.Msg {
		v.running.Lock()
		defer v.running.Unlock()
		msg := checkedMsg{preview: v}
		if msg.err = ctx.Err(); msg.err != nil {
			return msg
		}
		if req.Config, msg.err = config.Load(); msg.err != nil {
			return msg
		}
		msg.dataDir = req.Config.DataDir
		msg.plan, msg.err = moves.Wait(ctx, func() (*moves.Plan, error) {
			made, err := moves.Make(ctx, req)
			if err != nil {
				return nil, err
			}
			return apply.Unrecorded(ctx, made, req.Config), nil
		})
		return msg
	}
}

// dropPreview stops a check or save. Quitting waits until it has ended.
func (m *model) dropPreview() {
	if v := m.preview; v != nil {
		m.preview = nil
		m.stop(v.cancel, &v.running)
	}
}

// leavePreview stops what runs when another page is shown. A finished plan stays.
func (m *model) leavePreview() {
	switch v := m.preview; {
	case v == nil:
	case v.plan == nil && v.err == nil:
		m.dropPreview()
	default:
		v.cancel()
	}
}

func (m *model) checked(msg checkedMsg) {
	v := m.preview
	if msg.preview != v {
		return
	}
	if errors.Is(msg.err, index.ErrUnclassified) {
		m.dropPreview() // the report says what to do
		return
	}
	v.plan, v.dataDir, v.err = msg.plan, msg.dataDir, msg.err
	if v.plan != nil {
		maps.DeleteFunc(v.left, func(id string, _ bool) bool {
			return !slices.ContainsFunc(v.plan.All(), func(e moves.Entry) bool { return e.ID == id })
		})
	}
}

// savePlan shows the end of the page, because that is where the result will be.
func (m *model) savePlan() tea.Cmd {
	v := m.preview
	v.at, v.skip = len(m.previewBlocks())-1, math.MaxInt
	if v.saving || v.saved != "" {
		return nil
	}
	v.running.Lock() // free, because an earlier save ended before its reply came
	v.ended = nil
	v.running.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	v.cancel, v.saving, v.saveErr, m.saving = cancel, true, nil, v
	// Save updates the destinations while the page still shows them, but this plan has its own.
	p, dataDir := v.plan.Without(v.leftOut), v.dataDir
	return func() tea.Msg {
		v.running.Lock()
		defer v.running.Unlock()
		msg := savedMsg{preview: v, plan: p}
		if msg.err = ctx.Err(); msg.err == nil {
			msg.path, msg.err = p.Save(ctx, dataDir)
		}
		v.ended = &msg
		return msg
	}
}

func (m *model) savedPlan(msg savedMsg) {
	v := m.preview
	stopped := errors.Is(msg.err, context.Canceled)
	// Every key that scrolls away from the end, where the result will be, changes skip.
	seen := msg.preview == v && v.skip == math.MaxInt && m.page == reportsPage && !m.help && !m.asking && !m.leaving
	if m.saving == msg.preview && (seen || stopped) {
		m.saving = nil
	}
	if !seen && !stopped {
		m.notice = msg.preview.saveOutcome()
	}
	if msg.preview != v {
		return
	}
	v.saving, v.saved, v.saveErr = false, msg.path, msg.err
	for i, d := range v.plan.Destinations {
		for _, found := range msg.plan.Destinations {
			if found.Name == d.Name {
				v.plan.Destinations[i] = found
			}
		}
	}
}

func (v *preview) leftOut(e moves.Entry) bool { return v.left[e.ID] }

// saveOutcome says how a save ended, for when the end of the page doesn't show it.
func (v *preview) saveOutcome() string {
	v.running.Lock()
	defer v.running.Unlock()
	switch {
	case v.ended == nil || errors.Is(v.ended.err, context.Canceled):
		return "Stopped: " + moves.NotSaved + "you quit before that."
	case v.ended.err != nil:
		return "Problem: " + moves.NotSaved + errText(v.ended.err)
	}
	return moves.Saved + clean(v.ended.path)
}

func (m *model) previewKey(key string) tea.Cmd {
	v := m.preview
	switch {
	case key == "esc":
		m.dropPreview()
		m.scroll = 0
		return nil
	case v.plan == nil:
		m.scrollBy(key)
		return nil
	case key == "s":
		return m.savePlan()
	case key == "a" && v.saved != "":
		return m.loadPlans(v.saved)
	}
	blocks := m.previewBlocks()
	sel := blocks[v.at]
	if m.scrollIn(key, &v.skip, len(sel.lines)) {
		return nil
	}
	if to, ok := move(key, v.at, len(blocks), m.pageStep()); ok {
		if to != v.at {
			v.at, v.skip = to, 0
		}
		return nil
	}
	switch {
	case key == "space" && sel.entry != "" && v.saving:
		m.notice = "The plan is being saved, so it can't be changed right now."
	case key == "space" && sel.entry != "":
		v.left[sel.entry] = !v.left[sel.entry]
		v.skip, v.saved, v.saveErr = 0, "", nil
	case key != "enter":
	case sel.folder != nil:
		return m.reveal(goal{dir: sel.folder.dir, path: sel.folder.path, open: sel.folder.open}, reportsPage)
	case sel.more:
		v.shown, v.skip = v.shown+pageSize, 0
	}
	return nil
}

func (m *model) previewView() (lines []string, focus int, hints string) {
	v := m.preview
	hints = "esc back  ↑↓ move  enter show in Browse  s save  r check again  ? help  q quit"
	switch {
	case errors.Is(v.err, index.ErrReplaced):
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to check what is there now, or esc to go back."), -1, "esc back  r check again  ? help  q quit"
	case v.err != nil:
		return m.wrap(bad.Render("Problem: ")+errText(v.err), "Press r to try again, or esc to go back."), -1, "esc back  r try again  ? help  q quit"
	case v.plan == nil:
		return m.wrap("Checking the folders on the disk… This can take a while. Esc stops it."), -1, "esc stop  ? help  tab next page  q quit"
	}
	if v.saved != "" {
		hints = "esc back  ↑↓ move  a check a saved plan  r check again  ? help  q quit"
	}
	from, to := 0, 0
	for i, b := range m.previewBlocks() {
		if b.gap {
			lines = append(lines, "")
		}
		if i == v.at {
			from, to = len(lines), len(lines)+len(b.lines)
			if v.left[b.entry] {
				hints = "esc back  ↑↓ move  enter show in Browse  space put back  s save  ? help  q quit"
			} else if b.entry != "" {
				hints = "esc back  ↑↓ move  enter show in Browse  space leave out  s save  ? help  q quit"
			}
		}
		lines = append(lines, withCursor(b.lines, i == v.at, b.title)...)
	}
	return lines, m.focus(v.skip, from, to), hints
}

// previewBlocks returns the whole page. The selected row has more lines than the others.
func (m *model) previewBlocks() (blocks []block) {
	v, p := m.preview, m.preview.plan
	wrapped := func(n int, texts ...string) (lines []string) {
		for _, text := range texts {
			lines = append(lines, m.indent(n, clean(text))...)
		}
		return lines
	}
	row := func(line, short, place string, folder *target, details ...string) {
		b := block{lines: []string{clean(line + short)}, folder: folder}
		if len(blocks) == v.at {
			b.lines = append(m.inFull(clean(line), clean(place)), wrapped(13, details...)...)
		}
		blocks = append(blocks, b)
	}

	about := wrapped(0, p.About)
	if p.RulesChanged {
		about = append(append(about, wrapped(0, report.RulesNote)...), wrapped(2, classify.Command(p.Index))...)
	}
	blocks = append(blocks, block{lines: about})
	if len(p.Entries) == 0 {
		blocks = append(blocks, block{lines: wrapped(0, moves.Nothing), title: true, gap: true})
	}
	warned := func(e moves.Entry) string {
		if len(e.Warnings) == 0 {
			return ""
		}
		return "  (" + count(int64(len(e.Warnings)), "warning") + ")"
	}
	listed := func(e moves.Entry) string {
		if v.leftOut(e) {
			return "(left out)  " + e.Line(v.home) // first, because a small screen cuts off the end
		}
		return e.Line(v.home)
	}
	kept := p.Without(v.leftOut)
	for _, d := range p.Targets() {
		title := wrapped(0, kept.Title(&moves.Destination{Name: d.Name, Root: d.Root}))
		for _, now := range kept.Targets() {
			if now.Name == d.Name {
				title = append(wrapped(0, kept.Title(now)), wrapped(2, now.Status(), kept.Frees(now))...)
			}
		}
		blocks = append(blocks, block{lines: title, title: true, gap: true})
		for _, e := range p.To(d) {
			row(listed(e), warned(e), e.Place(v.home), &target{dir: e.Dir, path: e.Indexed, open: e.Kind == moves.Files},
				append([]string{e.Target()}, e.Evidence()...)...)
			blocks[len(blocks)-1].entry = e.ID
		}
	}
	if title := p.SeenTitle(); title != "" {
		blocks = append(blocks, block{lines: append(wrapped(0, title), wrapped(2, p.SeenNote())...), title: true, gap: true})
	}
	for _, e := range p.Seen {
		row(listed(e), warned(e), e.Place(v.home), &target{dir: e.Dir, path: e.Indexed, open: e.Kind == moves.Files}, e.SeenAt()...)
		blocks[len(blocks)-1].entry = e.ID
	}
	if p.RecordNote != "" {
		blocks = append(blocks, block{lines: wrapped(0, p.RecordNote), title: true, gap: true})
	}
	if title := p.UndecidedTitle(); title != "" {
		blocks = append(blocks, block{lines: wrapped(0, title), title: true, gap: true})
	}
	for _, c := range p.Undecided[:min(v.shown, len(p.Undecided))] {
		row(c.Line(v.home), "  ("+c.Why+")", c.Place(v.home), &target{dir: c.Dir, path: c.Indexed, open: c.FilesOnly}, c.Reason())
	}
	if rest := len(p.Undecided) - v.shown; rest > 0 {
		blocks = append(blocks, block{lines: wrapped(2, "and "+humanize.Comma(int64(rest))+" more. Enter shows more."), more: true})
	}

	var end []string
	if note := p.UnjudgedNote(); note != "" {
		end = append(wrapped(0, note), "")
	}
	end = append(end, wrapped(0, append(kept.Total(), moves.Note)...)...)
	switch {
	case v.saving:
		end = append(end, wrapped(0, "Saving the plan… Leaving this page stops it.")...)
	case v.saved != "":
		end = append(end, wrapped(0, moves.Saved+v.saved)...)
	case errors.Is(v.saveErr, context.Canceled):
		end = append(end, m.indent(0, bad.Render("Problem: ")+moves.NotSaved+"you left the page before that. Press s to try again.")...)
	case v.saveErr != nil:
		end = append(end, m.indent(0, bad.Render("Problem: ")+moves.NotSaved+errText(v.saveErr))...)
		end = append(end, wrapped(0, "Press r to check the folders and destinations again.")...)
	}
	return append(blocks, block{lines: end, gap: true})
}
