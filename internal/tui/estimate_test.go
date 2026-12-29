package tui

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

const (
	estimating = "Estimating what removing this folder would free…"
	browseKeys = "? help  ↑↓ move  → open  ← back  i details  e estimate  s sort (by size)  q quit"
	// In linked, one file has another link in plain, and is larger than the space it takes up.
	forEstimates = `[1,2,{"timestamp":1700000000},[{"name":"/home/me"},{"name":"top.bin","asize":4096,"dsize":4096},
[{"name":"linked"},{"name":"a","asize":30064771072,"dsize":30064771072},{"name":"b","asize":13958643712,"dsize":2147483648,"ino":7,"hlnkc":true}],
[{"name":"plain"},{"name":"c","asize":1000,"dsize":4096},{"name":"d","asize":13958643712,"dsize":2147483648,"ino":7,"hlnkc":true}],
[{"name":"single"},{"name":"e","asize":1000,"dsize":8192}],[{"name":"empty"}]]]`
)

func setupEstimate(t *testing.T) (a *app, dataDir, path string) {
	t.Helper()
	a, dataDir = setup(t)
	path = add(t, dataDir, forEstimates).Path
	a.settle(a.Init())
	a.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	a.press("2")
	return a, dataDir, path
}

// footer returns what is below the rows of Browse.
func (a *app) footer() string {
	l := a.layout()
	return strings.TrimSpace(strings.Join(strings.Split(a.text(), "\n")[len(l.head)+l.rows:], "\n"))
}

func (a *app) wantFooter(want ...string) {
	a.t.Helper()
	if got, want := a.footer(), strings.Join(append(want, browseKeys), "\n"); got != want {
		a.t.Errorf("footer:\n%s\nwant:\n%s", got, want)
	}
}

func TestEstimate_StartsOnlyOnTheKey(t *testing.T) {
	a, _, _ := setupEstimate(t)
	for range 6 {
		a.press("down")
		if a.open.estimate != nil {
			t.Fatal("moving started an estimate")
		}
	}
	a.choose("linked/")
	a.wantFooter()
	cmd := a.send(key("e"))
	a.wantFooter(estimating)
	if a.send(key("e")) != nil {
		t.Error("a second e started another query")
	}
	a.settle(cmd)
	a.wantFooter("Would free about 28 GiB if removed. 30 GiB allocated, 41 GiB in size.",
		"Unsure: the scan doesn't say how many hard links each file has; some files take",
		"up less space than their size, as sparse, compressed and cloud files do.",
		"Clones, snapshots and later changes can make that less.")
	a.choose("single/")
	a.press("e")
	a.wantFooter("Would free about 8.0 KiB if removed. 8.0 KiB allocated, 1000 B in size.", text.Caveat)
}

func TestEstimate_OnlyForFolders(t *testing.T) {
	a, _, _ := setupEstimate(t)
	a.choose("top.bin")
	if a.send(key("e")) != nil || a.open.estimate != nil {
		t.Error("e started an estimate for a file")
	}
	a.wantFooter()
	a.choose("empty/")
	a.press("enter", "e")
	a.wantFooter("Would free about 0 B if removed. 0 B allocated, 0 B in size.", text.Caveat)
	a.press("down")
	a.wantFooter()
	if a.send(key("e")) != nil || a.open.estimate != nil {
		t.Error("e started an estimate for the note below a folder")
	}
}

func TestEstimate_EndsWithItsRow(t *testing.T) {
	for name, act := range map[string]func(a *app, dataDir, path string){
		"move":        func(a *app, _, _ string) { a.press("down") },
		"to parent":   func(a *app, _, _ string) { a.press("left") },
		"open folder": func(a *app, _, _ string) { a.press("enter") },
		"sort":        func(a *app, _, _ string) { a.press("s") },
		"esc":         func(a *app, _, _ string) { a.press("esc") },
		"page":        func(a *app, _, _ string) { a.press("5") },
		"tab":         func(a *app, _, _ string) { a.press("tab") },
		"same scan, classified": func(a *app, _, path string) {
			classified(a.t, path)
			reader := a.open.reader
			a.press("r")
			if a.open.reader == reader {
				a.t.Error("the index was not replaced")
			}
		},
		"another scan": func(a *app, dataDir, _ string) {
			reader := a.open.reader
			a.settle(a.openScan(add(a.t, dataDir, second).Path))
			if a.open.reader == reader {
				a.t.Error("the other scan was not opened")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, running := range []bool{true, false} {
				a, dataDir, path := setupEstimate(t)
				a.choose("linked/")
				cmd := a.send(key("e"))
				if !running {
					a.settle(cmd)
					a.shows("Would free about 28 GiB")
				}
				e, reader := a.open.estimate, a.open.reader
				act(a, dataDir, path)
				a.press("2")
				if a.open.estimate != nil {
					t.Errorf("running %v: the estimate is still there", running)
				}
				if running {
					msg := cmd().(estimatedMsg)
					if msg.estimate != e || msg.err == nil || a.open.reader == reader && !errors.Is(msg.err, context.Canceled) {
						t.Errorf("err = %v, want it cancelled", msg.err)
					}
					a.settle(a.send(msg))
				}
				for _, line := range []string{"Estimating", "Would free", "Can't estimate", "Clones"} {
					a.hides(line)
				}
			}
		})
	}
}

