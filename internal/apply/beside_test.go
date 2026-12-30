package apply

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// keepBoth adds the rule to the config.
func (w *world) keepBoth() {
	w.t.Helper()
	path := w.base + "/conf/config.toml"
	must(w.t, os.WriteFile(path, append(must1(os.ReadFile(path)), "[destinations.nas.taken]\n\"~/Documents\" = \"keep-both\"\n"...), 0o600))
}

// planned makes a plan of the same scan as the last one, without what is recorded. change can edit it before that.
func (w *world) planned(change func(*plan.Plan)) *plan.Plan {
	w.t.Helper()
	var saved struct {
		Index string `json:"index"`
	}
	must(w.t, json.Unmarshal(must1(os.ReadFile(w.path)), &saved))
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	made, err := plan.Make(w.t.Context(), plan.Request{Index: saved.Index, Home: w.home, Config: cfg, LastUsed: longAgo, Volume: w.lookup})
	must(w.t, err)
	if change != nil {
		change(made)
	}
	return Unrecorded(w.t.Context(), made, cfg)
}

// beside is a world with a saved plan to copy Documents/old to target, beside another folder with its name.
func beside(t *testing.T) (w *world, target string) {
	t.Helper()
	w = newWorld(t, plan.Folder)
	t.Setenv("HOME", w.home)
	w.keepBoth()
	w.file(w.drive+"/Docs/old/sub/small", 3, 5)
	made := w.planned(nil)
	if len(made.Entries) != 1 || len(made.Seen) != 0 {
		t.Fatalf("entries %+v, seen %+v, undecided %+v", made.Entries, made.Seen, made.Undecided)
	}
	e := made.Entries[0]
	target = w.drive + "/Docs/old (diskmap " + e.Newest.UTC().Format("2006-01-02") + ")"
	if e.Destination != target {
		t.Fatalf("target %q, want %q", e.Destination, target)
	}
	path, err := made.Save(t.Context(), w.data)
	must(t, err)
	w.path = path
	return w, target
}

// intact checks that the only copy is at target, with all contents as recorded.
func (w *world) intact(target string) {
	w.t.Helper()
	res, err := w.audit(w.t.Context(), func(r *AuditRequest) { r.Full = true })
	must(w.t, err)
	found := 0
	for _, a := range res.Moves {
		if a.Move.State == moves.Verified {
			found++
			if a.Wrong() || a.Move.Destination != target {
				w.t.Errorf("%+v", a)
			}
		}
	}
	if found != 1 {
		w.t.Errorf("%d verified copies", found)
	}
}

func TestRun_KeepsBoth(t *testing.T) {
	w, target := beside(t)
	other := snapshot(t, w.drive+"/Docs/old")
	res, err := w.run(t.Context())
	if err != nil || len(res.Copied) != 1 || res.Copied[0].Destination != target || len(res.Left) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	w.intact(target)
	if res, err = w.run(t.Context()); err != nil || len(res.Before) != 1 || len(res.Copied) != 0 {
		t.Errorf("again: %+v, %v", res, err)
	}
	copies := snapshot(t, target)
	must(t, os.Chmod(w.old, 0o755)) // or else nothing in it can go
	if gone, err := w.remove(t.Context()); err != nil || len(gone.Gone) != 1 {
		t.Errorf("removal: %+v, %v", gone, err)
	}
	if exists(w.old + "/film") {
		t.Error("the original is still there")
	}
	equal(t, "the copies", copies, snapshot(t, target))
	equal(t, "what had the name", other, snapshot(t, w.drive+"/Docs/old"))
}

func TestRun_KeptBesideNameTaken(t *testing.T) {
	for step, want := range map[string]string{
		"":          " 2) on nas", // before the run
		"rechecked": "file already exists",
		"verified":  "file already exists",
	} {
		t.Run("at "+step, func(t *testing.T) {
			w, target := beside(t)
			var before map[string]string
			fill := func() {
				w.file(target+"/mine", 3, 5)
				before = snapshot(t, w.drive+"/Docs")
			}
			if step == "" {
				fill()
			} else {
				w.on(step, fill)
			}
			res, err := w.run(t.Context())
			w.fails(err, want)
			if len(res.Copied)+len(res.Adopted) != 0 || w.states()["verified"] != 0 {
				t.Errorf("%+v, record %v", res, w.states())
			}
			equal(t, "what was there", before, snapshot(t, w.drive+"/Docs"))
		})
	}
}

