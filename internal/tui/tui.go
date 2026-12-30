// Package tui is the interactive viewer. Everything slow runs off the UI loop, and each
// reply names the request it answers, so a late one can be dropped.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

// Run shows the viewer until the user quits. If that ends a scan, an import, a copy, a removal or the saving of
// a plan, Run waits for it and writes how it ended to out.
func Run(out io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return run(ctx, func() {
		// Closing a terminal window sends this more than once, and the wait must outlive that.
		signal.Ignore(syscall.SIGHUP)
		stop()
	}, newModel(), out)
}

func run(ctx context.Context, stop func(), m *model, out io.Writer, opts ...tea.ProgramOption) error {
	opts = append(opts, tea.WithContext(ctx), tea.WithoutSignalHandler())
	// Bubble Tea only accepts values such as "1" and "true" here, but any value should count.
	if os.Getenv("NO_COLOR") != "" {
		opts = append(opts, tea.WithColorProfile(colorprofile.ASCII))
	}
	_, err := tea.NewProgram(m, opts...).Run()
	interrupted := ctx.Err() != nil
	stop() // from here on, another signal ends a wait that takes too long
	m.dropReport()
	m.dropComparison()
	m.dropCheck()
	m.dropBackCheck()
	m.dropPreview()
	if m.open != nil {
		m.open.dropEstimate()
	}

	wait := func(noun string, cancel context.CancelFunc, done <-chan struct{}) {
		cancel()
		_, _ = fmt.Fprintln(out, "Waiting for the "+noun+" to end safely.")
		<-done
	}
	ended := m.farewell
	if j := m.job; j != nil && !j.finished {
		wait(j.noun(), j.cancel, j.done)
		ended = j.outcome()
	}
	if c := m.run; c != nil && (!c.finished || m.page != reportsPage) {
		if !c.finished {
			wait(c.noun(), c.cancel, c.done)
		}
		ended = append(ended, c.outcome()...)
	}
	for _, line := range ended {
		_, _ = fmt.Fprintln(out, line)
	}
	m.closing.Wait()
	if m.saving != nil {
		_, _ = fmt.Fprintln(out, m.saving.saveOutcome())
	}
	if interrupted {
		return errors.New("stopped by a signal")
	}
	return err
}

type page int

const (
	homePage page = iota
	browsePage
	reportsPage
	historyPage
	doctorPage
	newPage
	pages
)

// scan is a finished index in data_dir. Its summary is empty if err is set.
type scan struct {
	index.Snapshot
	summary index.Summary
	file    fs.FileInfo // that the summary is from
	err     error
}

type model struct {
	// Replaced in tests.
	now        func() time.Time
	checkup    func() []doctor.Finding
	importer   func(context.Context, gduimport.Request, func(index.Progress)) (gduimport.Result, error)
	scanner    func(context.Context, walk.Request, func(index.Progress)) (index.Built, error)
	classifier func(context.Context, classify.Request, func(classify.Progress)) (classify.Result, error)
	lastUsed   report.LastUsed
	checker    func(context.Context, apply.Request) (apply.Checked, error)
	copier     copier
	remover    remover
	returner   returner
	volume     func(root string) (mount.Volume, error) // nil for the real ones

	width, height int
	page          page
	back          page // where esc in Browse leads
	help          bool
	scroll        int    // first visible line of a page without a cursor
	notice        string // shown until the next key

	listing int // the latest request
	loading bool
	listErr error
	scans   []scan
	cursor  int   // in scans
	mark    *scan // to compare with another one, nil if none

	comparison *comparison // nil unless History shows one

	opening  int            // the latest request
	pending  string         // the index being opened, if any
	openFrom page           // where the user asked for it
	target   *target        // what to show in it, nil for all of it
	open     *tree          // the selected scan, which only the user replaces
	report   *reports       // on the open scan, nil until the user wants to see it
	files    *reports       // the list of large old files, nil unless Reports shows it
	days     int64          // the age that the user chose for it, 0 for nas_after_days
	preview  *preview       // nil unless Reports shows one
	applying *applying      // nil unless Reports shows the saved plans
	moved    *moved         // nil unless Reports shows the moved folders
	run      *applyRun      // nil unless a copy, removal, move or copy back runs or its result wasn't left yet
	moveMode bool           // off at every start
	saving   *preview       // whose plan is being saved, until the page has shown how that ended
	closing  sync.WaitGroup // reports, comparisons and previews

	checking  bool
	findings  []doctor.Finding
	checkedAt time.Time

	form    form
	job     *job
	asking  bool // whether to quit while a job, copy or removal runs
	leaving bool // quit as soon as that has ended

	farewell []string // how that ended
}

