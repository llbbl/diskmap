package tui

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/llbbl/diskmap/internal/index"
)

const pageSize = 200

// node is a loaded folder or file. Folders load their children a page at a time.
type node struct {
	index.Entry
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
	root    *node // folder 0, which holds the scan's roots and has no row
	by      index.Order
	sel     *node
	note    bool // the selection is the line below sel's children, such as "Enter loads more"
	inspect bool
}

func newTree(path string, r *index.Reader) *tree {
	root := &node{open: true}
	return &tree{path: path, summary: r.Summary(), reader: r, root: root, sel: root, note: true}
}

type pageMsg struct {
	tree          *tree
	node          *node
	request       int
	offset, limit int
	entries       []index.Entry
	err           error
}

func (t *tree) load(n *node, offset, limit int) tea.Cmd {
	if n.cancel != nil {
		n.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.request++
	n.cancel, n.err = cancel, nil
	msg := pageMsg{tree: t, node: n, request: n.request, offset: offset, limit: limit}
	dir, by := n.Dir, t.by
	return func() tea.Msg {
		msg.entries, msg.err = t.reader.Children(ctx, dir, by, offset, limit)
		return msg
	}
}

// add puts a loaded page into its folder. Children that were already there keep their
// state, so changing the order doesn't collapse them or lose the selection.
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
		k.Entry = e
		kids = append(kids, k)
	}
	for _, k := range before {
		k.stop()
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
	return append(cmds, t.load(n, 0, min(index.MaxPage, max(pageSize, len(n.kids)))))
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

func (m *model) browseKey(key string) tea.Cmd {
	t := m.open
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
	case "s":
		if t.by == index.BySize {
			t.by = index.ByName
		} else {
			t.by = index.BySize
		}
		return tea.Batch(t.resort(t.root)...)
	case "esc":
		return m.show(homePage)
	}
	return nil
}

func (t *tree) collapse(n *node) {
	n.open = false
	n.stop()
}
