package plan

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/walk"
)

// saved returns the file of a plan to move Documents/old and Videos/film.
func (w *world) saved() string {
	w.t.Helper()
	w.file(w.home+"/Videos/new", 1, 1)
	w.file(w.home+"/Videos/film/x", 2*big, 800)
	w.mirror(w.home+"/Videos", w.drive+"/Videos")
	p := w.make()
	if len(p.Entries) != 2 {
		w.t.Fatalf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
	path, err := p.Save(w.t.Context(), w.data)
	w.check(err)
	return path
}

type object = map[string]any

// edit changes the file. The entry is the one of Documents/old.
func (w *world) edit(path string, change func(plan, entry object)) {
	w.t.Helper()
	data, err := os.ReadFile(path)
	w.check(err)
	var plan object
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	w.check(dec.Decode(&plan))
	for _, e := range plan["entries"].([]any) {
		if e := e.(object); e["source"] == w.old {
			change(plan, e)
			break
		}
	}
	data, err = json.Marshal(plan)
	w.check(err)
	w.check(os.WriteFile(path, data, 0o600))
}

// remove takes an entry out of the plan.
func remove(plan object, source string) {
	var kept []any
	for _, e := range plan["entries"].([]any) {
		if e.(object)["source"] != source {
			kept = append(kept, e)
		}
	}
	plan["entries"] = kept
}

// recheck also makes sure that nothing on the disk changes.
func (w *world) recheck(path string) (p *Plan, code string, err error) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), 20*time.Second)
	defer cancel()
	before := snapshot(w.t, filepath.Dir(w.home))
	f, err := Read(ctx, path)
	if err == nil {
		code = f.Code
		p, err = f.Check(ctx, w.request(""))
	}
	if after := snapshot(w.t, filepath.Dir(w.home)); !maps.Equal(before, after) {
		w.t.Errorf("before %v\nafter  %v", before, after)
	}
	if ctx.Err() != nil {
		w.t.Error("took too long")
	}
	return p, code, err
}

func TestCheck_Holds(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Music/album/x", big, 800) // undecided, because it has no mirror
	path := w.saved()
	all, code, err := w.recheck(path)
	w.check(err)
	if len(all.Entries) != 2 || len(all.Destinations) != 1 || len(all.Undecided) != 0 || len(code) != 12 {
		t.Errorf("entries %q, undecided %q, code %q", w.moves(all), w.why(all), code)
	}
	w.edit(path, func(plan, _ object) { remove(plan, w.home+"/Videos/film") })
	left, other, err := w.recheck(path)
	w.check(err)
	if w.moves(left) != "folder Documents/old > Docs/old" || other == code {
		t.Errorf("entries %q, codes %s and %s", w.moves(left), code, other)
	}
	if need := left.Destinations[0].Need; need != left.Entries[0].Needs || need >= all.Destinations[0].Need {
		t.Errorf("needs %d of %d", need, all.Destinations[0].Need)
	}
}

func TestCheck_HoldsInAnotherTimeZone(t *testing.T) {
	before := time.Local
	t.Cleanup(func() { time.Local = before })
	w := newWorld(t)
	time.Local = time.FixedZone("west", -11*60*60)
	path := w.saved()
	w.edit(path, func(_, entry object) { entry["reason"] = "Trust me." })
	time.Local = time.FixedZone("east", 14*60*60) // every date is another one here
	p, _, err := w.recheck(path)
	w.check(err)
	for _, e := range p.Entries {
		if !strings.HasPrefix(e.Reason, "Newest file "+e.Newest.Local().Format("2006-01-02")) {
			t.Errorf("reason %q", e.Reason)
		}
	}
}

