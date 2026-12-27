package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
)

// form is where the user enters an export. Its plan is set once the path was checked.
type form struct {
	path     string
	request  int // the latest check
	checking bool
	err      error
	plan     *plan
}

// plan is what the user confirms before an import starts.
type plan struct {
	gduimport.Request
	size     int64
	modified time.Time
}

type planMsg struct {
	request int
	plan    *plan
	err     error
}

func (f *form) edit(path string) {
	f.request++ // a check of the old path no longer counts
	f.path, f.checking, f.err, f.plan = strings.TrimRight(path, "\r\n"), false, nil, nil
}

func (f *form) check() tea.Cmd {
	f.request++
	f.checking, f.err = true, nil
	path, request := f.path, f.request
	return func() tea.Msg {
		p, err := prepare(path)
		return planMsg{request, p, err}
	}
}

func (f *form) checked(msg planMsg) {
	if msg.request == f.request {
		f.checking, f.plan, f.err = false, msg.plan, msg.err
	}
}

func prepare(path string) (*plan, error) {
	if path == "" {
		return nil, errors.New("enter the path of a gdu export first")
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, rest)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	// Reading a pipe or device could block, and then the import couldn't be stopped.
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if _, err := index.Snapshots(cfg.DataDir); err != nil {
		return nil, err
	}
	return &plan{gduimport.Request{Path: path, DataDir: cfg.DataDir}, st.Size(), st.ModTime()}, nil
}

func (m *model) typeKey(msg tea.KeyPressMsg) tea.Cmd {
	f := &m.form
	switch msg.String() {
	case "enter":
		return f.check()
	case "esc":
		return m.show(homePage)
	case "backspace":
		_, n := utf8.DecodeLastRuneInString(f.path)
		f.edit(f.path[:len(f.path)-n])
	case "ctrl+u":
		f.edit("")
	default:
		if msg.Text != "" {
			f.edit(f.path + msg.Text)
		}
	}
	return nil
}

// importKey handles the keys of a plan, a running import and a finished one.
func (m *model) importKey(key string) (done bool, cmd tea.Cmd) {
	switch j := m.job; {
	case j == nil && key == "y":
		return true, m.start(m.form.plan.Request)
	case j == nil && key == "esc":
		m.form.plan = nil
	case j != nil && !j.finished && key == "x":
		j.stop()
	case j != nil && j.finished && key == "n":
		m.job, m.form.plan = nil, nil
	case j != nil && j.finished && j.err == nil && key == "o":
		return true, m.openScan(j.res.Path)
	default:
		return false, nil
	}
	return true, nil
}

// job is an import started here. res and err may only be read once done is closed.
type job struct {
	gduimport.Request
	cancel context.CancelFunc
	latest chan index.Progress // holds only the newest snapshot
	done   chan struct{}
	res    gduimport.Result
	err    error

	// The rest belongs to the UI loop.
	progress index.Progress
	stopping bool
	finished bool
}

type (
	progressMsg struct {
		job *job
		index.Progress
	}
	importedMsg struct{ job *job }
)

func (m *model) start(req gduimport.Request) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{Request: req, cancel: cancel, latest: make(chan index.Progress, 1), done: make(chan struct{})}
	m.job, m.form = j, form{path: m.form.path, request: m.form.request + 1}
	m.scroll = 0
	importer := m.importer
	// This isn't a tea.Cmd because those may never run if the program ends right now, and
	// then waiting for done would take forever.
	go func() {
		defer close(j.done)
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				j.err = fmt.Errorf("the import crashed: %v", r)
			}
		}()
		j.res, j.err = importer(ctx, req, j.report)
	}()
	return j.next
}

// report replaces the waiting snapshot. It never blocks, because it is the only sender.
func (j *job) report(p index.Progress) {
	select {
	case <-j.latest:
	default:
	}
	j.latest <- p
}

// next waits for one event. Update asks again after each progressMsg, so the importedMsg
// comes last and only once.
func (j *job) next() tea.Msg {
	select {
	case p := <-j.latest:
		return progressMsg{j, p}
	case <-j.done:
		return importedMsg{j}
	}
}

// stop asks the import to stop, unless it is known to be past that point.
func (j *job) stop() {
	if !j.finalizing() {
		j.stopping = true
		j.cancel()
	}
}

func (j *job) finalizing() bool { return j.progress.Phase == index.Finalizing }

// outcome says how a finished import ended.
func (j *job) outcome() []string {
	switch {
	case j.err == nil:
		lines := []string{
			fmt.Sprintf("Import finished: %s in %s, %s allocated, in %s.", count(j.res.Files, "file"),
				count(j.res.Dirs, "folder"), size(j.res.Allocated), j.res.Elapsed.Round(time.Millisecond)),
			"Index: " + clean(j.res.Path),
		}
		if j.res.Warnings > 0 {
			lines = append(lines, unreadable(j.res.Warnings))
		}
		if j.stopping {
			lines = append(lines, "The request to stop came too late, so the import completed.")
		}
		return lines
	case errors.Is(j.err, context.Canceled):
		lines := []string{"Import stopped. The earlier scans are unchanged."}
		// Import joins a second error if it couldn't remove the unfinished index.
		if errs, ok := j.err.(interface{ Unwrap() []error }); ok && len(errs.Unwrap()) > 1 {
			lines = append(lines, "The unfinished index was not fully removed: "+errText(j.err))
		}
		return lines
	}
	return []string{"Import failed: " + errText(j.err), "The earlier scans are unchanged."}
}
