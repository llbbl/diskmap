package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/walk"
)

// form is where the user chooses how to make a new index. Its plan is set once the choice
// was checked.
type form struct {
	importing bool   // entering the path of an export
	path      string // of the export
	request   int    // the latest check
	checking  bool
	err       error
	plan      *plan
}

// plan is what the user confirms before a job starts: a scan, or an import if scan is nil.
type plan struct {
	scan     *walk.Request // as walk.Check returned it
	export   gduimport.Request
	into     os.FileInfo // the data_dir of an import; a scan request has its own check
	rules    config.Rules
	size     int64
	modified time.Time
}

func (p *plan) noun() string {
	if p.scan != nil {
		return "scan"
	}
	return "import"
}

type planMsg struct {
	request int
	plan    *plan
	err     error
}

// reset drops the last check, even if it is still running.
func (f *form) reset() {
	f.request++
	f.checking, f.err, f.plan = false, nil, nil
}

func (f *form) edit(path string) {
	f.reset()
	f.path = strings.TrimRight(path, "\r\n")
}

func (f *form) check(prepare func() (*plan, error)) tea.Cmd {
	f.reset()
	f.checking = true
	request := f.request
	return func() tea.Msg {
		p, err := prepare()
		return planMsg{request, p, err}
	}
}

func (f *form) checked(msg planMsg) {
	if msg.request == f.request {
		f.checking, f.plan, f.err = false, msg.plan, msg.err
	}
}

// prepareScan reads the config again each time, so the user can correct it meanwhile.
func prepareScan() (*plan, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if len(cfg.Scan.Roots) == 0 {
		return nil, fmt.Errorf(`%s names no folder to scan. Add one below [scan], such as roots = ["~/"]`, cfg.Path)
	}
	if _, err := index.Snapshots(cfg.DataDir); err != nil {
		return nil, err
	}
	req, err := walk.Check(walk.Request{Roots: cfg.Scan.Roots, Exclude: cfg.Scan.Exclude,
		OneFilesystem: cfg.Scan.OneFilesystem, DataDir: cfg.DataDir})
	if err != nil {
		return nil, fmt.Errorf("%w. Correct roots or exclude below [scan] in %s", err, cfg.Path)
	}
	return &plan{scan: &req, rules: cfg.Rules}, nil
}

func prepareImport(path string) (*plan, error) {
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
	into, err := os.Stat(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	return &plan{export: gduimport.Request{Path: path, DataDir: cfg.DataDir}, into: into, rules: cfg.Rules, size: st.Size(), modified: st.ModTime()}, nil
}

// sameTarget fails if data_dir is no longer the folder that the user confirmed.
func (p *plan) sameTarget() error {
	now, err := os.Stat(p.export.DataDir)
	if err == nil && !os.SameFile(now, p.into) {
		err = errors.New("data_dir was replaced after the check, so nothing was imported; check again")
	}
	return err
}

func (m *model) typeKey(msg tea.KeyPressMsg) tea.Cmd {
	f := &m.form
	switch msg.String() {
	case "enter":
		path := f.path
		return f.check(func() (*plan, error) { return prepareImport(path) })
	case "esc":
		f.reset()
		f.importing = false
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

// newKey handles the keys of the choice between scan and import, of a plan, and of a job.
func (m *model) newKey(key string) (done bool, cmd tea.Cmd) {
	switch j, f := m.job, &m.form; {
	case j == nil && m.copies():
		return false, nil
	case j == nil && f.plan != nil && key == "y":
		return true, m.start(*f.plan)
	case j == nil && f.plan != nil && key == "esc":
		f.reset()
	case j == nil && f.plan == nil && key == "s":
		return true, f.check(prepareScan)
	case j == nil && f.plan == nil && key == "i":
		f.reset()
		f.importing = true
	case j != nil && !j.finished && key == "x":
		j.stop()
	case j != nil && j.finished && key == "n":
		m.job = nil
	case j != nil && j.finished && j.err == nil && !j.replaced() && key == "o":
		return true, m.openScan(j.res.Path)
	default:
		return false, nil
	}
	m.scroll = 0
	return true, nil
}

// classifying is the phase after index.Finalizing. The new index is already published then.
const classifying index.Phase = "classifying"

// job is a scan or import started here. The fields from res to pending may only be read once done
// is closed, and the first three of them once progress has the classifying phase.
type job struct {
	plan
	cancel  context.CancelFunc
	latest  chan index.Progress // holds only the newest snapshot
	done    chan struct{}
	res     index.Built
	missing map[index.Reason]int64 // as in the new index, nil if unknown
	err     error

	late    bool // the request to stop came after the index was finished
	result  classify.Result
	pending error // why the new index is not classified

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
	endedMsg struct{ job *job }
)

func (m *model) start(p plan) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{plan: p, cancel: cancel, latest: make(chan index.Progress, 1), done: make(chan struct{})}
	m.job, m.form = j, form{path: m.form.path, request: m.form.request + 1}
	m.scroll = 0
	scanner, importer, classifier := m.scanner, m.importer, m.classifier
	// This isn't a tea.Cmd because those may never run if the program ends right now, and
	// then waiting for done would take forever.
	go func() {
		defer close(j.done)
		defer cancel()
		if j.err = j.build(ctx, scanner, importer); j.err != nil {
			return
		}
		j.late = ctx.Err() != nil
		if j.pending = j.classify(ctx, classifier); j.pending == nil {
			return
		}
		if replaced := index.CheckFile(j.res.Path, j.res.File); replaced != nil {
			j.pending = replaced // whatever failed, trying again would change another index
		} else if ctx.Err() != nil {
			j.pending = fmt.Errorf("stopped: %w", j.pending)
		}
	}()
	return j.next
}

func (j *job) build(ctx context.Context, scanner func(context.Context, walk.Request, func(index.Progress)) (index.Built, error),
	importer func(context.Context, gduimport.Request, func(index.Progress)) (gduimport.Result, error)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the %s crashed: %v", j.noun(), r)
		}
	}()
	if j.scan == nil {
		if err := j.sameTarget(); err != nil {
			return err
		}
		j.res, err = importer(ctx, j.export, j.report)
		return err
	}
	if j.res, err = scanner(ctx, *j.scan, j.report); err != nil {
		return err
	}
	if r, err := index.OpenFile(j.res.Path, j.res.File); err == nil {
		j.missing = r.Summary().Missing
		_ = r.Close() // it was only read
	}
	return nil
}

