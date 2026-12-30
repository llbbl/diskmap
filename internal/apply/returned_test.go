package apply

import (
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// returns records that a copy back of these moves began, and with finished also that it ended.
func (w *world) returns(finished bool, ids ...string) {
	w.t.Helper()
	r, err := moves.Open(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	for _, id := range ids {
		must(w.t, r.BeginReturn(id))
		if finished {
			must(w.t, r.Change(id, moves.Returned))
		}
	}
	must(w.t, r.Close())
}

// began records that a copy back of m began, and makes its staging folder.
func (w *world) began(m moves.Move) {
	w.t.Helper()
	w.returns(false, m.ID)
	must(w.t, os.MkdirAll(backStaging(m), 0o700))
}

func (w *world) moveOf(entry string) moves.Move {
	w.t.Helper()
	list := w.moves()
	i := slices.IndexFunc(list, func(m moves.Move) bool { return m.Entry == entry })
	if i < 0 {
		w.t.Fatalf("no move of %s in %+v", entry, list)
	}
	return list[i]
}

// What is at the original place still passes every other check of a removal here.
func TestRemove_NeverAfterACopyBack(t *testing.T) {
	t.Parallel()
	for name, finished := range map[string]bool{"finished": true, "interrupted": false} {
		for _, states := range [][]moves.State{nil, {moves.Removing}} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				w := copied(t, plan.Folder, plan.Files)
				first, second := w.moveOf("e0").ID, w.moveOf("e1").ID
				old := w.code()
				w.change(first, states...)
				w.returns(finished, first)
				home, drive := snapshot(t, w.home), snapshot(t, w.drive)

				checked, err := w.check()
				if err != nil || checked.Plan != nil || len(checked.Before) != 2 || len(checked.Removable) != 1 || checked.Removable[0].ID != second {
					t.Fatalf("%+v, %v", checked, err)
				}
				const title = "Copied back, or a copy back began. This plan doesn't copy these again, and removes nothing at their original place:"
				if said := texts(checked.Earlier(w.home)); len(said) < 2 || said[0] != title || !strings.HasSuffix(said[1], "  ~/0") ||
					slices.Contains(said, "              A copy back to the original place began and isn't recorded as finished.") == finished {
					t.Errorf("said %q", said)
				}
				_, err = Remove(t.Context(), w.request(), old)
				w.fails(err, "the code doesn't approve removing")

				if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 || res.Gone[0].Move.ID != second || len(res.Before)+len(res.Left) != 0 {
					t.Errorf("%+v, %v", res, err)
				}
				w.remains(allOfFolder)

				w.returns(true, second)
				for _, code := range []string{old, w.code()} {
					_, err = Remove(t.Context(), w.request(), code)
					w.fails(err, "a copy back began, so nothing is removed at its original place")
				}
				source, _ := w.entry(0)
				for path, was := range snapshot(t, source) {
					if home[path] != was {
						t.Errorf("%s changed", path)
					}
				}
				equal(t, "copies", drive, snapshot(t, w.drive))
			})
		}
	}
}

func TestRun_NotCopiedAgainAfterACopyBack(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Files)
	w.returns(true, w.moveOf("e0").ID)
	w.returns(false, w.moveOf("e1").ID)
	// Without its copy, any other move would be given up and copied again, or stop the run.
	for i := range 2 {
		_, target := w.entry(i)
		must(t, os.RemoveAll(target))
	}
	before := w.moves()
	res, err := Run(t.Context(), w.request(), w.request().File.Code)
	if err != nil || len(res.Before) != 2 || len(res.Copied)+len(res.Left) != 0 || !slices.Equal(before, w.moves()) {
		t.Fatalf("%+v, %v, now %+v", res, err, w.moves())
	}
	lines, err := res.Lines(t.Context(), w.home, nil)
	if said := texts(lines); err != nil || !slices.Contains(said, "Copied back before:") || !slices.Contains(said, "Copied before with this file:") {
		t.Errorf("said %q, %v", said, err)
	}
}

func TestRun_NewPlanAfterACopyBack(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder, plan.Files)
	must1(w.run(t.Context()))
	old := w.path
	list := w.moves()
	w.returns(true, list[0].ID, list[1].ID)
	w.path = must1(w.again().Save(t.Context(), w.data))
	res, err := w.run(t.Context())
	if err != nil || len(res.Adopted) != 2 || len(res.Before)+len(res.Notes) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	w.has(map[string]int{"returned": 2, "verified": 2})
	if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 2 {
		t.Errorf("%+v, %v", res, err)
	}
	w.has(map[string]int{"returned": 2, "done": 2})
	w.path = old
	if checked, err := w.check(); err != nil || len(checked.Before) != 2 || len(checked.Removable) != 0 {
		t.Errorf("the old plan: %+v, %v", checked, err)
	}
}

