package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// present is a world whose record is empty and whose plan has an entry of each kind. Those in there are at their target
// already, as if something else had copied them.
func present(t *testing.T, there ...plan.Kind) *world {
	t.Helper()
	w := newWorld(t)
	_, err := w.run(t.Context())
	must(t, err)
	for kind, target := range map[plan.Kind]string{plan.Folder: "/Docs", plan.Files: "/Videos"} {
		if !slices.Contains(there, kind) {
			if kind == plan.Folder { // it is read-only
				must(t, os.Chmod(w.drive+"/Docs/old", 0o755))
			}
			must(t, os.RemoveAll(w.drive+target))
		}
	}
	w.forgetMoves()
	must(t, os.RemoveAll(w.drive+"/.diskmap-staging"))
	var saved struct {
		Index string `json:"index"`
	}
	must(t, json.Unmarshal(must1(os.ReadFile(w.path)), &saved))
	made, err := plan.Make(t.Context(), plan.Request{Index: saved.Index, Home: w.home, Config: must1(config.LoadFile(w.base + "/conf/config.toml")),
		LastUsed: longAgo, Volume: w.lookup})
	must(t, err)
	if len(made.Seen) != len(there) || len(made.Entries) != 2-len(there) {
		t.Fatalf("entries %+v, seen %+v, undecided %+v", made.Entries, made.Seen, made.Undecided)
	}
	w.path, err = made.Save(t.Context(), w.data)
	must(t, err)
	w.originals, w.steps = snapshot(t, w.home), nil
	return w
}

// forgetMoves removes the record.
func (w *world) forgetMoves() {
	w.t.Helper()
	for _, dir := range []string{w.data, w.base + "/conf"} {
		must(w.t, os.Remove(dir+"/moves.db"), os.Remove(dir+"/moves.lock"))
	}
}