func TestEstimate_DropsLateReplies(t *testing.T) {
	a, _, _ := setupEstimate(t)
	a.choose("linked/")
	late := a.send(key("e"))()
	a.choose("single/")
	next := a.send(key("e"))
	a.send(late)
	a.wantFooter(estimating)
	a.settle(next)
	a.shows("Would free about 8.0 KiB")
	a.send(late)
	a.shows("Would free about 8.0 KiB")
}

func TestEstimate_ShowsAnError(t *testing.T) {
	a, _, path := setupEstimate(t)
	good := a.open.reader
	broken, err := index.Open(path)
	if err := errors.Join(err, broken.Close()); err != nil {
		t.Fatal(err)
	}
	a.open.reader = broken
	a.choose("single/")
	a.press("e")
	a.shows("Can't estimate this folder. e tries again. ", "database is closed")
	a.hides("Would free")
	a.open.reader = good
	a.press("e")
	a.shows("Would free about 8.0 KiB")
}

// The estimate here never ends by itself, and the reader has one connection.
func TestEstimate_FreesTheReader(t *testing.T) {
	replace := func(same bool) func(a *app, path string) {
		return func(a *app, path string) {
			r, err := index.Open(path)
			if err != nil {
				a.t.Fatal(err)
			}
			old := a.open.reader
			a.settle(a.send(openedMsg{request: a.opening, path: path, reader: r, same: same}))
			if _, err := old.Children(a.t.Context(), 0, index.BySize, 0, 1); err == nil || a.open.reader != r {
				a.t.Errorf("the old reader is still in use, err = %v", err)
			}
			a.shows("linked/")
		}
	}
	for name, act := range map[string]func(a *app, path string){
		"swap":         replace(true),
		"another scan": replace(false),
		"list a folder": func(a *app, _ string) {
			a.press("down", "enter", "down")
			a.shows("- plain/", "> ")
			if a.open.sel.Name != "d" {
				a.t.Errorf("selected %q, want the first file in plain", a.open.sel.Name)
			}
		},
		"list the same folder": func(a *app, _ string) {
			a.press("enter")
			a.shows("28 GiB", "- linked/")
			if len(a.open.sel.kids) != 2 {
				a.t.Errorf("%d entries in the folder, want 2", len(a.open.sel.kids))
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, dataDir := setup(t)
			path := add(t, dataDir, forEstimates).Path
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			// Listing a folder doesn't read nlink, so only an estimate runs into this.
			_, err = db.Exec(`ALTER TABLE files RENAME TO stored; CREATE VIEW files AS SELECT rowid, dir_id, name, size, allocated, mtime, dev, ino,
				(WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT max(i) FROM n) AS nlink FROM stored`)
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			a.settle(a.Init())
			a.press("2")
			a.choose("linked/")
			cmd := a.send(key("e"))
			ended := make(chan tea.Msg, 1)
			go func() { ended <- cmd() }()
			select {
			case msg := <-ended:
				t.Fatalf("the estimate ended: %+v", msg)
			case <-time.After(100 * time.Millisecond):
			}
			act(a, path)
			select {
			case msg := <-ended:
				if err := msg.(estimatedMsg).err; err == nil {
					t.Error("the estimate has a result")
				}
				a.send(msg)
				a.hides("Can't estimate")
			case <-time.After(30 * time.Second):
				t.Fatal("the estimate still runs")
			}
		})
	}
}

func TestEstimate_OnlyInTheFooterOfBrowse(t *testing.T) {
	a, _, _ := setupEstimate(t)
	for _, page := range []string{"1", "3", "4", "5", "6"} {
		a.press(page)
		before := a.text()
		a.open.estimate = &estimate{node: a.open.sel, cancel: func() {}, done: true}
		if a.text() != before {
			t.Errorf("page %s changed:\n%s", page, a.text())
		}
		a.open.estimate = nil
	}
	a.press("2")
	a.choose("single/")
	a.press("?")
	help := a.text()
	a.press("?", "e", "?")
	if a.text() != help {
		t.Errorf("the help changed:\n%s", a.text())
	}
	a.press("?")
	a.shows("Would free about 8.0 KiB", text.Caveat)
}