func newModel() *model {
	return &model{now: time.Now, checkup: doctor.Check, scanner: walk.Scan, importer: gduimport.Import,
		classifier: classify.Run, checker: apply.Check, copier: apply.Run, remover: apply.Remove, returner: apply.CopyBack,
		lastUsed: report.Spotlight()}
}

type (
	scansMsg struct {
		request int
		scans   []scan
		err     error
	}
	openedMsg struct {
		request int
		path    string
		reader  *index.Reader // nil without an err if the open scan is still the file at path
		same    bool          // reader has the scan that is open already
		err     error
	}
	findingsMsg []doctor.Finding
)

func (m *model) Init() tea.Cmd { return m.refresh() }

func (m *model) refresh() tea.Cmd {
	m.listing++
	m.loading = true
	request := m.listing
	return func() tea.Msg {
		scans, err := listScans()
		return scansMsg{request, scans, err}
	}
}

func listScans() ([]scan, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	snapshots, err := index.Snapshots(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	scans := make([]scan, len(snapshots))
	for i, s := range snapshots {
		scans[i].Snapshot = s
		r, err := index.Open(s.Path)
		if err == nil {
			scans[i].summary, scans[i].file = r.Summary(), r.File()
			err = r.Close()
		}
		scans[i].err = err
	}
	return scans, nil
}

func (m *model) latest() *scan {
	for i := range m.scans {
		if m.scans[i].Current {
			return &m.scans[i]
		}
	}
	return nil
}

func (m *model) openScan(path string) tea.Cmd { return m.openFile(diff.Input{Path: path}, nil) }

// openFile opens a scan, and then shows a folder in it if to isn't nil.
func (m *model) openFile(in diff.Input, to *target) tea.Cmd {
	m.opening++
	m.pending, m.openFrom, m.target = in.Path, m.page, to
	request, path := m.opening, in.Path
	var same *index.Reader
	if m.open != nil && m.open.path == path {
		same = m.open.reader
	}
	return func() tea.Msg {
		if to == nil && same != nil && !same.Replaced() {
			return openedMsg{request: request, path: path}
		}
		r, err := index.OpenFile(path, in.File)
		if err == nil && to != nil && !to.in(r) {
			r, err = nil, errors.Join(index.ErrReplaced, r.Close())
		}
		return openedMsg{request, path, r, err == nil && same != nil && same.SameScan(context.Background(), r), err}
	}
}

// follow goes to the scan that was just opened, unless the user has moved on since.
func (m *model) follow() {
	if m.page != m.openFrom || m.page == homePage {
		return
	}
	if m.page == newPage {
		if m.job == nil || !m.job.finished {
			return
		}
		m.job = nil
	}
	m.page, m.scroll, m.back = browsePage, 0, homePage
}

// reveal shows a folder or file of the open scan in Browse. Esc leads from there to the page back.
func (m *model) reveal(to goal, back page) tea.Cmd {
	// Another scan that is still being opened must not take the place of this one.
	if m.target != nil || m.pending != m.open.path {
		m.opening++
		m.pending, m.target = "", nil
	}
	cmd := m.show(browsePage)
	m.back = back
	return tea.Batch(cmd, m.open.find(to))
}

func closeReader(r *index.Reader) tea.Cmd {
	return func() tea.Msg {
		_ = r.Close() // it was only read
		return nil
	}
}

func (m *model) check() tea.Cmd {
	if m.checking {
		return nil
	}
	m.checking = true
	checkup := m.checkup
	return func() tea.Msg { return findingsMsg(checkup()) }
}

func (m *model) show(p page) tea.Cmd {
	m.page, m.scroll, m.back = p, 0, homePage
	if p != reportsPage {
		m.leavePreview()
		m.leaveCheck()
		m.leaveBackCheck()
	}
	switch {
	case p == doctorPage && m.findings == nil:
		return m.check()
	case p == reportsPage && m.report == nil:
		return m.loadReport()
	}
	return nil
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer m.checkEstimate() // many messages can move the selection or leave Browse
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		m.notice = ""
		return m, m.key(msg)
	case tea.PasteMsg:
		if m.typing() {
			m.form.edit(m.form.path + msg.Content)
		}
	case scansMsg:
		return m, m.listed(msg)
	case openedMsg:
		return m, m.opened(msg)
	case pageMsg:
		if msg.tree == m.open {
			cmd := m.open.add(msg)
			return m, tea.Batch(cmd, m.seek())
		}
	case chainMsg:
		return m, m.found(msg)
	case estimatedMsg:
		m.estimated(msg)
	case reportMsg:
		return m, m.reported(msg)
	case comparedMsg:
		m.compared(msg)
	case checkedMsg:
		m.checked(msg)
	case savedMsg:
		m.savedPlan(msg)
	case savedPlansMsg:
		m.listedPlans(msg)
	case planCheckedMsg:
		m.checkedPlan(msg)
	case movedMsg:
		m.listedMoved(msg)
	case backCheckedMsg:
		m.checkedBack(msg)
	case runProgressMsg:
		if msg.run == m.run && m.runs() {
			m.run.progress = msg.runProgress
			return m, m.run.next
		}
	case runEndedMsg:
		if msg.run == m.run && m.runs() {
			return m, m.runEnded(msg.run)
		}
	case findingsMsg:
		m.checking, m.findings, m.checkedAt = false, msg, m.now()
	case planMsg:
		m.form.checked(msg)
	case progressMsg:
		if msg.job == m.job && !m.job.finished {
			m.job.progress = msg.Progress
			if m.leaving && msg.Phase == classifying {
				m.job.stop() // the index is safe now, and the user wants to quit
			}
			return m, m.job.next
		}
	case endedMsg:
		if msg.job == m.job && !m.job.finished {
			return m, m.ended(m.job)
		}
	}
	return m, nil
}