func TestAudit_Returned(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	source, target := w.entry(0)
	id := w.moveOf("e0").ID
	w.change(id, moves.Removing, moves.Done)
	must(t, os.RemoveAll(source), os.Remove(target+"/a"))
	staging := w.home + "/.diskmap-staging/" + id
	must(t, os.MkdirAll(staging, 0o700))
	if a := w.audited(); a.BackStaging != "" || !a.Wrong() {
		t.Errorf("before a copy back: %+v", a)
	}
	w.returns(false, id)
	if a := w.audited(); a.BackStaging != staging || a.found() != "intact 1, missing [a]" || a.source() == "" || !a.Wrong() {
		t.Errorf("interrupted: %+v", a)
	}
	w.returns(true, id)
	a := w.audited()
	if a.BackStaging != staging || a.found() != "intact 1, missing [a]" || a.Kept+len(a.Gone)+len(a.Altered)+len(a.Unseen)+len(a.Lost()) != 0 || a.Wrong() {
		t.Errorf("returned: %+v", a)
	}
	w.volume.Mounted = false
	res, err := w.audit(t.Context(), nil)
	if err != nil || len(res.Away) != 1 || res.Away[0].Moves != 1 || res.Away[0].Alone != 0 || res.Moves[0].Wrong() {
		t.Errorf("away: %+v, %v", res, err)
	}
}

func TestBack_AfterACopyBack(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.Free = 100 << 30
	source, _ := w.entry(0)
	id := w.moveOf("e0").ID
	must(t, os.RemoveAll(source))
	w.returns(false, id)
	if b := w.back(w.lookup); b.Next != RunCopy || !slices.ContainsFunc(texts(b.Lines(w.home)), func(line string) bool {
		return strings.HasPrefix(line, "An earlier copy back was interrupted, unless it is still running. ")
	}) {
		t.Errorf("%+v", b)
	}
	w.returns(true, id)
	b := w.back(w.lookup)
	if b.codes() != BackAlready {
		t.Fatalf("%+v", b.Obstacles)
	}
	for _, want := range []string{"already copied back to", "make a new plan with: diskmap plan --save"} {
		if !strings.Contains(b.Obstacles[0].Reason+" "+b.Obstacles[0].Advice, want) {
			t.Errorf("%q is not in %+v", want, b.Obstacles)
		}
	}
	must(t, os.Rename(w.home, w.base+"/away")) // which is no reason to say more
	if b := w.back(w.lookup); b.codes() != BackAlready {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_OneRecordFileUnusable(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		do    func(w *world, path string)
		codes string
	}{
		"newer":   {func(w *world, path string) { w.sql(path, "PRAGMA user_version = 1000") }, BackRecord},
		"damaged": {func(w *world, path string) { must(w.t, os.WriteFile(path, []byte("x"), 0o600)) }, BackRecord},
		"missing": {func(w *world, path string) { must(w.t, os.Remove(path)) }, ""},
	} {
		for _, dir := range []string{"/data", "/conf"} {
			t.Run(name+dir, func(t *testing.T) {
				t.Parallel()
				w := copied(t, plan.Folder)
				w.volume.Free = 100 << 30
				source, _ := w.entry(0)
				must(t, os.RemoveAll(source))
				tc.do(w, w.base+dir+"/moves.db")
				b := w.back(w.lookup)
				if b.codes() != tc.codes || len(b.Notes) != 1 {
					t.Errorf("notes %q, %+v", b.Notes, b.Obstacles)
				}
				r, err := moves.Open(w.data, w.base+"/conf/config.toml")
				if (err != nil) != (tc.codes != "") {
					t.Errorf("a run would get %v", err)
				}
				if err == nil {
					must(t, r.Close())
				}
			})
		}
	}
}

// Without the mark, a run of any plan to the same drive finishes or removes what the first one left there.
func TestRun_AnotherPlanLeavesACopyBackAlone(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"published clip", "published"} {
		for name, finished := range map[string]bool{"finished": true, "interrupted": false} {
			t.Run(step+", "+name, func(t *testing.T) {
				t.Parallel()
				w, staging, target := stopped(t, plan.Files, step)
				first := w.moves()[0]
				w.returns(finished, first.ID)
				first = w.moves()[0]
				w.only(plan.Folder)
				left, copy := snapshot(t, staging), snapshot(t, target)

				if checked, err := w.check(); err != nil || len(checked.Notes)+len(checked.Interrupted)+len(checked.Before) != 0 {
					t.Errorf("check: %+v, %v", checked, err)
				}
				if res, err := w.run(t.Context()); err != nil || len(res.Copied) != 1 || len(res.Notes)+len(res.Before) != 0 {
					t.Errorf("run: %+v, %v", res, err)
				}
				if checked, err := w.check(); err != nil || len(checked.Notes) != 0 {
					t.Errorf("check after the run: %+v, %v", checked, err)
				}
				equal(t, "the staging folder", left, snapshot(t, staging))
				equal(t, "the target", copy, snapshot(t, target))
				if !slices.Contains(w.moves(), first) {
					t.Errorf("the record had %+v and has %+v", first, w.moves())
				}
			})
		}
	}
}

func TestBack_RecordIsBeingWritten(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.Free = 100 << 30
	source, _ := w.entry(0)
	must(t, os.RemoveAll(source))
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	id := w.moveOf("e0").ID
	db := must1(sql.Open("sqlite", "file:"+w.base+"/conf/moves.db?mode=rw&_txlock=exclusive"))
	tx := must1(db.Begin())
	b, err := CheckBack(t.Context(), cfg, w.lookup, id)
	must(t, err, tx.Rollback(), db.Close())
	if b.codes() != BackRecord || !strings.Contains(b.Obstacles[0].Reason, "is being written right now") || b.Obstacles[0].Advice != "Try again once that is done." {
		t.Errorf("notes %q, %+v", b.Notes, b.Obstacles)
	}
	if b := w.back(w.lookup); b.codes() != "" {
		t.Errorf("after that: %+v", b.Obstacles)
	}
}