func (j *job) classify(ctx context.Context, run func(context.Context, classify.Request, func(classify.Progress)) (classify.Result, error)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the classification crashed: %v", r)
		}
	}()
	start := time.Now()
	report := func(classify.Progress) {
		j.report(index.Progress{Phase: classifying, Elapsed: j.res.Elapsed + time.Since(start),
			Dirs: j.res.Dirs, Files: j.res.Files, Allocated: j.res.Allocated, Warnings: j.res.Warnings})
	}
	report(classify.Progress{})
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	j.result, err = run(ctx, classify.Request{Path: j.res.Path, File: j.res.File, Home: home, Rules: j.rules, Now: start}, report)
	return err
}

// report replaces the waiting snapshot. It never blocks, because it is the only sender.
func (j *job) report(p index.Progress) { replace(j.latest, p) }

func replace[T any](latest chan T, p T) {
	select {
	case <-latest:
	default:
	}
	latest <- p
}

// next waits for one event. Update asks again after each progressMsg, so the endedMsg
// comes last and only once.
func (j *job) next() tea.Msg {
	select {
	case p := <-j.latest:
		return progressMsg{j, p}
	case <-j.done:
		return endedMsg{j}
	}
}

// stop asks the job to stop, unless it is known to be past that point.
func (j *job) stop() {
	if !j.finalizing() {
		j.stopping = true
		j.cancel()
	}
}

func (j *job) finalizing() bool { return j.progress.Phase == index.Finalizing }

// replaced reports whether a finished job's index was gone before it was classified.
func (j *job) replaced() bool { return errors.Is(j.pending, index.ErrReplaced) }

// title is the noun at the start of a sentence.
func (j *job) title() string {
	if j.scan != nil {
		return "Scan"
	}
	return "Import"
}

// outcome says how a finished job ended.
func (j *job) outcome() []string {
	switch {
	case j.err == nil:
		lines := []string{
			fmt.Sprintf("%s finished: %s in %s, %s allocated, in %s.", j.title(), count(j.res.Files, "file"),
				count(j.res.Dirs, "folder"), size(j.res.Allocated), j.res.Elapsed.Round(time.Millisecond)),
			"Index: " + clean(j.res.Path),
		}
		lines = append(lines, j.gaps()...)
		if j.late {
			lines = append(lines, "The request to stop came too late, so the "+j.noun()+" completed.")
		}
		if j.replaced() {
			return append(lines, "Not classified: "+errText(j.pending)+".",
				"If another file is there now, this "+j.noun()+" didn't change it. 4 lists the scans that are there.")
		}
		if j.pending != nil {
			return append(lines, "The new index is available, but not classified: "+errText(j.pending),
				"To classify it, run: "+clean(classify.Command(j.res.Path)))
		}
		return append(lines, j.result.String())
	case errors.Is(j.err, context.Canceled):
		lines := []string{j.title() + " stopped. The earlier scans are unchanged."}
		// index.Build joins a second error if it couldn't remove the unfinished index.
		if errs, ok := j.err.(interface{ Unwrap() []error }); ok && len(errs.Unwrap()) > 1 {
			lines = append(lines, "The unfinished index was not fully removed: "+errText(j.err))
		}
		return lines
	}
	return []string{j.title() + " failed: " + errText(j.err), "The earlier scans are unchanged."}
}

// gaps says what a finished job left out.
func (j *job) gaps() (lines []string) {
	n := j.res.Warnings
	if j.scan == nil {
		if n > 0 {
			lines = append(lines, "Missing: the contents of "+count(n, "folder")+" that gdu could not read.")
		}
		return lines
	}
	if n > 0 {
		lines = append(lines, count(n, "folder")+" could not be read, so some or all of the contents are missing:")
		for _, folder := range j.res.Unreadable {
			lines = append(lines, "  "+clean(folder))
		}
		if more := n - int64(len(j.res.Unreadable)); more > 0 {
			lines = append(lines, "  and "+humanize.Comma(more)+" more")
		}
	}
	if j.missing == nil {
		return append(lines, "The new index can't be read, so it is unknown which folders were skipped.")
	}
	for _, r := range slices.Sorted(maps.Keys(j.missing)) {
		if r != index.Unreadable { // listed above
			lines = append(lines, "Skipped: "+count(j.missing[r], "folder")+" "+missingText(r)+".")
		}
	}
	return lines
}

// classifies reports whether the running job is classifying the index at path.
func (m *model) classifies(path string) bool {
	return m.job != nil && !m.job.finished && m.job.progress.Phase == classifying && m.job.res.Path == path
}
