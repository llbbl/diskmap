package tui

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/index"
)

const pageSize = 200

// node is a loaded folder or file. Folders load their children a page at a time.
type node struct {
	index.Entry
	label   index.Label
	parent  *node
	kids    []*node
	open    bool
	all     bool // no more children to load
	err     error
	request int
	cancel  context.CancelFunc // set while a page is loading
}

// stop drops the pages that are still loading in n and below it.
func (n *node) stop() {
	for _, k := range n.kids {
		k.stop()
	}
	if n.cancel != nil {
		n.cancel()
		n.cancel = nil
		n.request++
		n.reset()
	}
}

func (n *node) reset() { n.kids, n.all = nil, false }

func (n *node) path() string {
	if n.parent == nil || n.parent.parent == nil {
		return n.Name // a root's name is its full path
	}
	return strings.TrimSuffix(n.parent.path(), "/") + "/" + n.Name
}

// tree is the open scan as shown in Browse.
type tree struct {
	path    string
	summary index.Summary
	reader  *index.Reader
	tagged  bool  // the index is classified
	root    *node // folder 0, which holds the scan's roots and has no row
	by      index.Order
	sel     *node
	note    bool // the selection is the line below sel's children, such as "Enter loads more"
	inspect bool
	top     bool  // go to the first row once the new order is loaded, unless another key is pressed
	goal    *goal // where the user wants to go, until it is reached or another key is pressed

	estimate *estimate // for sel, nil until the user asks for it
}

func newTree(path string, r *index.Reader) *tree {
	root := &node{open: true}
	_, err := r.Classification()
	return &tree{path: path, summary: r.Summary(), reader: r, tagged: err == nil, root: root, sel: root, note: true}
}

// swap goes on with a file that replaced the open one and has the same scan. Folders keep their
// IDs when an index is classified, so everything stays as it is on the screen.
func (t *tree) swap(r *index.Reader) []tea.Cmd {
	old := t.reader
	_, err := r.Classification()
	t.reader, t.tagged = r, err == nil
	return append(t.resort(t.root), closeReader(old))
}

type pageMsg struct {
	tree          *tree
	node          *node
	request       int
	offset, limit int
	entries       []index.Entry
	labels        map[int64]index.Label
	err           error
}