func TestEstimate_LeavesRoomForTheRow(t *testing.T) {
	a, _, _ := setupEstimate(t)
	a.choose("linked/")
	a.press("e")
	a.notice = strings.Repeat("notice ", 50)
	for _, size := range [][2]int{{80, 24}, {80, 12}, {40, 8}, {20, 5}, {10, 3}} {
		a.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		a.shows(">")
		lines := strings.Split(a.text(), "\n")
		if len(lines) > size[1] {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > size[0] {
				t.Errorf("%v: too wide: %q", size, line)
			}
		}
	}
	a.notice = ""
	for _, tc := range []struct {
		width, height int
		want          string
	}{
		{80, 12, `Would free about 28 GiB if removed. 30 GiB allocated, 41 GiB in size.
Unsure: the scan doesn't say how many hard links each file has; some files take…
Clones, snapshots and later changes can make that less.`},
		{80, 8, `Would free about 28 GiB if removed. 30 GiB allocated, 41 GiB in size.
Unsure: the scan doesn't say how many hard links each file has; some files take…
Clones, snapshots and later changes can make that less.`},
		{40, 24, `Would free about 28 GiB if removed. 30
GiB allocated, 41 GiB in size.
Unsure: the scan doesn't say how many
hard links each file has; some files…
Clones, snapshots and later changes can
make that less.`},
		{20, 5, `Would free about 28
GiB if removed. 30
GiB allocated, 41…`},
	} {
		a.send(tea.WindowSizeMsg{Width: tc.width, Height: tc.height})
		a.shows("> ")
		if got := a.footer(); !strings.HasPrefix(got, tc.want+"\n?") {
			t.Errorf("%dx%d has the footer:\n%s\nwant:\n%s", tc.width, tc.height, got, tc.want)
		}
	}
}

func TestEstimate_StopsWhenQuitting(t *testing.T) {
	cancelled := func(t *testing.T, cmd tea.Cmd) {
		t.Helper()
		if err := cmd().(estimatedMsg).err; !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want it cancelled", err)
		}
	}
	t.Run("at once", func(t *testing.T) {
		a, _, _ := setupEstimate(t)
		cmd := a.send(key("e"))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_ = run(ctx, cancel, a.model, io.Discard, tea.WithInput(nil), tea.WithOutput(io.Discard))
		cancelled(t, cmd)
	})
	t.Run("after a copy", func(t *testing.T) {
		a, _, _ := setupEstimate(t)
		a.run = &applyRun{cancel: func() {}}
		cmd := a.send(key("e"))
		a.press("q")
		if a.open.estimate == nil {
			t.Error("the question alone stopped the estimate")
		}
		a.press("x")
		if a.quit || !a.leaving {
			t.Fatalf("quit = %v, leaving = %v", a.quit, a.leaving)
		}
		cancelled(t, cmd)
	})
}

func TestEstimate_StaysMeanwhile(t *testing.T) {
	a, _, _ := setupEstimate(t)
	a.choose("single/")
	a.press("e")
	const line = "Would free about 8.0 KiB if removed. 8.0 KiB allocated, 1000 B in size."
	a.wantFooter(line, text.Caveat)
	a.settle(a.refresh())
	a.wantFooter(line, text.Caveat)

	a.job = &job{}
	a.send(progressMsg{a.job, index.Progress{Files: 7}})
	a.wantFooter(line, text.Caveat, a.status())
	a.job, a.run = nil, &applyRun{cancel: func() {}}
	a.send(runProgressMsg{a.run, runProgress{ended: 1}})
	a.wantFooter(line, text.Caveat, a.runStatus())
	a.notice = "Something happened."
	a.wantFooter(line, text.Caveat, a.notice, a.runStatus())

	a.press("i")
	a.shows("Path         /home/me/single", line, text.Caveat)
	a.press("esc")
	a.shows(line)
}

func TestEstimate_IsInTheKeysAndHints(t *testing.T) {
	a, _, _ := setupEstimate(t)
	a.wantFooter()
	for _, back := range []page{reportsPage, historyPage} {
		a.back = back
		a.shows("esc ", "  i details  e estimate  s sort (by size)  ? help")
	}
	for _, page := range []string{"1", "3", "4", "5", "6"} {
		a.press(page)
		a.hides("i details")
		a.hides("e estimate")
	}
	if !strings.Contains(helpText, "\n  e                    estimate what removing the folder would free\n") {
		t.Error("the help lacks e")
	}
}