func TestRun_KeptBesideInterrupted(t *testing.T) {
	for _, step := range []string{"begun", "copied", "verified", "published", "discarded"} {
		t.Run(step, func(t *testing.T) {
			w, target := beside(t)
			other := snapshot(t, w.drive+"/Docs/old")
			w.crashes(step)
			res, err := w.run(t.Context())
			if err != nil || len(res.Before)+len(res.Copied) != 1 || len(res.Left) != 0 {
				t.Fatalf("%+v, %v", res, err)
			}
			w.intact(target)
			equal(t, "what had the name", other, snapshot(t, w.drive+"/Docs/old"))
			if got := must1(os.ReadDir(w.drive + "/Docs")); len(got) != 2 {
				t.Errorf("%q", got)
			}
		})
	}
}

func TestUnrecorded_KeptBeside(t *testing.T) {
	const left = "Left out, because the record of moves already has a verified copy there: 1 folder. Not copied again under keep-both: "
	extra := (*world).stray
	empty := func(w *world, folder string) { must(w.t, os.Chmod(folder, 0o755), os.RemoveAll(folder)) }
	for name, tc := range map[string]struct {
		change func(w *world, target string)
		entry  string // the end of the target of the entry, empty if it is left out
		note   string
	}{
		"nothing changed":         {func(*world, string) {}, "", left},
		"more is there":           {func(w *world, target string) { extra(w, target) }, "", left},
		"a removal began":         {func(w *world, target string) { extra(w, target); w.change(w.moves()[0].ID, moves.Removing) }, "", left},
		"a file of it is gone":    {func(w *world, target string) { must(w.t, os.Remove(target+"/sub/small")) }, " 2)", ""},
		"an empty folder is left": {func(w *world, target string) { empty(w, target); must(w.t, os.Mkdir(target, 0o755)) }, " 2)", ""},
		"a file has its name":     {func(w *world, target string) { empty(w, target); w.file(target, 1, 1) }, " 2)", ""},
		"it was given up":         {func(w *world, target string) { extra(w, target); w.change(w.moves()[0].ID, moves.Failed) }, " 2)", ""},
		"it was copied back":      {func(w *world, target string) { extra(w, target); w.returns(true, w.moves()[0].ID) }, " 2)", ""},
		"a copy back began":       {func(w *world, target string) { extra(w, target); w.began(w.moves()[0]) }, "", "Left out, because a copy back there isn't finished. "},
		"the copy is gone":        {func(w *world, target string) { must(w.t, os.Chmod(target, 0o755), os.Rename(target, w.base+"/away")) }, ")", ""},
		"another volume":          {func(w *world, target string) { extra(w, target); w.volume.UUID = "U-2" }, " 2)", ""},
		"the original changed": {func(w *world, _ string) {
			must(w.t, os.Truncate(w.old+"/sub/small", 11), os.Chtimes(w.old+"/sub/small", must1(os.Stat(w.old+"/sub/.DS_Store")).ModTime(), must1(os.Stat(w.old+"/sub/.DS_Store")).ModTime()))
		}, " 2)", ""},
		"no record can be read": {func(w *world, target string) {
			extra(w, target)
			for _, dir := range []string{w.data, w.base + "/conf"} {
				must(w.t, os.WriteFile(dir+"/moves.db", []byte("x"), 0o600))
			}
		}, " 2)", "Some of these may be recorded already, because the record of moves can't be read"},
	} {
		t.Run(name, func(t *testing.T) {
			w, target := beside(t)
			must1(w.run(t.Context()))
			tc.change(w, target)
			made := w.planned(nil)
			if !strings.HasPrefix(made.RecordNote, tc.note) || tc.note == "" && made.RecordNote != "" {
				t.Errorf("note %q", made.RecordNote)
			}
			if tc.entry == "" {
				if len(made.All()) != 0 {
					t.Errorf("entries %+v", made.All())
				}
				return
			}
			if want := strings.TrimSuffix(target, ")") + tc.entry; len(made.Entries) != 1 || made.Entries[0].Destination != want {
				t.Errorf("entries %+v, want %s", made.Entries, want)
			}
		})
	}
}