func (w *world) moves() []moves.Move {
	w.t.Helper()
	list, err := moves.Read(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	return list.Moves
}

// open opens the record as a run does.
func (w *world) open() *run {
	w.t.Helper()
	r, err := start(w.request())
	must(w.t, err)
	r.record, err = moves.Open(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	return r
}

// texts has the lines as they are printed.
func texts(lines []Line) (all []string) {
	for _, l := range lines {
		all = append(all, strings.Repeat(" ", l.Indent)+l.Text)
	}
	return all
}

func TestRun_AdoptsWhatIsThere(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder, plan.Files)
	checked, err := w.check()
	must(t, err)
	if len(checked.Plan.Entries) != 0 || len(checked.Plan.Seen) != 2 || checked.Work() != "read and record what is already there" {
		t.Fatalf("%+v, %q", checked.Plan, checked.Work())
	}
	drive := snapshot(t, w.drive)
	res, err := w.run(t.Context())
	if err != nil || len(res.Adopted) != 2 || len(res.Before)+len(res.Copied)+len(res.Refused)+len(res.Left) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
	list := w.moves()
	for _, m := range list {
		files, err := moves.ReadFiles(w.data, w.base+"/conf/config.toml", m)
		must(t, err)
		if !m.Adopted || m.State != moves.Verified || m.VolumeUUID != "U-1" || m.Plan != w.request().File.Hash || len(files) == 0 {
			t.Errorf("move %+v with %d files", m, len(files))
		}
	}
	if len(list) != 2 {
		t.Errorf("%d moves", len(list))
	}
	lines, err := res.Lines(t.Context(), w.home, nil)
	if err != nil || len(lines) != 2 || lines[1].Text != Untouched ||
		!strings.HasPrefix(lines[0].Text, "Read and recorded 2 folders with ") || !strings.HasSuffix(lines[0].Text, ", not copied. Both sides have the same contents.") {
		t.Errorf("lines %q, %v", texts(lines), err)
	}

	res, err = w.run(t.Context())
	if err != nil || len(res.Before) != 2 || len(res.Adopted) != 0 {
		t.Errorf("again: %+v, %v", res, err)
	}
	lines, _ = res.Lines(t.Context(), w.home, nil)
	if got := texts(lines); got[len(got)-2] != "Everything in this plan was copied or recorded before." || !slices.Contains(got, strings.Repeat(" ", 14)+Adopted) ||
		!slices.Contains(got, strings.Repeat(" ", 14)+"at "+w.drive+"/Docs/old") {
		t.Errorf("lines %q", got)
	}
	equal(t, "the drive after another run", drive, snapshot(t, w.drive))
}

func TestRun_CopiesAndAdopts(t *testing.T) {
	t.Parallel()
	for _, there := range []plan.Kind{plan.Folder, plan.Files} {
		t.Run(string(there), func(t *testing.T) {
			t.Parallel()
			w := present(t, there)
			checked, err := w.check()
			must(t, err)
			if got := checked.Work(); got != "copy the entries, and to read and record what is already there" {
				t.Errorf("work %q", got)
			}
			target := w.drive + map[plan.Kind]string{plan.Folder: "/Docs", plan.Files: "/Videos"}[there]
			before := snapshot(t, target)
			res, err := w.run(t.Context())
			if err != nil || len(res.Copied) != 1 || len(res.Adopted) != 1 || res.Adopted[0].Kind != there || len(res.Left) != 0 {
				t.Fatalf("%+v, %v", res, err)
			}
			equal(t, "what was there", before, snapshot(t, target))
			w.complete()
			for _, m := range w.moves() {
				if m.Adopted != (m.Kind == there) {
					t.Errorf("move %+v", m)
				}
			}
		})
	}
}

func TestRun_AdoptRefusesAndGoesOn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		step   string // of the entry with the folder, empty for before the run
		change func(w *world, target string)
		want   string
	}{
		"other content": {"", func(w *world, target string) { rewrite(w.t, target+"/sub/small") }, `"sub/small" has another content`},
		"changed after the check": {"rechecked", func(w *world, target string) {
			w.file(target+"/sub/x", 1, 1)
		}, `"sub" has another modification time`},
		"gone after the check": {"rechecked", func(w *world, target string) { must(w.t, os.Rename(target+"/sub", w.base+"/sub")) }, `the destination`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := present(t, plan.Folder, plan.Files)
			target := w.drive + "/Docs/old"
			must(t, os.Chmod(target, 0o755))
			change := func() { tc.change(w, target) }
			if tc.step == "" {
				change()
			} else {
				// The folder can be the second entry.
				turn := slices.IndexFunc(must1(w.check()).Plan.Seen, func(e plan.Entry) bool { return e.Kind == plan.Folder })
				if turn == 0 {
					w.on(tc.step, change)
				} else {
					w.on("verified", func() { w.on(tc.step, change) })
				}
			}
			var drive map[string]string
			if tc.step == "" {
				drive = snapshot(t, w.drive)
			}
			res, err := w.run(t.Context())
			w.fails(err, "1 folder could not be recorded as a copy")
			if len(res.Refused) != 1 || res.Refused[0].Entry.Kind != plan.Folder || len(res.Adopted) != 1 || len(res.Left) != 0 {
				t.Fatalf("%+v", res)
			}
			w.fails(res.Refused[0].Err, tc.want)
			w.has(map[string]int{"verified": 1})
			if drive != nil {
				equal(t, "the drive", drive, snapshot(t, w.drive))
			}
			lines, _ := res.Lines(t.Context(), w.home, err)
			got := texts(lines)
			at := slices.Index(got, "Not recorded, and diskmap changed nothing on either side:")
			if at < 0 || got[at+1] != "  ~/Documents/old" || !strings.HasPrefix(got[at+2], strings.Repeat(" ", 14)+"Reason: ") {
				t.Errorf("lines %q", got)
			}
		})
	}
}

func TestRun_AdoptTargetChangedSinceTheCheck(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder)
	must(t, os.Remove(w.drive+"/Docs/old/sub/small"))
	drive := snapshot(t, w.drive)
	checked, err := w.check()
	w.fails(err, "something is already at its target")
	res, failed := w.run(t.Context())
	if failed == nil || failed.Error() != err.Error() || len(res.Adopted)+len(res.Copied) != 0 || checked.Plan != nil {
		t.Errorf("%+v, %v", res, failed)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
	w.has(map[string]int{})
}