func (t *tree) load(n *node, offset, limit int) tea.Cmd {
	t.dropEstimate() // the reader has one connection, so the page would wait for it
	if n.cancel != nil {
		n.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.request++
	n.cancel, n.err = cancel, nil
	msg := pageMsg{tree: t, node: n, request: n.request, offset: offset, limit: limit}
	dir, by, reader := n.Dir, t.by, t.reader
	return func() tea.Msg {
		for len(msg.entries) < limit {
			size := min(index.MaxPage, limit-len(msg.entries))
			page, err := reader.Children(ctx, dir, by, offset+len(msg.entries), size)
			if err != nil {
				msg.entries, msg.err = nil, err
				return msg
			}
			msg.entries = append(msg.entries, page...)
			if len(page) < size {
				break
			}
		}
		var dirs []int64
		for _, e := range msg.entries {
			if e.Dir != 0 {
				dirs = append(dirs, e.Dir)
			}
		}
		msg.labels, msg.err = reader.Labels(ctx, dirs)
		return msg
	}
}

// add puts a loaded page into its folder. Children that were already there keep their
// state, so changing the order doesn't collapse them.
func (t *tree) add(msg pageMsg) tea.Cmd {
	n := msg.node
	if msg.request != n.request {
		return nil
	}
	n.cancel()
	n.cancel, n.err = nil, msg.err
	if msg.err != nil {
		if msg.offset == 0 {
			for s := t.sel; s != nil; s = s.parent {
				if s.parent == n {
					t.sel, t.note, t.inspect = n, true, false
				}
			}
			n.stop()
			n.reset()
		}
		return nil
	}
	type key struct {
		dir  int64
		name string
	}
	before := map[key]*node{}
	for _, k := range n.kids[msg.offset:] {
		before[key{k.Dir, k.Name}] = k
	}
	first := len(n.kids) == 0
	kids := slices.Clone(n.kids[:msg.offset])
	for _, e := range msg.entries {
		id := key{e.Dir, e.Name}
		k := before[id]
		if k == nil {
			k = &node{parent: n}
		}
		delete(before, id) // a damaged export can list a name twice
		k.Entry, k.label = e, msg.labels[e.Dir]
		kids = append(kids, k)
	}
	for _, k := range before {
		k.stop()
	}
	if n == t.root && t.top && len(kids) > 0 {
		t.sel, t.note, t.top = kids[0], false, false
	}
	n.kids, n.all = kids, len(msg.entries) < msg.limit

	for s := t.sel; s != nil; s = s.parent {
		if s.parent == n && !slices.Contains(kids, s) {
			t.sel, t.note, t.inspect = n, true, false
		}
	}
	if t.sel == n && t.note && len(kids) > msg.offset {
		t.sel, t.note = kids[msg.offset], false
	} else if t.sel == n && t.note && len(kids) > 0 {
		t.sel, t.note = kids[len(kids)-1], false
	}
	if n == t.root && first && len(kids) == 1 {
		return t.expand(kids[0])
	}
	return nil
}

func (t *tree) expand(n *node) tea.Cmd {
	n.open = true
	if n.all || len(n.kids) > 0 {
		return nil
	}
	return t.load(n, 0, pageSize)
}

// resort reloads every visible folder in the new order. The rest load again when opened.
func (t *tree) resort(n *node) (cmds []tea.Cmd) {
	if !n.open {
		n.kids, n.all = nil, false
		return nil
	}
	for _, k := range n.kids {
		cmds = append(cmds, t.resort(k)...)
	}
	return append(cmds, t.load(n, 0, max(pageSize, len(n.kids))))
}

// estimate is what removing a folder would free.
type estimate struct {
	node   *node
	cancel context.CancelFunc
	done   bool
	index.Reclaim
	err error
}

type estimatedMsg struct {
	estimate *estimate
	reclaim  index.Reclaim
	err      error
}

// startEstimate asks about the selected folder, unless its estimate is running or shown already.
func (t *tree) startEstimate() tea.Cmd {
	if t.estimate != nil && t.estimate.err == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	e, dir, reader := &estimate{node: t.sel, cancel: cancel}, t.sel.Dir, t.reader
	t.estimate = e
	return func() tea.Msg {
		reclaim, err := reader.Reclaim(ctx, []int64{dir}, nil)
		return estimatedMsg{e, reclaim, err}
	}
}

func (t *tree) dropEstimate() {
	if t.estimate != nil {
		t.estimate.cancel()
		t.estimate = nil
	}
}

func (m *model) estimated(msg estimatedMsg) {
	if e := msg.estimate; m.open != nil && m.open.estimate == e {
		e.cancel()
		e.done, e.Reclaim, e.err = true, msg.reclaim, msg.err
	}
}

// checkEstimate drops the estimate once its folder is no longer the selected row in Browse, or the user quits.
func (m *model) checkEstimate() {
	if t := m.open; t != nil && t.estimate != nil && (m.leaving || m.page != browsePage || t.sel != t.estimate.node || t.note) {
		t.dropEstimate()
	}
}

// row is a line in Browse: a node, or the note below a folder's children.
type row struct {
	n     *node
	note  bool
	depth int
}

// rows returns the visible rows and the position of the selected one.
func (t *tree) rows() (rows []row, at int) {
	var walk func(n *node, depth int)
	walk = func(n *node, depth int) {
		for _, k := range n.kids {
			rows = append(rows, row{k, false, depth})
			if k.open {
				walk(k, depth+1)
			}
		}
		if n.cancel != nil || n.err != nil || !n.all || len(n.kids) == 0 || n.Missing != "" {
			rows = append(rows, row{n, true, depth})
		}
	}
	walk(t.root, 0)
	at = slices.IndexFunc(rows, func(r row) bool { return r.n == t.sel && r.note == t.note })
	return rows, max(0, at)
}

// goal is a folder or file to select, however far down in the tree it is.
type goal struct {
	dir   int64
	path  string  // of dir, which shows that it is the right one
	open  bool    // show what is in it, too
	file  string  // the name of a file directly in it to select instead, or empty
	chain []int64 // the folders that lead there, nil until they are known
}

type chainMsg struct {
	goal   *goal
	reader *index.Reader // that was asked
	chain  []int64
	err    error
}

// find selects what to says once the folders above it are loaded.
func (t *tree) find(to goal) tea.Cmd {
	g, reader := &to, t.reader
	t.goal, t.inspect = g, false
	return func() tea.Msg {
		chain, err := reader.Chain(context.Background(), g.dir)
		return chainMsg{g, reader, chain, err}
	}
}

func (m *model) found(msg chainMsg) tea.Cmd {
	if m.open == nil || msg.goal != m.open.goal {
		return nil
	}
	if msg.err != nil && msg.reader != m.open.reader {
		return m.open.find(*msg.goal) // swap closed the reader meanwhile
	}
	if msg.err != nil {
		m.open.goal = nil
		m.notice = "Can't find this folder: " + errText(msg.err)
		return nil
	}
	msg.goal.chain = msg.chain
	return m.seek()
}

// seek goes down to the goal as far as folders are loaded, and then loads what it needs next.
// ponytail: it loads all rows before the goal, so a folder far down among 100,000 takes a while.
// If that matters, ask the index for the position first.
func (m *model) seek() tea.Cmd {
	t := m.open
	if t.goal == nil || t.goal.chain == nil {
		return nil
	}
	n := t.root
	for _, id := range t.goal.chain {
		n.open = true
		if n.cancel != nil {
			return nil // the page that is loading leads here again
		}
		i := slices.IndexFunc(n.kids, func(k *node) bool { return k.Dir == id })
		if i < 0 && !n.all && n.err == nil {
			return t.load(n, len(n.kids), index.MaxPage)
		}
		if i < 0 {
			t.goal, t.sel, t.note = nil, n, n.err != nil || n == t.root
			m.notice = "This folder is not in the list of the one above it."
			if n.err != nil {
				m.notice = "The folders above this one can't be read."
			}
			return nil
		}
		n = n.kids[i]
	}
	// The root has the name that the export gave it, such as one with a slash at the end.
	if filepath.Clean(n.path()) != filepath.Clean(t.goal.path) {
		t.goal = nil
		m.notice = "Another program has changed this scan, so the folder can't be shown."
		return nil
	}
	if file := t.goal.file; file != "" {
		n.open = true
		if n.cancel != nil {
			return nil
		}
		i := slices.IndexFunc(n.kids, func(k *node) bool { return k.Dir == 0 && k.Name == file })
		if i < 0 && !n.all && n.err == nil {
			return t.load(n, len(n.kids), index.MaxPage)
		}
		if i >= 0 {
			n = n.kids[i]
		} else {
			m.notice = "This file is not in the list of its folder."
			if n.err != nil {
				m.notice = "The folder of this file can't be read."
			}
		}
	}
	open := t.goal.open
	t.goal, t.sel, t.note = nil, n, false
	if open {
		return t.expand(n)
	}
	return nil
}

func (m *model) browseKey(key string) tea.Cmd {
	t := m.open
	t.goal, t.top = nil, false
	if t.inspect {
		if key == "esc" || key == "backspace" || key == "left" || key == "enter" {
			t.inspect, m.scroll = false, 0
		} else {
			m.scrollBy(key)
		}
		return nil
	}
	rows, at := t.rows()
	if to, ok := move(key, at, len(rows), m.pageStep()); ok {
		t.sel, t.note = rows[to].n, rows[to].note
		return nil
	}
	n := rows[at].n
	folder := !rows[at].note && n.Dir != 0
	switch key {
	case "enter":
		switch {
		case rows[at].note && n.cancel == nil && !n.all:
			return t.load(n, len(n.kids), pageSize)
		case folder && !n.open:
			return t.expand(n)
		case folder:
			t.collapse(n)
		case !rows[at].note:
			t.inspect, m.scroll = true, 0
		}
	case "right", "l":
		if folder && !n.open {
			return t.expand(n)
		}
		if folder { // the row below an open folder is always inside it
			t.sel, t.note = rows[at+1].n, rows[at+1].note
		}
	case "left", "h", "backspace":
		if folder && n.open {
			t.collapse(n)
		} else if rows[at].note && n != t.root {
			t.note = false
		} else if !rows[at].note && n.parent != t.root {
			t.sel = n.parent
		}
	case "i":
		if !rows[at].note {
			t.inspect, m.scroll = true, 0
		}
	case "e":
		if folder {
			return t.startEstimate()
		}
	case "s":
		t.by = (t.by + 1) % index.Order(len(orderNames))
		t.sel, t.note, t.top = rows[0].n, rows[0].note, true
		return tea.Batch(t.resort(t.root)...)
	case "esc":
		return m.show(m.back)
	}
	return nil
}

func (t *tree) collapse(n *node) {
	n.open = false
	n.stop()
}