// The first copy got the plain name, and a stray file there makes it look like something else.
func TestUnrecorded_CopyAtThePlainName(t *testing.T) {
	w := newWorld(t, plan.Folder)
	must1(w.run(t.Context()))
	t.Setenv("HOME", w.home)
	w.keepBoth()
	must(t, os.Chmod(w.drive+"/Docs/old", 0o755))
	w.file(w.drive+"/Docs/old/.DS_Store", 6, 1)
	drive := snapshot(t, w.drive)
	if made := w.planned(nil); len(made.All()) != 0 || made.RecordNote == "" {
		t.Errorf("entries %+v, note %q", made.All(), made.RecordNote)
	}
	if !maps.Equal(drive, snapshot(t, w.drive)) {
		t.Error("the drive changed")
	}
}

// stray adds a file to a copy, as Finder does.
func (w *world) stray(folder string) {
	w.t.Helper()
	must(w.t, os.Chmod(folder, 0o755))
	w.file(folder+"/.DS_Store", 6, 1)
}

func TestUnrecorded_NeverPublished(t *testing.T) {
	for name, end := range map[string]string{"free": ")", "taken": " 2)"} {
		t.Run(name, func(t *testing.T) {
			w, target := beside(t)
			w.crashes("verified")
			if name == "taken" {
				w.file(target+"/mine", 1, 1)
			}
			made := w.planned(nil)
			if want := strings.TrimSuffix(target, ")") + end; len(made.Entries) != 1 || made.Entries[0].Destination != want || made.RecordNote != "" {
				t.Errorf("entries %+v, note %q, want %s", made.Entries, made.RecordNote, want)
			}
		})
	}
}

// Without a UUID, only what is on it tells one share from another.
func TestUnrecorded_AnotherShareAtTheRoot(t *testing.T) {
	w, target := beside(t)
	w.noUUID()
	must1(w.run(t.Context()))
	w.stray(target)
	if made := w.planned(nil); len(made.All()) != 0 {
		t.Fatalf("on the same share, entries %+v", made.All())
	}
	must(t, os.Rename(w.drive+"/Docs", w.base+"/away"))
	w.file(w.drive+"/Docs/old/other", 1, 1)
	w.file(target+"/other", 1, 1)
	if made := w.planned(nil); len(made.Entries) != 1 || made.RecordNote != "" {
		t.Errorf("entries %+v, note %q", made.Entries, made.RecordNote)
	}
}

func TestUnrecorded_OnlyTheSameMove(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*plan.Plan)
		left   int
	}{
		"the same":              {func(*plan.Plan) {}, 0},
		"a look-alike original": {func(p *plan.Plan) { p.Entries[0].Source += " twin" }, 1},
		"another root":          {func(p *plan.Plan) { p.Destinations[0].Root += "/other" }, 1},
		"not kept beside":       {func(p *plan.Plan) { p.Entries[0].Warnings = nil }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			w, target := beside(t)
			must1(w.run(t.Context()))
			w.stray(target)
			if made := w.planned(tc.change); len(made.Entries) != tc.left {
				t.Errorf("entries %+v, note %q", made.Entries, made.RecordNote)
			}
		})
	}
}

func TestUnrecorded_OneListCantBeRead(t *testing.T) {
	w := newWorld(t)
	must1(w.run(t.Context()))
	t.Setenv("HOME", w.home)
	w.keepBoth()
	w.stray(w.drive + "/Docs/old")
	for _, m := range w.moves() {
		if m.Kind == plan.Folder {
			for _, dir := range []string{w.data, w.base + "/conf"} {
				w.sql(dir+"/moves.db", "DELETE FROM files WHERE move = '"+m.ID+"' AND path = CAST('film' AS BLOB)")
			}
		}
	}
	made := w.planned(nil)
	if len(made.Entries) != 1 || made.Entries[0].Kind != plan.Folder || len(made.Seen) != 0 {
		t.Errorf("entries %+v, seen %+v", made.Entries, made.Seen)
	}
	if !strings.HasPrefix(made.RecordNote, "Some of these may be recorded already, because the list of files of move ") ||
		!strings.HasSuffix(made.RecordNote, " Left out, because the record of moves already has a verified copy there: 1 folder.") {
		t.Errorf("note %q", made.RecordNote)
	}
}