func TestRun_AdoptOnASwappedDrive(t *testing.T) {
	t.Parallel()
	for name, swapped := range map[string]func(w *world){
		"another folder": func(w *world) {
			must(w.t, os.Rename(w.drive, w.base+"/away"), os.Mkdir(w.drive, 0o755))
		},
		"only the UUID": func(w *world) { w.volume.UUID = "U-2" },
		"nothing":       func(w *world) { w.volume.Mounted = false },
	} {
		for _, step := range []string{"rechecked", "compared"} {
			t.Run(name+", "+step, func(t *testing.T) {
				t.Parallel()
				w := present(t, plan.Folder, plan.Files)
				w.on(step, func() { swapped(w) })
				res, err := w.run(t.Context())
				if err == nil || len(res.Refused) != 2 || len(res.Adopted)+len(res.Left) != 0 {
					t.Errorf("%+v, %v", res, err)
				}
				w.has(map[string]int{})
			})
		}
	}
}

func TestRun_AdoptCancelled(t *testing.T) {
	t.Parallel()
	for _, phase := range []Phase{Started, Copying, Reading} {
		t.Run(fmt.Sprint(phase), func(t *testing.T) {
			t.Parallel()
			w := present(t, plan.Folder, plan.Files)
			drive := snapshot(t, w.drive)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w.progress = func(p Progress) {
				if p.Phase == phase {
					cancel()
				}
			}
			res, err := w.run(ctx)
			if !errors.Is(err, context.Canceled) || len(res.Left) != 2 || len(res.Refused)+len(res.Adopted) != 0 {
				t.Errorf("%+v, %v", res, err)
			}
			lines, _ := res.Lines(ctx, w.home, err)
			if got := texts(lines); !slices.Contains(got, "Not recorded:") || slices.Contains(got, "Not copied:") {
				t.Errorf("lines %q", got)
			}
			equal(t, "the drive", drive, snapshot(t, w.drive))
			w.has(map[string]int{})

			w.progress = nil
			if res, err = w.run(t.Context()); err != nil || len(res.Adopted) != 2 {
				t.Errorf("the next run: %+v, %v", res, err)
			}
			equal(t, "the drive after the next run", drive, snapshot(t, w.drive))
		})
	}
}

// plant puts something where the staged copies of these moves would be.
func (w *world) plant() {
	w.t.Helper()
	for _, m := range w.moves() {
		for _, name := range []string{"partial", "data"} {
			w.file(w.drive+"/.diskmap-staging/"+m.ID+"/"+name+"/keep", 1, 1)
		}
	}
}

func TestEarlier_AdoptionInterrupted(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"compared", "begun", "verified"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := present(t, plan.Folder, plan.Files)
			w.crashes(step)
			want := map[string]map[string]int{"compared": {}, "begun": {"copying": 1}, "verified": {"verified": 1}}[step]
			w.has(want)
			w.plant()
			drive := snapshot(t, w.drive)
			checked, err := w.check()
			if err != nil || len(checked.Interrupted) != 0 || len(checked.Notes) != 0 {
				t.Errorf("check: %+v, %v", checked, err)
			}
			res, err := w.run(t.Context())
			if err != nil || len(res.Before)+len(res.Adopted) != 2 || len(res.Before) != want["verified"] {
				t.Errorf("%+v, %v", res, err)
			}
			equal(t, "the drive", drive, snapshot(t, w.drive))
			w.has(map[string]map[string]int{"compared": {"verified": 2}, "begun": {"failed": 1, "verified": 2}, "verified": {"verified": 2}}[step])
		})
	}
}

// Another plan with the same entries cleans up what the first one left.
func TestEarlier_AdoptionOfAnotherPlanInterrupted(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder, plan.Files)
	w.crashes("begun")
	w.other()
	w.plant()
	drive := snapshot(t, w.drive)
	if res, err := w.run(t.Context()); err != nil || len(res.Adopted) != 2 {
		t.Errorf("%+v, %v", res, err)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
}