func (m *model) listed(msg scansMsg) tea.Cmd {
	if msg.request != m.listing {
		return nil
	}
	var selected string
	if m.cursor < len(m.scans) {
		selected = m.scans[m.cursor].Path
	}
	m.loading, m.scans, m.listErr = false, msg.scans, msg.err
	m.cursor = min(m.cursor, max(0, len(m.scans)-1))
	for i, s := range m.scans {
		if s.Path == selected {
			m.cursor = i
		}
	}
	if m.mark != nil && m.listErr == nil && !slices.ContainsFunc(m.scans, m.marked) {
		m.mark = nil
		m.notice = "The marked scan is gone or can't be read, so it is no longer marked."
	}
	path := ""
	if m.open != nil {
		path = m.open.path // it may be classified by now
	} else if s := m.latest(); s != nil && s.err == nil {
		path = s.Path
	}
	from := homePage // nobody asked, so stay on this page
	if m.pending != "" && m.pending == path && m.target == nil {
		from = m.openFrom
	} else if m.pending != "" || path == "" {
		return nil
	}
	cmd := m.openScan(path)
	m.openFrom = from
	return cmd
}

func (m *model) opened(msg openedMsg) tea.Cmd {
	if msg.request != m.opening {
		if msg.reader == nil {
			return nil
		}
		return closeReader(msg.reader)
	}
	to := m.target
	m.pending, m.target = "", nil
	if msg.err != nil {
		m.notice = "This scan can't be opened: " + errText(msg.err)
		if to != nil && errors.Is(msg.err, index.ErrReplaced) {
			m.notice = "The scan that was compared is no longer at its path. Press r to compare again."
		}
		return nil
	}
	if msg.reader == nil {
		m.follow()
		return nil
	}
	var cmds []tea.Cmd
	if msg.same {
		cmds = m.open.swap(msg.reader)
	} else {
		if m.open != nil {
			if m.open.path == msg.path {
				m.notice = "Another scan has replaced the open one, and is shown instead."
			}
			m.open.root.stop()
			m.open.dropEstimate()
			cmds = append(cmds, closeReader(m.open.reader))
		}
		m.open = newTree(msg.path, msg.reader)
		cmds = append(cmds, m.open.load(m.open.root, 0, pageSize))
	}
	listed, planned := m.files != nil, m.preview
	m.dropReport()
	m.dropPreview() // its folder IDs and last uses are from the file that was open
	m.follow()
	if m.page == reportsPage {
		cmds = append(cmds, m.loadReport())
		if listed && msg.same {
			cmds = append(cmds, m.loadFiles())
		}
		if planned != nil && msg.same {
			cmds = append(cmds, m.loadPreview(planned.left))
		}
	}
	if to != nil {
		if !msg.same {
			m.notice = "Browse has another scan open now: " + when(m.open.summary) + m.age(msg.path) + ", " + clean(filepath.Base(msg.path))
		}
		if m.page == browsePage {
			m.back = historyPage
		}
		cmds = append(cmds, m.open.find(goal{dir: to.dir, path: to.path, open: to.open}))
	}
	return tea.Batch(cmds...)
}

