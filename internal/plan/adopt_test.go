package plan

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// adoptable saves a plan with Documents/old, which is at its target already, and Documents/more, which isn't.
func (w *world) adoptable() (path, there string) {
	w.t.Helper()
	there = w.tree()
	w.file(w.home+"/Documents/more/film", big, 800)
	p := w.make()
	if w.moves(p) != "folder Documents/more > Docs/more" || len(p.Seen) != 1 || len(p.Destinations) != 1 {
		w.t.Fatalf("entries %q, seen %+v, undecided %q", w.moves(p), p.Seen, w.why(p))
	}
	path, err := p.Save(w.t.Context(), w.data)
	w.check(err)
	return path, there
}

func TestSave_Adopt(t *testing.T) {
	w := newWorld(t)
	path, there := w.adoptable()
	data, err := os.ReadFile(path)
	w.check(err)
	var got struct {
		Format  int
		Entries []object `json:"entries"`
	}
	w.check(json.Unmarshal(data, &got))
	if len(got.Entries) != 2 || got.Format != 3 {
		t.Fatalf("saved %s", data)
	}
	if _, marked := got.Entries[0]["adopt"]; marked || got.Entries[0]["source"] != w.home+"/Documents/more" {
		t.Errorf("first %v", got.Entries[0])
	}
	if e := got.Entries[1]; e["adopt"] != true || e["source"] != w.old || e["destination"] != there || e["kind"] != "folder" {
		t.Errorf("second %v", e)
	}
}

func TestCheck_Adopt(t *testing.T) {
	const gone = "~/Documents/old: it is not in a plan made now: something is already at its target "
	for name, tc := range map[string]struct {
		change func(w *world, path, there string)
		want   string // in the refusal, empty if the plan holds
	}{
		"unchanged": {func(*world, string, string) {}, ""},
		"no room, and it is alone": {func(w *world, path, _ string) {
			w.edit(path, func(plan, _ object) { remove(plan, w.home+"/Documents/more") })
			w.volume.Free = 1
		}, ""},
		"no room":            {func(w *world, _, _ string) { w.volume.Free = 1 }, "doesn't have enough room"},
		"not connected":      {func(w *world, _, _ string) { w.volume.Mounted = false }, "destination nas at "},
		"other drive":        {func(w *world, _, _ string) { w.volume.UUID = "U-2" }, "U-2"},
		"one file is gone":   {func(w *world, _, there string) { w.check(os.Remove(there + "/video")) }, gone},
		"one file more":      {func(w *world, _, there string) { w.file(there+"/x", 1, 1) }, gone},
		"another time":       {func(w *world, _, there string) { w.shift(there+"/video", time.Hour) }, gone},
		"all is gone":        {func(w *world, _, there string) { w.check(os.RemoveAll(there)) }, "~/Documents/old: it is no longer at its target, so it can't be recorded there"},
		"the source changed": {func(w *world, _, _ string) { w.file(w.old+"/new", 1, 700) }, gone},
		"the mark is gone": {func(w *world, path, _ string) {
			w.edit(path, func(_, entry object) { delete(entry, "adopt") })
		}, gone},
		"the mark is on a copy": {func(w *world, path, there string) {
			w.check(os.RemoveAll(there))
			w.edit(path, func(plan, _ object) {
				remove(plan, w.old)
				plan["entries"].([]any)[0].(object)["adopt"] = true
			})
		}, "~/Documents/more: it is no longer at its target"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			path, there := w.adoptable()
			tc.change(w, path, there)
			p, _, err := w.recheck(path)
			if tc.want != "" {
				if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("err = %v, want %s", err, tc.want)
				}
				if name == "not connected" && strings.Contains(err.Error(), "no longer at its target") {
					t.Errorf("err = %v, which nothing shows", err)
				}
				return
			}
			w.check(err)
			if len(p.Seen) != 1 || !p.Seen[0].Adopt || p.Seen[0].Source != w.old || p.Seen[0].Contents == "" {
				t.Errorf("entries %q, seen %+v", w.moves(p), p.Seen)
			}
		})
	}
}

func TestCheckEntry_Adopt(t *testing.T) {
	w := newWorld(t)
	path, there := w.adoptable()
	f, err := Read(t.Context(), path)
	w.check(err)
	all, err := f.Check(t.Context(), w.request(""))
	w.check(err)
	e := all.Seen[0]
	if p, err := f.CheckEntry(t.Context(), w.request(""), e); err != nil || len(p.Entries) != 0 || len(p.Seen) != 1 || len(p.Destinations) != 1 {
		t.Errorf("%+v, %v", p, err)
	}
	w.file(there+"/x", 1, 1)
	if p, err := f.CheckEntry(t.Context(), w.request(""), e); err == nil {
		t.Errorf("%+v", p)
	}
}

func TestPlan_WithoutLeavesOutWhatIsThere(t *testing.T) {
	w := newWorld(t)
	w.tree()
	w.file(w.home+"/Documents/more/film", big, 800)
	p := w.make()
	copies := p.Without(func(e Entry) bool { return e.Adopt })
	there := p.Without(func(e Entry) bool { return !e.Adopt })
	if len(copies.Entries) != 1 || len(copies.Seen) != 0 || len(there.Entries) != 0 || len(there.Seen) != 1 || len(there.Targets()) != 0 || len(there.Destinations) != 1 {
		t.Errorf("copies %+v, there %+v", copies, there)
	}
	if len(p.Entries) != 1 || len(p.Seen) != 1 {
		t.Errorf("the plan itself changed: %+v", p)
	}
}

// The entry to adopt makes the check compare targets, but not that of the copy.
func TestCheck_CopyIsThereByNow(t *testing.T) {
	w := newWorld(t)
	path, _ := w.adoptable()
	w.twin(w.home+"/Documents/more", w.drive+"/Docs/more")
	p, _, err := w.recheck(path)
	want := "~/Documents/more: it is not in a plan made now: something is already at its target "
	if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "Documents/old") {
		t.Errorf("%+v, err = %v, want %s", p, err, want)
	}
}

func TestChanges_Adopt(t *testing.T) {
	copies, adopts := Entry{ID: "a"}, Entry{ID: "a", Adopt: true}
	for _, tc := range []struct {
		saved, now Entry
		want       string
	}{
		{copies, copies, ""},
		{adopts, adopts, ""},
		{adopts, copies, "it is no longer at its target, so it can't be recorded there"},
		{copies, adopts, "it is at its target by now, so it can't be copied there"},
	} {
		if got := tc.saved.changes(tc.now); got != tc.want {
			t.Errorf("%t to %t: %q, want %q", tc.saved.Adopt, tc.now.Adopt, got, tc.want)
		}
	}
}