func TestEarlier_GivesUpAnAdoption(t *testing.T) {
	t.Parallel()
	for _, state := range []moves.State{moves.Copying, moves.Verified, moves.Failed} {
		t.Run(state.String(), func(t *testing.T) {
			t.Parallel()
			w := present(t, plan.Folder)
			w.skip = must1(w.check()).Plan.Entries[0].ID
			if state == moves.Verified {
				must1(w.run(t.Context()))
			} else {
				w.crashes("begun")
			}
			w.plant()
			r := w.open()
			defer func() { must(t, r.record.Close()) }()
			m := must1(r.record.All())[0]
			job, ok := r.job(m)
			if state == moves.Failed {
				must(t, r.record.Change(m.ID, moves.Failed))
				m = must1(r.record.All())[0]
			}
			if !ok || m.State != state {
				t.Fatalf("move %+v", m)
			}
			drive := snapshot(t, w.drive)
			must(t, r.giveUp(m, job))
			if got := must1(r.record.All())[0]; got.State != moves.Failed || !got.Adopted {
				t.Errorf("move %+v", got)
			}
			equal(t, "the drive", drive, snapshot(t, w.drive))
		})
	}
}

func TestEarlier_AdoptedCopyGone(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder, plan.Files)
	must1(w.run(t.Context()))
	must(t, os.RemoveAll(w.drive+"/Videos"))
	w.plant()
	drive := snapshot(t, w.drive)
	_, err := w.check()
	w.fails(err, "it is no longer at its target, so it can't be recorded there")
	res, failed := w.run(t.Context())
	if failed == nil || failed.Error() != err.Error() || len(res.Before) != 1 {
		t.Errorf("%+v, %v", res, failed)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
	w.has(map[string]int{"verified": 2})
}

func TestEarlier_AdoptedCopyChanged(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder, plan.Files)
	must1(w.run(t.Context()))
	must(t, os.Remove(w.drive+"/Videos/notes"))
	drive := snapshot(t, w.drive)
	_, err := w.check()
	w.fails(err, " was recorded at ", "isn't all as it was recorded")
	if _, failed := w.run(t.Context()); failed == nil || failed.Error() != "an earlier copy of "+strings.TrimPrefix(err.Error(), "an earlier copy of ") {
		t.Errorf("run: %v, check: %v", failed, err)
	}
	equal(t, "the drive", drive, snapshot(t, w.drive))
}

func TestRemove_Adopted(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder, plan.Files)
	must1(w.run(t.Context()))
	drive := snapshot(t, w.drive)
	must(t, os.Chmod(w.old, 0o755)) // or else nothing in it can go
	res, err := w.remove(t.Context())
	if err != nil || len(res.Gone) != 2 || len(res.Left) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	w.has(map[string]int{"done": 2})
	equal(t, "the copies", drive, snapshot(t, w.drive))
	for _, path := range []string{w.old + "/film", w.old + "/sub/small", w.old + "/link", w.videos + "/clip", w.videos + "/notes again"} {
		if exists(path) {
			t.Errorf("%s is still there", path)
		}
	}
	if !exists(w.videos + "/app/go.mod") {
		t.Error("something went that was never in the plan")
	}
}

func TestRemove_AdoptedCopyChanged(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(w *world){
		"content": func(w *world) { rewrite(w.t, w.drive+"/Videos/notes") },
		"gone":    func(w *world) { must(w.t, os.Remove(w.drive+"/Videos/clip")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := present(t, plan.Files)
			w.skip = must1(w.check()).Plan.Entries[0].ID
			must1(w.run(t.Context()))
			change(w)
			drive := snapshot(t, w.drive)
			if res, err := w.remove(t.Context()); err == nil || len(res.Gone) != 0 {
				t.Errorf("%+v, %v", res, err)
			}
			equal(t, "the copies", drive, snapshot(t, w.drive))
			for _, name := range []string{"clip", "notes", "notes again"} {
				if !exists(w.videos + "/" + name) {
					t.Errorf("the original %s went", name)
				}
			}
		})
	}
}

func TestAudit_Adopted(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Folder)
	w.skip = must1(w.check()).Plan.Entries[0].ID
	w.crashes("begun")
	w.plant()
	if a := w.audited(); !a.Move.Adopted || a.Staging != "" || !a.Wrong() {
		t.Errorf("interrupted: %+v", a)
	}
	must1(w.run(t.Context()))
	res, err := w.audit(t.Context(), func(r *AuditRequest) { r.Full = true })
	must(t, err)
	states := map[moves.State]bool{}
	for _, a := range res.Moves {
		states[a.Move.State] = a.Wrong()
		if a.Staging != "" {
			t.Errorf("staging %q of %+v", a.Staging, a.Move)
		}
	}
	if !maps.Equal(states, map[moves.State]bool{moves.Verified: false, moves.Failed: false}) {
		t.Errorf("wrong %v", states)
	}
}