func TestCheck_DropsUnusedDestinations(t *testing.T) {
	w := newWorld(t)
	w.cfg.Destinations["b"] = w.cfg.Destinations["nas"]
	b := w.cfg.Destinations["b"]
	b.Mirror = map[string]string{w.home + "/Videos": w.drive + "/B"}
	w.cfg.Destinations["b"] = b
	w.file(w.home+"/Videos/new", 1, 1)
	w.file(w.home+"/Videos/film/x", big, 800)
	made := w.make()
	path, err := made.Save(t.Context(), w.data)
	w.check(err)
	if len(made.Destinations) != 2 {
		t.Fatalf("entries %q", w.moves(made))
	}
	for _, drop := range []bool{false, true} {
		w.edit(path, func(plan, _ object) {
			remove(plan, w.home+"/Videos/film")
			if drop {
				for _, d := range plan["destinations"].([]any) {
					if d.(object)["name"] == "nas" {
						plan["destinations"] = []any{d}
					}
				}
			}
		})
		if p, _, err := w.recheck(path); err != nil || len(p.Destinations) != 1 || p.Destinations[0].Name != "nas" {
			t.Errorf("dropped %v: %+v, %v", drop, p, err)
		}
	}
}

func TestCheck_FitsAfterEntriesWereRemoved(t *testing.T) {
	w := newWorld(t)
	path := w.saved()
	w.volume.Free = gib + uint64(w.needs())
	if _, _, err := w.recheck(path); err == nil || !strings.Contains(err.Error(), "doesn't have enough room") {
		t.Errorf("err = %v", err)
	}
	w.edit(path, func(plan, _ object) { remove(plan, w.home+"/Videos/film") })
	if p, _, err := w.recheck(path); err != nil || p.Destinations[0].Short {
		t.Errorf("err = %v", err)
	}
}