func (m *model) ended(j *job) tea.Cmd {
	j.finished = true
	m.asking = false
	if m.leaving {
		m.farewell = j.outcome()
		return tea.Quit
	}
	if j.err != nil {
		return nil
	}
	return m.refresh()
}

// typing reports whether letters go into the path instead of being shortcuts.
func (m *model) typing() bool {
	return m.page == newPage && m.job == nil && !m.runs() && m.form.importing && m.form.plan == nil && !m.help
}

func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	switch {
	case m.leaving:
		switch key {
		case "esc":
			m.leaving = false
		case "ctrl+c":
			return tea.Quit // run waits then, and there another one ends the program
		}
		return nil
	case m.asking:
		switch key {
		case "esc", "s":
			m.asking = false
		case "x":
			m.asking, m.leaving = false, true
			if m.runs() {
				m.run.stop()
			} else {
				m.job.stop()
			}
		}
		return nil
	case key == "ctrl+c", key == "q" && !m.typing():
		if m.job != nil && !m.job.finished || m.runs() {
			m.asking = true
			return nil
		}
		return tea.Quit
	case m.help:
		if key == "?" || key == "esc" {
			m.help, m.scroll = false, 0
		} else {
			m.scrollBy(key)
		}
		return nil
	case key == "tab":
		return m.show((m.page + 1) % pages)
	case key == "shift+tab":
		return m.show((m.page + pages - 1) % pages)
	case m.typing():
		return m.typeKey(msg)
	}
	switch key {
	case "?":
		m.help, m.scroll = true, 0
		return nil
	case "1", "2", "3", "4", "5", "6":
		return m.show(page(key[0] - '1'))
	case "r":
		switch m.page {
		case doctorPage:
			return tea.Batch(m.refresh(), m.check())
		case reportsPage:
			if m.applying != nil {
				return tea.Batch(m.refresh(), m.applyAgain())
			}
			if m.moved != nil {
				return tea.Batch(m.refresh(), m.movedAgain())
			}
			if m.preview != nil {
				return tea.Batch(m.refresh(), m.loadPreview(m.preview.left))
			}
			if m.files != nil {
				return tea.Batch(m.refresh(), m.loadFiles())
			}
			return tea.Batch(m.refresh(), m.loadReport())
		case historyPage:
			if v := m.comparison; v != nil {
				return tea.Batch(m.refresh(), m.compare(diff.Input{Path: v.old.Path}, diff.Input{Path: v.new.Path}))
			}
		}
		return m.refresh()
	}
	switch m.page {
	case browsePage:
		if m.open != nil {
			return m.browseKey(key)
		}
	case reportsPage:
		if m.applying != nil {
			return m.applyKey(key)
		}
		if m.moved != nil {
			return m.movedKey(key)
		}
		if m.preview != nil {
			return m.previewKey(key)
		}
		if done, cmd := m.reportKey(key); done {
			return cmd
		}
	case historyPage:
		if m.comparison != nil {
			return m.compareKey(key)
		}
		if key == "c" {
			return m.pick()
		}
		m.cursor, _ = move(key, m.cursor, len(m.scans), m.pageStep())
		if key == "enter" && m.cursor < len(m.scans) {
			return m.openScan(m.scans[m.cursor].Path)
		}
	case newPage:
		if done, cmd := m.newKey(key); done {
			return cmd
		}
	case homePage:
		if s := m.latest(); key == "o" && s != nil {
			return m.openScan(s.Path)
		}
	}
	if key == "esc" {
		return m.show(homePage)
	}
	if m.page != historyPage && m.page != browsePage {
		m.scrollBy(key)
	}
	return nil
}

func (m *model) scrollBy(key string) {
	l := m.layout()
	last := max(0, len(l.body)-l.rows)
	m.scroll, _ = move(key, min(m.scroll, last), last+1, m.pageStep())
}

func (m *model) pageStep() int { return max(1, m.height-5) }

// move returns where key leads from position at in a list of n.
func move(key string, at, n, step int) (int, bool) {
	switch key {
	case "up", "k":
		at--
	case "down", "j":
		at++
	case "pgup":
		at -= step
	case "pgdown":
		at += step
	case "home", "g":
		at = 0
	case "end", "G":
		at = n - 1
	default:
		return at, false
	}
	return max(0, min(at, n-1)), true
}