// Without the replaced lookup, both sides are on one device.
func TestRun_AdoptNeedsAnotherVolume(t *testing.T) {
	w := present(t, plan.Folder, plan.Files)
	replace(t, &transferSameVolume, func(a, b uint64) bool { return a == b })
	var a, b unix.Stat_t
	must(t, unix.Lstat(w.home, &a), unix.Lstat(filepath.Dir(w.drive), &b))
	if a.Dev != b.Dev {
		t.Skip("they are not")
	}
	res, err := w.run(t.Context())
	if err == nil || len(res.Refused) != 2 {
		t.Fatalf("%+v, %v", res, err)
	}
	w.fails(res.Refused[0].Err, "both are on the same volume")
	w.has(map[string]int{})
}

// Both sides still match, but they aren't what was approved.
func TestRun_AdoptOnlyWhatWasApproved(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Files)
	w.skip = must1(w.check()).Plan.Entries[0].ID
	w.on("rechecked", func() {
		for _, side := range []string{w.videos, w.drive + "/Videos"} {
			later(t, side+"/clip", 60_000_000_000)
			time.Sleep(20 * time.Millisecond) // Linux keeps change times only to a few milliseconds, and equal ones look like one file
		}
		w.originals = snapshot(t, w.home)
	})
	res, err := w.run(t.Context())
	if err == nil || len(res.Refused) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	w.fails(res.Refused[0].Err, "changed after the check, so it isn't what was approved")
	w.has(map[string]int{})
}

// earlierVersion makes the record as an earlier diskmap left it, and makes sure that the plan is one of its files too.
func (w *world) earlierVersion() {
	w.t.Helper()
	if saved := must1(os.ReadFile(w.path)); !strings.Contains(strings.ReplaceAll(string(saved), " ", ""), `"format":2,`) {
		w.t.Fatalf("plan %s", saved)
	}
	for _, dir := range []string{w.data, w.base + "/conf"} {
		w.sql(dir+"/moves.db", "ALTER TABLE moves DROP COLUMN returned_at; ALTER TABLE moves DROP COLUMN returning_at; ALTER TABLE moves DROP COLUMN adopted; PRAGMA user_version = 1")
	}
}

func TestEarlier_VersionLeftACopy(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"copied", "verified", "published clip"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, plan.Files)
			w.crashes(step)
			w.earlierVersion()
			if checked, err := w.check(); err != nil || len(checked.Interrupted) != 1 {
				t.Errorf("check: %+v, %v", checked, err)
			}
			res, err := w.run(t.Context())
			if err != nil || len(res.Before)+len(res.Copied) != 1 || len(res.Left)+len(res.Adopted) != 0 {
				t.Fatalf("%+v, %v", res, err)
			}
			if left, err := filepath.Glob(w.drive + "/.diskmap-staging/*"); err != nil || len(left) != 0 {
				t.Errorf("staging has %q, %v", left, err)
			}
			if got := w.states()["verified"]; got != 1 {
				t.Errorf("%d verified", got)
			}
			if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 {
				t.Errorf("removal: %+v, %v", res, err)
			}
		})
	}
}

func TestEarlier_VersionLeftARemoval(t *testing.T) {
	t.Parallel()
	for step, left := range map[string]string{"removing": allOfFolder, "removed a": "link sub/b"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			code := w.code()
			w.dies(step)
			w.remains(left)
			w.earlierVersion()
			if checked, err := w.check(); err != nil || checked.RemovalCode != code {
				t.Errorf("check: %+v, %v, want the code %s", checked, err, code)
			}
			if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 {
				t.Errorf("%+v, %v", res, err)
			}
			w.remains("")
			w.has(map[string]int{"done": 1})
		})
	}
}

