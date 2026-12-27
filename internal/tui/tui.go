// Package tui is the interactive viewer. Everything slow runs off the UI loop, and each
// reply names the request it answers, so a late one can be dropped.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
)

// Run shows the viewer until the user quits. If that ends an import, Run waits for it and
// writes how it ended to out.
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

	if j := m.job; j != nil && (m.leaving || !j.finished) {
		if !j.finished {
			j.cancel()
			_, _ = fmt.Fprintln(out, "Waiting for the import to end safely.")
			<-j.done
		}
		for _, line := range j.outcome() {
			_, _ = fmt.Fprintln(out, line)
		}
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
	historyPage
	doctorPage
	importPage
	pages
)

// scan is a finished index in data_dir. Its summary is empty if err is set.
type scan struct {
	index.Snapshot
	summary index.Summary
	err     error
}

type model struct {
	// Replaced in tests.
	now      func() time.Time
	checkup  func() []doctor.Finding
	importer func(context.Context, gduimport.Request, func(index.Progress)) (gduimport.Result, error)

	width, height int
	page          page
	help          bool
	scroll        int    // first visible line of a page without a cursor
	notice        string // shown until the next key

	listing int // the latest request
	loading bool
	listErr error
	scans   []scan
	cursor  int // in scans

	opening  int    // the latest request
	pending  string // the index being opened, if any
	openFrom page   // where the user asked for it
	open     *tree  // the selected scan, which only the user replaces
	// The unreadable folders per index path, for this session's imports. An index doesn't
	// record them.
	unread map[string]int64

	checking  bool
	findings  []doctor.Finding
	checkedAt time.Time

	form    form
	job     *job
	asking  bool // whether to quit during an import
	leaving bool // quit as soon as the import has ended
}

func newModel() *model {
	return &model{now: time.Now, checkup: doctor.Check, importer: gduimport.Import, unread: map[string]int64{}}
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
		reader  *index.Reader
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
			scans[i].summary = r.Summary()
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

func (m *model) openScan(path string) tea.Cmd {
	m.opening++
	m.pending, m.openFrom = path, m.page
	if m.open != nil && m.open.path == path {
		m.pending = ""
		m.follow()
		return nil
	}
	request := m.opening
	return func() tea.Msg {
		r, err := index.Open(path)
		return openedMsg{request, path, r, err}
	}
}

// follow goes to the scan that was just opened, unless the user has moved on since.
func (m *model) follow() {
	if m.page != m.openFrom || m.page == homePage {
		return
	}
	if m.page == importPage {
		if m.job == nil || !m.job.finished {
			return
		}
		m.job = nil
	}
	m.page, m.scroll = browsePage, 0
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
	m.page, m.scroll = p, 0
	if p == doctorPage && m.findings == nil {
		return m.check()
	}
	return nil
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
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
			return m, m.open.add(msg)
		}
	case findingsMsg:
		m.checking, m.findings, m.checkedAt = false, msg, m.now()
	case planMsg:
		m.form.checked(msg)
	case progressMsg:
		if msg.job == m.job && !m.job.finished {
			m.job.progress = msg.Progress
			return m, m.job.next
		}
	case importedMsg:
		if msg.job == m.job && !m.job.finished {
			return m, m.imported(m.job)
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
	if s := m.latest(); s != nil && s.err == nil && m.open == nil && m.pending == "" {
		cmd := m.openScan(s.Path)
		m.openFrom = homePage // nobody asked, so stay on this page
		return cmd
	}
	return nil
}

func (m *model) opened(msg openedMsg) tea.Cmd {
	if msg.request != m.opening {
		if msg.reader == nil {
			return nil
		}
		return closeReader(msg.reader)
	}
	m.pending = ""
	if msg.err != nil {
		m.notice = "This scan can't be opened: " + errText(msg.err)
		return nil
	}
	var cmds []tea.Cmd
	if m.open != nil {
		m.open.root.stop()
		cmds = append(cmds, closeReader(m.open.reader))
	}
	m.open = newTree(msg.path, msg.reader)
	m.follow()
	return tea.Batch(append(cmds, m.open.load(m.open.root, 0, pageSize))...)
}

func (m *model) imported(j *job) tea.Cmd {
	j.finished = true
	m.asking = false
	if m.leaving {
		return tea.Quit
	}
	if j.err != nil {
		return nil
	}
	m.unread[j.res.Path] = j.res.Warnings
	return m.refresh()
}

// typing reports whether letters go into the path instead of being shortcuts.
func (m *model) typing() bool {
	return m.page == importPage && m.job == nil && m.form.plan == nil && !m.help
}

func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	switch {
	case m.leaving:
		if key == "esc" {
			m.leaving = false
		}
		return nil
	case m.asking:
		switch key {
		case "esc", "s":
			m.asking = false
		case "x":
			m.asking, m.leaving = false, true
			m.job.stop()
		}
		return nil
	case key == "ctrl+c", key == "q" && !m.typing():
		if m.job != nil && !m.job.finished {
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
	case "1", "2", "3", "4", "5":
		return m.show(page(key[0] - '1'))
	case "r":
		if m.page == doctorPage {
			return tea.Batch(m.refresh(), m.check())
		}
		return m.refresh()
	}
	switch m.page {
	case browsePage:
		if m.open != nil {
			return m.browseKey(key)
		}
	case historyPage:
		m.cursor, _ = move(key, m.cursor, len(m.scans), m.pageStep())
		if key == "enter" && m.cursor < len(m.scans) {
			return m.openScan(m.scans[m.cursor].Path)
		}
	case importPage:
		if done, cmd := m.importKey(key); done {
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