func TestCheck_RefusesEdits(t *testing.T) {
	set := func(key string, value any) func(_, e object) { return func(_, e object) { e[key] = value } }
	top := func(key string, value any) func(p, _ object) { return func(p, _ object) { p[key] = value } }
	destination := func(p object) object { return p["destinations"].([]any)[0].(object) }
	for name, tc := range map[string]struct {
		edit func(plan, entry object)
		want string
	}{
		"source":              {set("source", "/elsewhere"), "/elsewhere: its source is now "},
		"target":              {set("destination", "/elsewhere"), "its target is now "},
		"destination name":    {set("destination_name", "b"), "its target is now "},
		"kind":                {set("kind", "files"), `its kind is now "folder"`},
		"files":               {set("files", 9), "its files changed, and are now 2 files, 1 folder and 0 links"},
		"folders":             {set("folders", 9), "its files changed"},
		"links":               {set("links", 9), "its files changed"},
		"size":                {set("logical_bytes", 9), "its files changed"},
		"allocated":           {set("allocated_bytes", 9), "its files changed"},
		"time":                {set("newest", "2001-01-01T00:00:00Z"), "its files changed"},
		"warning":             {set("warnings", []string{"x"}), "its warnings changed"},
		"ID":                  {set("id", "x"), "its ID is now "},
		"a field is missing":  {func(_, e object) { delete(e, "files") }, "its files changed"},
		"another capital":     {func(_, e object) { e["Files"] = e["files"]; delete(e, "files") }, "unknown"},
		"unknown field":       {set("force", true), "unknown"},
		"unknown top field":   {top("force", true), "unknown"},
		"unknown in nas":      {func(p, _ object) { destination(p)["force"] = true }, "unknown"},
		"added entry":         {func(p, _ object) { p["entries"] = append(p["entries"].([]any), object{"id": "x", "source": "/x"}) }, "/x: it is not in a plan made now"},
		"duplicate":           {func(p, e object) { p["entries"] = append(p["entries"].([]any), e) }, "two entries with the ID"},
		"no entries":          {top("entries", []any{}), "it has no entries"},
		"null entries":        {top("entries", nil), "it has no entries"},
		"root":                {func(p, _ object) { destination(p)["root"] = "/elsewhere" }, "Destination nas is now at "},
		"UUID":                {func(p, _ object) { destination(p)["volume_uuid"] = "U-2" }, `with the UUID "U-1", not "U-2"`},
		"no destination":      {top("destinations", []any{}), "doesn't have the destination nas"},
		"null destination":    {top("destinations", []any{nil}), "an empty destination"},
		"destination twice":   {func(p, _ object) { p["destinations"] = append(p["destinations"].([]any), destination(p)) }, "two destinations with the name nas"},
		"index":               {top("index", "/none/x.db"), "gone or was replaced"},
		"relative index":      {top("index", "x.db"), "path of its index was changed"},
		"scan end":            {top("scan_ended", "2001-01-01T00:00:00Z"), "now has another scan"},
		"scan ID":             {top("scan_id", "x"), "now has another scan"},
		"no scan ID":          {func(p, _ object) { delete(p, "scan_id") }, "now has another scan"},
		"contents":            {set("contents", "x"), "its files changed: some have another name"},
		"newer format":        {func(p, _ object) { p["format"] = format + 1; p["new"] = 1 }, "from a newer diskmap"},
		"older format":        {top("format", copyFormat-1), "it has format 1, and this diskmap reads formats 2 and 3. Make a new plan"},
		"adopts in format 2":  {set("adopt", true), "it has format 2, which can't have an entry to record"},
		"format of the wrong": {top("format", "1"), "format"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			path := w.saved()
			w.edit(path, tc.edit)
			if p, _, err := w.recheck(path); p != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRead_RefusesOtherFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *world, path string)
		want   string
	}{
		"second value": {func(w *world, path string) { w.append(path, "{}") }, "after top-level value"},
		"field twice": {func(w *world, path string) {
			data, err := os.ReadFile(path)
			w.check(err)
			w.check(os.WriteFile(path, bytes.Replace(data, []byte(`"id":`), []byte(`"id": "x", "id":`), 1), 0o600))
		}, "duplicate"},
		"cut off":  {func(w *world, path string) { w.check(os.Truncate(path, 100)) }, "EOF"},
		"empty":    {func(w *world, path string) { w.check(os.Truncate(path, 0)) }, "EOF"},
		"large":    {func(w *world, path string) { w.append(path, strings.Repeat(" ", maxFile)) }, "it is larger than 16 MiB"},
		"link":     {func(w *world, path string) { w.check(os.Rename(path, path+"2")); w.check(os.Symlink(path+"2", path)) }, "it is a link"},
		"folder":   {func(w *world, path string) { w.check(os.Remove(path)); w.mkdir(path) }, "not a regular file"},
		"pipe":     {func(w *world, path string) { w.check(os.Remove(path)); w.check(unix.Mkfifo(path, 0o600)) }, "not a regular file"},
		"missing":  {func(w *world, path string) { w.check(os.Remove(path)) }, "no such file"},
		"an index": {func(w *world, path string) { w.check(os.Rename(w.scan(w.home), path)) }, "invalid character"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			path := w.saved()
			tc.change(w, path)
			if p, _, err := w.recheck(path); p != nil || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), path) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func (w *world) append(path, more string) {
	data, err := os.ReadFile(path)
	w.check(err)
	w.check(os.WriteFile(path, append(data, more...), 0o600))
}

func TestCheck_AfterChanges(t *testing.T) {
	const newPlan = "Make a new plan with"
	index := func(w *world, path string) (index string) {
		w.edit(path, func(plan, _ object) { index = plan["index"].(string) })
		return index
	}
	classified := func(w *world, path string, days int64) {
		w.cfg.Rules.NASAfterDays = days
		_, err := classify.Run(w.t.Context(), classify.Request{Path: index(w, path), Home: w.home, Rules: w.cfg.Rules, Now: time.Now()}, nil)
		w.check(err)
	}
	for name, tc := range map[string]struct {
		change func(w *world, path string)
		wants  []string // none if the plan still holds
	}{
		"new file":      {func(w *world, _ string) { w.file(w.old+"/sub/x", 1, 700) }, []string{"~/Documents/old: its files changed, and are now 3 files"}},
		"recent file":   {func(w *world, _ string) { w.file(w.old+"/sub/x", 1, 1) }, []string{"~/Documents/old: it is not in a plan made now: sub/x was modified on "}},
		"new warning":   {func(w *world, _ string) { w.check(os.Link(w.old+"/sub/small", w.old+"/again")) }, []string{"its files changed", "its warnings changed"}},
		"source gone":   {func(w *world, _ string) { w.check(os.RemoveAll(w.old)) }, []string{"~/Documents/old: it is not in a plan made now: last use unknown: a large file changed, is gone"}},
		"target exists": {func(w *world, _ string) { w.mkdir(w.drive + "/Docs/old") }, []string{"something is already at its target"}},
		"both are gone": {func(w *world, _ string) {
			w.check(errors.Join(os.RemoveAll(w.old), os.RemoveAll(w.home+"/Videos/film")))
		}, []string{"~/Documents/old: ", "~/Videos/film: "}},
		"one gone, one to elsewhere": {func(w *world, _ string) {
			w.check(os.RemoveAll(w.old))
			w.mirror(w.home+"/Videos", w.drive+"/V")
		}, []string{"~/Documents/old: ", "~/Videos/film: its target is now " /* and the ID differs */}},
		"no mirror":        {func(w *world, _ string) { clear(w.cfg.Destinations["nas"].Mirror) }, []string{"no mirror in the config covers it"}},
		"excluded":         {func(w *world, _ string) { w.cfg.Scan.Exclude = []string{w.old} }, []string{"which the config excludes"}},
		"protected":        {func(w *world, _ string) { w.cfg.Protect.Paths = []string{w.old + "/sub"} }, []string{"it contains ", "which the config protects"}},
		"target protected": {func(w *world, _ string) { w.cfg.Protect.Paths = []string{w.drive + "/Docs"} }, []string{"its target ", "which the config protects"}},
		"rules":            {func(w *world, _ string) { w.cfg.Rules.NASAfterDays++ }, []string{"[rules] in the config differ"}},
		"drive gone":       {func(w *world, _ string) { w.check(os.Remove(w.drive)) }, []string{"destination nas at ", "it is not connected"}},
		"drive full":       {func(w *world, _ string) { w.volume.Free = gib }, []string{"doesn't have enough room: ", "1.0 GiB free, and 1.0 GiB must stay free", "Make a new plan with: "}},
		"plain folder":     {func(w *world, _ string) { w.volume.Mounted = false }, []string{"plain folder"}},
		"other drive":      {func(w *world, _ string) { w.volume.UUID = "U-2" }, []string{`Destination nas is now the volume with the UUID "U-2", not "U-1"`}},
		"index deleted":    {func(w *world, path string) { w.check(os.Remove(index(w, path))) }, []string{"gone or was replaced", newPlan}},
		"index damaged":    {func(w *world, path string) { w.file(index(w, path), 100, 1) }, []string{"gone or was replaced", newPlan}},
		"index is a link": {func(w *world, path string) {
			at := index(w, path)
			w.check(os.Rename(at, at+"2"))
			w.check(os.Symlink(at+"2", at))
		}, []string{"gone or was replaced", newPlan}},
		"another scan": {func(w *world, path string) {
			w.check(os.Rename(w.scan(w.home), index(w, path)))
		}, []string{"now has another scan", newPlan}},
		"renamed file": {func(w *world, _ string) {
			w.check(os.Rename(w.old+"/sub/small", w.old+"/sub/other"))
		}, []string{"~/Documents/old: its files changed: some have another name, size or time"}},
		"renamed folder":     {func(w *world, _ string) { w.check(os.Rename(w.old+"/sub", w.old+"/sub2")) }, []string{"some have another name, size or time"}},
		"folder looked into": {func(w *world, _ string) { w.check(os.Chtimes(w.old+"/sub", time.Now(), time.Now())) }, nil},
		"scan without a classification": {func(w *world, path string) {
			res, err := walk.Scan(w.t.Context(), walk.Request{Roots: []string{w.home}, OneFilesystem: true, DataDir: w.data}, nil)
			w.check(err)
			w.check(os.Rename(res.Path, index(w, path)))
		}, []string{"gone or was replaced", newPlan}},
		"classified again":        {func(w *world, path string) { classified(w, path, 365) }, nil},
		"classified in other way": {func(w *world, path string) { classified(w, path, 900) }, []string{"~/Documents/old: ", "~/Videos/film: ", "doesn't list it as unused"}},
		"a newer scan":            {func(w *world, _ string) { w.scan(w.home) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			path := w.saved()
			tc.change(w, path)
			p, _, err := w.recheck(path)
			if (err == nil) != (len(tc.wants) == 0) || (p == nil) != (err != nil) {
				t.Fatalf("%+v, err = %v", p, err)
			}
			if refused := (Refused)(nil); err != nil && !errors.As(err, &refused) {
				t.Errorf("not refused: %v", err)
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestCheck_TellsScansOfTheSameSecondApart(t *testing.T) {
	w := newWorld(t)
	for range 5 {
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		path := w.saved()
		f, err := Read(t.Context(), path)
		w.check(err)
		w.file(w.home+"/new2", 1, 1)
		other := w.scan(w.home)
		r, err := index.Open(other)
		w.check(err)
		ended := r.Summary().FinishedAt
		w.check(r.Close())
		if !ended.Equal(f.plan.ScanEnded) {
			continue
		}
		w.check(os.Rename(other, f.plan.Index))
		if p, _, err := w.recheck(path); p != nil || err == nil || !strings.Contains(err.Error(), "now has another scan") {
			t.Errorf("%+v, err = %v", p, err)
		}
		return
	}
	t.Skip("no two scans ended in the same second")
}

// The file is a selection from what a new plan has, not a record of what was in the first one.
func TestCheck_AcceptsAnEntryOfANewerPlan(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Music/new", 1, 1)
	w.file(w.home+"/Music/album/x", big, 800)
	path := w.saved()
	_, code, err := w.recheck(path)
	w.check(err)
	f, err := Read(t.Context(), path)
	w.check(err)
	w.mirror(w.home+"/Music", w.drive+"/Music")
	newer, err := Make(t.Context(), w.request(f.plan.Index))
	w.check(err)
	i := slices.IndexFunc(newer.Entries, func(e Entry) bool { return e.Source == w.home+"/Music/album" })
	if i < 0 {
		t.Fatalf("entries %q", w.moves(newer))
	}
	w.edit(path, func(plan, _ object) { plan["entries"] = append(plan["entries"].([]any), newer.Entries[i]) })
	p, other, err := w.recheck(path)
	w.check(err)
	if len(p.Entries) != 3 || other == code || p.Destinations[0].Need != newer.Destinations[0].Need {
		t.Errorf("entries %q, codes %s and %s", w.moves(p), code, other)
	}
}

func TestSave_NeedsAScanID(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	db, err := sql.Open("sqlite", p.Index)
	w.check(err)
	_, err = db.Exec("ALTER TABLE scans DROP COLUMN scan_id; PRAGMA user_version=3")
	w.check(errors.Join(err, db.Close()))
	if p, err = Make(t.Context(), w.request(p.Index)); err != nil || len(p.Entries) == 0 {
		t.Fatalf("no preview for an older index: %v", err)
	}
	if path, err := p.Save(t.Context(), w.data); path != "" || err == nil || !strings.Contains(err.Error(), "has no scan ID") {
		t.Errorf("saved %q, %v", path, err)
	}
}

func TestCheck_NoticesAnIndexReplacedMeanwhile(t *testing.T) {
	w := newWorld(t)
	f, err := Read(t.Context(), w.saved())
	w.check(err)
	w.during = func() { w.check(os.Rename(w.scan(w.home), f.plan.Index)) }
	p, err := f.Check(t.Context(), w.request(""))
	if p != nil || !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "replaced") || !strings.Contains(err.Error(), makeNew) {
		t.Errorf("%+v, err = %v", p, err)
	}
}

func TestCheck_Cancelled(t *testing.T) {
	w := newWorld(t)
	path := w.saved()
	ctx, cancel := context.WithCancel(t.Context())
	f, err := Read(ctx, path)
	w.check(err)
	w.during = cancel
	if p, err := f.Check(ctx, w.request("")); p != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("%v, %v", p, err)
	}
	if f, err := Read(ctx, path); f != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("%v, %v", f, err)
	}
}

func TestCheckEntry(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Documents/half/film", big, 800)
	w.file(w.home+"/Documents/half/closed/x", 1, 800)
	w.check(os.Chmod(w.home+"/Documents/half/closed", 0)) // so the report can't judge half
	t.Cleanup(func() { _ = os.Chmod(w.home+"/Documents/half/closed", 0o700) })
	path := w.saved()
	f, err := Read(t.Context(), path)
	w.check(err)
	all, err := f.Check(t.Context(), w.request(""))
	w.check(err)
	if all.Unjudged != 0 {
		t.Errorf("%d not judged", all.Unjudged)
	}
	i := slices.IndexFunc(all.Entries, func(e Entry) bool { return e.Source == w.old })
	entry, other := all.Entries[i], all.Entries[1-i]

	req := w.request("")
	var asked []string
	lastUsed := req.LastUsed
	req.LastUsed = func(ctx context.Context, paths []string) ([]time.Time, error) {
		asked = append(asked, paths...)
		return lastUsed(ctx, paths)
	}
	one, err := f.CheckEntry(t.Context(), req, entry)
	w.check(err)
	if len(one.Entries) != 1 || one.Entries[0].ID != entry.ID || one.Entries[0].Contents != entry.Contents || one.Destinations[0].Need != entry.Needs {
		t.Errorf("entries %q", w.moves(one))
	}
	if !slices.Equal(asked, []string{w.old + "/video"}) || len(one.Undecided) != 0 {
		t.Errorf("asked about %q, undecided %q", asked, w.why(one))
	}
	w.check(os.RemoveAll(other.Source))
	if _, err := f.CheckEntry(t.Context(), w.request(""), entry); err != nil {
		t.Errorf("without the other one: %v", err)
	}
	if _, err := f.CheckEntry(t.Context(), w.request(""), other); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "Videos/film: it is not in a plan made now") {
		t.Errorf("err = %v", err)
	}
	w.file(w.old+"/sub/x", 1, 700)
	if _, err := f.CheckEntry(t.Context(), w.request(""), entry); err == nil || !strings.Contains(err.Error(), "its files changed") {
		t.Errorf("err = %v", err)
	}

	rest := f.Without(func(e Entry) bool { return e.ID == entry.ID })
	if got := rest.Entries(); len(got) != 1 || got[0].ID != other.ID || rest.Code != f.Code || len(f.Entries()) != 2 {
		t.Errorf("%d entries are left", len(got))
	}
}

func TestList(t *testing.T) {
	w := newWorld(t)
	list := func() []SavedFile {
		t.Helper()
		before := snapshot(t, w.data)
		found, err := List(w.data)
		w.check(err)
		if after := snapshot(t, w.data); !maps.Equal(before, after) {
			t.Errorf("before %v\nafter  %v", before, after)
		}
		return found
	}
	if found := list(); len(found) != 0 {
		t.Errorf("without a folder: %+v", found)
	}
	w.mkdir(w.data + "/plans")
	if found := list(); len(found) != 0 {
		t.Errorf("in an empty folder: %+v", found)
	}

	path := w.saved()
	data, err := os.ReadFile(path)
	w.check(err)
	now := time.Now()
	for name, days := range map[string]int{"a.json": 1, "b.json": 3, "c.json": 3, "broken.json": 2, ".hidden.json": 1, ".plan-1.partial": 1, "notes.txt": 1} {
		body, at := data, now.AddDate(0, 0, -days)
		if name == "broken.json" {
			body = data[:100]
		}
		w.check(os.WriteFile(w.data+"/plans/"+name, body, 0o600))
		w.check(os.Chtimes(w.data+"/plans/"+name, at, at))
	}
	found := list()
	var names []string
	for _, f := range found {
		names = append(names, filepath.Base(f.Path))
		if broken := filepath.Base(f.Path) == "broken.json"; broken != (f.Err != nil) {
			t.Errorf("%s: %v", f.Path, f.Err)
		} else if !broken && (f.Folders != 2 || f.Size < 3*big || f.Index == "" || filepath.Dir(f.Index) != w.data) {
			t.Errorf("%+v", f)
		}
	}
	if want := []string{filepath.Base(path), "a.json", "broken.json", "c.json", "b.json"}; !slices.Equal(names, want) {
		t.Errorf("listed %q, want %q", names, want)
	}
	if age := now.Sub(found[1].Saved).Round(time.Hour); age < 23*time.Hour || age > 25*time.Hour {
		t.Errorf("saved %v ago", age)
	}

	if found, err := List(w.data + "2"); err == nil || found != nil {
		t.Errorf("without data_dir: %+v, %v", found, err)
	}
}