// again plans the same scan once more, as a user would after a run.
func (w *world) again() *plan.Plan {
	w.t.Helper()
	var saved struct {
		Index string `json:"index"`
	}
	must(w.t, json.Unmarshal(must1(os.ReadFile(w.path)), &saved))
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	made, err := plan.Make(w.t.Context(), plan.Request{Index: saved.Index, Home: w.home, Config: cfg, LastUsed: longAgo, Volume: w.lookup})
	must(w.t, err)
	if len(made.Seen) != 2 {
		w.t.Fatalf("seen %+v, undecided %+v", made.Seen, made.Undecided)
	}
	return Unrecorded(w.t.Context(), made, cfg)
}

func TestUnrecorded(t *testing.T) {
	t.Parallel()
	const one, two = "Left out, because the record of moves already has a verified copy there: 1 folder.", "Left out, because the record of moves already has a verified copy there: 2 folders."
	for name, tc := range map[string]struct {
		change func(w *world)
		seen   int
		note   string
	}{
		"both are recorded":                  {func(w *world) {}, 0, two},
		"nothing is":                         {func(w *world) { w.forgetMoves() }, 2, ""},
		"one was given up":                   {func(w *world) { w.change(w.moves()[0].ID, moves.Failed) }, 1, one},
		"a removal began":                    {func(w *world) { w.change(w.moves()[0].ID, moves.Removing) }, 0, two},
		"one was copied back":                {func(w *world) { w.returns(true, w.moves()[0].ID) }, 1, one},
		"a copy back began":                  {func(w *world) { w.began(w.moves()[0]) }, 0, one + " Left out, because a copy back there isn't finished. Finish it first with diskmap back "},
		"a copy back left no staging folder": {func(w *world) { w.returns(false, w.moves()[0].ID) }, 1, one},
		"another volume":                     {func(w *world) { w.volume.UUID = "U-2" }, 2, ""},
		"no record can be read": {func(w *world) {
			for _, dir := range []string{w.data, w.base + "/conf"} {
				must(w.t, os.WriteFile(dir+"/moves.db", []byte("x"), 0o600))
			}
		}, 2, "Some of these may be recorded already, because the record of moves can't be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := present(t, plan.Folder, plan.Files)
			must1(w.run(t.Context()))
			tc.change(w)
			made := w.again()
			if len(made.Seen) != tc.seen || !strings.HasPrefix(made.RecordNote, tc.note) || tc.note == "" && made.RecordNote != "" {
				t.Errorf("seen %+v, note %q", made.Seen, made.RecordNote)
			}
			if tc.seen == 0 {
				if path, err := made.Save(t.Context(), w.data); err == nil || err.Error() != "there is nothing to move" {
					t.Errorf("saved %s, %v", path, err)
				}
			}
		})
	}
}

// Both ends of the check: the one before the run, and the one right before the turn of the entry.
func TestRun_CopyIsThereByNow(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"", "verified"} {
		t.Run("at "+step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			second := w.entries()[1]
			fill := func() {
				must(t, os.MkdirAll(second.Destination, 0o755))
				for _, name := range []string{"film", "clip", "notes"} {
					if st, err := os.Stat(second.Source + "/" + name); err == nil {
						to := second.Destination + "/" + name
						must(t, os.WriteFile(to, []byte("x"), 0o600), os.Truncate(to, st.Size()), os.Chtimes(to, st.ModTime(), st.ModTime()))
					}
				}
			}
			copied := 0
			if step == "" {
				fill()
			} else {
				w.on(step, fill)
				copied = 1
			}
			res, err := w.run(t.Context())
			w.fails(err, "something is already at its target")
			if len(res.Copied) != copied || len(res.Adopted)+len(res.Refused) != 0 {
				t.Errorf("%+v", res)
			}
			for _, m := range w.moves() {
				if m.Adopted {
					t.Errorf("move %+v", m)
				}
			}
		})
	}
}

func TestRemove_AdoptedProgress(t *testing.T) {
	t.Parallel()
	w := present(t, plan.Files)
	w.skip = must1(w.check()).Plan.Entries[0].ID
	must1(w.run(t.Context()))
	var last Progress
	w.progress = func(p Progress) { last = p }
	if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := texts(last.Comparing(w.home)); len(got) != 2 || got[1] != "  recorded at "+w.drive+"/Videos" {
		t.Errorf("lines %q", got)
	}
}
