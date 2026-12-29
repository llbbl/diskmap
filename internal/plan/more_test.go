package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

func TestMake_ClosestMirrorWins(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Documents/work/new", 1, 1)
	w.file(w.home+"/Documents/work/a b/done", big, 800)
	w.mirror(w.home+"/Documents/work", w.drive+"/Work")
	w.mirror(w.home, w.drive+"/Home")
	w.cfg.Destinations["far"] = config.Destination{Root: w.drive, Mirror: map[string]string{w.home: w.drive + "/Far"}}
	p := w.make()
	got := strings.Split(w.moves(p), ", ")
	slices.Sort(got)
	if want := []string{"folder Documents/old > Docs/old", "folder Documents/work/a b > Work/a b"}; !slices.Equal(got, want) {
		t.Errorf("entries %q, undecided %q", got, w.why(p))
	}
}

func TestMake_BothPathForms(t *testing.T) {
	w := newWorld(t)
	long := walk.Alias(w.home)
	if long == "" {
		t.Skip("this system has one path for each file")
	}
	w.cfg.Destinations["nas"].Mirror[long+"/Documents"] = w.drive + "/Docs"
	delete(w.cfg.Destinations["nas"].Mirror, w.home+"/Documents")
	for _, root := range []string{w.home, long} {
		p, err := Make(t.Context(), w.request(w.scan(root)))
		if err != nil {
			t.Fatal(err)
		}
		if got := w.moves(p); got != "folder Documents/old > Docs/old" {
			t.Errorf("%s: entries %q, undecided %q", root, got, w.why(p))
		} else if e := p.Entries[0]; e.Dir == 0 || e.Indexed != root+"/Documents/old" {
			t.Errorf("%s: folder %d of the index at %s", root, e.Dir, e.Indexed)
		}
	}
}

func TestMake_OnlyAcceptsTheFile(t *testing.T) {
	w := newWorld(t)
	req := w.request(w.scan(w.home))
	other, err := os.Stat(w.scan(w.home))
	w.check(err)
	req.File = other
	if _, err := Make(t.Context(), req); !errors.Is(err, index.ErrReplaced) {
		t.Errorf("err = %v", err)
	}
	req.File, err = os.Stat(req.Index)
	w.check(err)
	if _, err := Make(t.Context(), req); err != nil {
		t.Error(err)
	}
}

func TestMake_UnknownEvidence(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Documents/small/x", 1, 800)
	req := w.request(w.scan(w.home))
	req.LastUsed = nil
	p, err := Make(t.Context(), req)
	if err != nil || len(p.Entries) != 0 || len(p.Undecided) != 2 || !strings.Contains(w.why(p), "last use unknown: "+report.Reason(report.NoSpotlight)) {
		t.Errorf("%v, %+v", err, p)
	}
}

func TestMake_InvalidUTF8(t *testing.T) {
	p := planner{Plan: &Plan{}}
	if err := p.add(t.Context(), &report.Row{Path: "/a/\xff"}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("err = %v", err)
	}
}

func TestMake_Destination(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*world)
		want   string // in Problem, or "short"
	}{
		"missing":       {func(w *world) { w.check(os.Remove(w.drive)) }, "not connected"},
		"leftover":      {func(w *world) { w.volume.Mounted = false }, "plain folder"},
		"wrong volume":  {func(w *world) { w.uuid("U-2") }, "another volume"},
		"no UUID":       {func(w *world) { w.uuid("U-1"); w.volume.UUID = "" }, "no UUID"},
		"unknown UUID":  {func(w *world) { w.volume.UUID, w.volume.UUIDUnknown = "", true }, "which drive it is"},
		"no size":       {func(w *world) { w.volume.Total = 0 }, "how much space"},
		"no room":       {func(w *world) { w.volume.Free = gib + uint64(w.needs()) - 1 }, "short"},
		"right volume":  {func(w *world) { w.uuid("u-1") }, ""},
		"exactly fits":  {func(w *world) { w.volume.Free = gib + uint64(w.needs()) }, ""},
		"unusual space": {func(w *world) { w.volume.Free = 1 << 63 }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.change(w)
			p := w.make()
			if len(p.Entries) != 1 || len(p.Destinations) != 1 {
				t.Fatalf("no preview: %q", w.why(p))
			}
			d, before := p.Destinations[0], snapshot(t, filepath.Dir(w.home))
			if d.Short != (tc.want == "short") || (tc.want == "" || tc.want == "short") != (d.Problem == "") || tc.want != "short" && !strings.Contains(d.Problem, tc.want) {
				t.Errorf("%+v, want %q", d, tc.want)
			}
			path, err := p.Save(t.Context(), w.data)
			if (err == nil) != (tc.want == "") {
				t.Errorf("Save = %q, %v", path, err)
			}
			if after := snapshot(t, filepath.Dir(w.home)); err != nil && !maps.Equal(before, after) {
				t.Error("a failed Save changed something")
			}
		})
	}
}

func (w *world) uuid(uuid string) {
	d := w.cfg.Destinations["nas"]
	d.VolumeUUID = uuid
	w.cfg.Destinations["nas"] = d
}

func TestMake_RoomIsSharedOnOneVolume(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Videos/new", 1, 1)
	w.file(w.home+"/Videos/a/film", big, 800)
	w.cfg.Destinations["b"] = config.Destination{Root: w.drive, Mirror: map[string]string{w.home + "/Videos": w.drive + "/V"}}
	w.volume.Free = gib + 2*big
	p := w.make()
	if len(p.Entries) != 2 || len(p.Destinations) != 2 || !p.Destinations[0].Short || !p.Destinations[1].Short {
		t.Errorf("%q, %+v, %q", w.moves(p), p.Destinations, w.why(p))
	}
	w.volume.Free = gib + uint64(p.Destinations[0].Need+p.Destinations[1].Need) - 100
	for _, tc := range []struct {
		total uint64
		freed int64
		short bool
	}{{w.volume.Total, 99, true}, {w.volume.Total, 100, false}, {w.volume.Total + 1, 100, true}} {
		req := w.request(p.Index)
		req.Freed = map[uint64]int64{tc.total: tc.freed}
		p, err := Make(t.Context(), req)
		w.check(err)
		for _, d := range p.Destinations {
			if d.Short != tc.short || d.Free != int64(w.volume.Free) {
				t.Errorf("%+v: %+v", tc, d)
			}
		}
	}
}

func TestWithout(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Videos/new", 1, 1)
	w.file(w.home+"/Videos/a/film", big, 800)
	w.file(w.home+"/Videos/b/film", big, 800)
	w.cfg.Destinations["b"] = config.Destination{Root: w.drive, Mirror: map[string]string{w.home + "/Videos": w.drive + "/V"}}
	w.volume.Free = gib + 5*big/2 // for two of the three, in both destinations together
	p := w.make()
	describe := func(p *Plan) string {
		all := p.ID + p.Created.String() + w.moves(p)
		for _, d := range p.Destinations {
			all += fmt.Sprintf("\n%+v", *d)
		}
		return all
	}
	before := describe(p)
	if len(p.Entries) != 3 || len(p.Destinations) != 2 || !p.Destinations[0].Short || !p.Destinations[1].Short {
		t.Fatalf("%s\n%s", before, w.why(p))
	}
	for name, tc := range map[string]struct {
		out   []string
		short bool
		dests int
	}{
		"nothing":              {nil, true, 2},
		"one of two":           {[]string{"/Videos/a"}, false, 2},
		"all of a destination": {[]string{"/Documents/old"}, false, 1},
		"all of a larger one":  {[]string{"/Videos/a", "/Videos/b"}, false, 1},
		"everything":           {[]string{"/Videos/a", "/Videos/b", "/Documents/old"}, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			leaveOut := func(e Entry) bool { return slices.Contains(tc.out, strings.TrimPrefix(e.Source, w.home)) }
			rest := p.Without(leaveOut)
			if len(rest.Entries) != 3-len(tc.out) || slices.ContainsFunc(rest.Entries, leaveOut) || len(rest.Destinations) != tc.dests {
				t.Errorf("entries %q, %d destinations", w.moves(rest), len(rest.Destinations))
			}
			for _, d := range rest.Destinations {
				var need int64
				for _, e := range rest.To(d) {
					need += e.Needs
				}
				if d.Need != need || need == 0 || d.Short != tc.short {
					t.Errorf("%+v, want %d needed, short %v", *d, need, tc.short)
				}
			}
			if rest.ID == p.ID || !rest.Created.After(p.Created) {
				t.Errorf("has the ID %s and time %s of the other plan", rest.ID, rest.Created)
			}
			if after := describe(p); after != before {
				t.Errorf("before %s\nafter  %s", before, after)
			}
		})
	}
}

func TestMake_TargetsDontCollide(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Videos/new", 1, 1)
	w.file(w.home+"/Videos/Old/film", 2*big, 800)
	w.mirror(w.home+"/Videos", w.drive+"/Docs")
	if p := w.make(); len(p.Entries) != 1 || len(p.Undecided) != 1 || !strings.Contains(w.why(p), "collides with that of ") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestMake_ChangesNothing(t *testing.T) {
	w := newWorld(t)
	path := w.scan(w.home)
	before := snapshot(t, filepath.Dir(w.home))
	p, err := Make(t.Context(), w.request(path))
	if err != nil || len(p.Entries) != 1 {
		t.Fatalf("%v, %+v", err, p)
	}
	if after := snapshot(t, filepath.Dir(w.home)); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestMake_Cancelled(t *testing.T) {
	w := newWorld(t)
	path := w.scan(w.home)
	ctx, cancel := context.WithCancel(t.Context())
	w.during = cancel
	if p, err := Make(ctx, w.request(path)); p != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("%v, %v", p, err)
	}

	// A lost network share can block a call for good.
	ctx, cancel = context.WithCancel(t.Context())
	release, asked := make(chan struct{}), make(chan struct{})
	defer close(release)
	req := w.request(path)
	req.Volume = func(string) (mount.Volume, error) {
		close(asked)
		<-release // it is never asked again
		return mount.Volume{}, os.ErrNotExist
	}
	go func() {
		<-asked
		cancel()
	}()
	if p, err := Make(ctx, req); p != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("%v, %v", p, err)
	}
}

func TestSave(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	path, err := p.Save(t.Context(), w.data)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := filepath.Match(w.data+"/plans/plan-*-*.*.json", path); !ok {
		t.Errorf("path %s", path)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode() != 0o600 {
		t.Errorf("%v, %v", st, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{"created", "destinations", "entries", "format", "id", "index", "scan_ended", "scan_id"}) {
		t.Errorf("keys %q", keys)
	}
	if got["format"] != 2.0 || got["id"] == "" || got["scan_id"] == "" || got["index"] != p.Index {
		t.Errorf("plan %s", data)
	}
	if ended, err := time.Parse(time.RFC3339, got["scan_ended"].(string)); err != nil || time.Since(ended) > time.Hour {
		t.Errorf("scan_ended %v, %v", ended, err)
	}
	d := got["destinations"].([]any)[0].(map[string]any)
	if want := map[string]any{"name": "nas", "root": w.drive, "volume_uuid": "U-1"}; !maps.Equal(d, want) {
		t.Errorf("destination %v", d)
	}
	e := got["entries"].([]any)[0].(map[string]any)
	if n := len(e["warnings"].([]any)); n != 0 {
		t.Errorf("%d warnings", n)
	}
	delete(e, "warnings")
	for key, want := range map[string]any{"id": p.Entries[0].ID, "source": w.old, "destination": w.drive + "/Docs/old", "destination_name": "nas",
		"kind": "folder", "files": 2.0, "folders": 1.0, "links": 0.0, "logical_bytes": float64(big + 10), "allocated_bytes": float64(p.Entries[0].Allocated),
		"newest": p.Entries[0].Newest.Format(time.RFC3339), "reason": p.Entries[0].Reason, "contents": p.Entries[0].Contents} {
		if e[key] != want {
			t.Errorf("%s = %v, want %v", key, e[key], want)
		}
		delete(e, key)
	}
	if len(e) != 0 {
		t.Errorf("also has %v", e)
	}

	before := snapshot(t, w.data)
	if path, err := p.Save(t.Context(), w.data); path != "" || !errors.Is(err, os.ErrExist) {
		t.Errorf("a second Save returned %q, %v", path, err)
	}
	after := snapshot(t, w.data)
	delete(before, w.data+"/plans")
	delete(after, w.data+"/plans") // its time changed
	if !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestSave_FailsCleanly(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx    context.Context
		change func(w *world, p *Plan)
	}{
		"no data_dir":    {t.Context(), func(w *world, _ *Plan) { w.data += "/none" }},
		"data_dir unset": {t.Context(), func(w *world, _ *Plan) { w.data = "" }},
		"cancelled":      {cancelled, func(*world, *Plan) {}},
		"no entries":     {t.Context(), func(_ *world, p *Plan) { p.Entries = nil }},
		"index path":     {t.Context(), func(_ *world, p *Plan) { p.Index = "/\xff" }},
		"read-only": {t.Context(), func(w *world, _ *Plan) {
			w.check(os.Chmod(w.data, 0o500))
			w.t.Cleanup(func() { _ = os.Chmod(w.data, 0o700) })
		}},
		"plans is a file":  {t.Context(), func(w *world, _ *Plan) { w.file(w.data+"/plans", 1, 1) }},
		"plans is a link":  {t.Context(), func(w *world, _ *Plan) { w.check(os.Symlink(w.home, w.data+"/plans")) }},
		"year not in JSON": {t.Context(), func(_ *world, p *Plan) { p.Created = time.Date(99999, 1, 1, 0, 0, 0, 0, time.UTC) }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			p, base := w.make(), filepath.Dir(w.home)
			tc.change(w, p)
			before := snapshot(t, base)
			if path, err := p.Save(tc.ctx, w.data); err == nil || path != "" {
				t.Errorf("Save = %q, %v", path, err)
			}
			if after := snapshot(t, base); !maps.Equal(before, after) {
				t.Errorf("before %v\nafter  %v", before, after)
			}
		})
	}
}

// A rename that fails is the last step, after the folder and the file were made.
func TestSave_NoticesAReplacedIndex(t *testing.T) {
	for _, when := range []string{"before", "during the lookup"} {
		t.Run(when, func(t *testing.T) {
			w := newWorld(t)
			p := w.make()
			replace := func() {
				w.check(os.Rename(p.Index, p.Index+".old"))
				w.check(os.WriteFile(p.Index, []byte("another"), 0o600))
			}
			if lookup := p.lookup; when == "before" {
				replace()
			} else {
				p.lookup = func(root string) (mount.Volume, error) {
					replace()
					return lookup(root)
				}
			}
			if path, err := p.Save(t.Context(), w.cfg.DataDir); path != "" || !errors.Is(err, index.ErrReplaced) {
				t.Errorf("saved %q, %v", path, err)
			}
			if _, err := os.Lstat(filepath.Join(w.cfg.DataDir, "plans")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("left the plans folder: %v", err)
			}
		})
	}
}

func TestSave_RemovesWhatItMade(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	w.mkdir(filepath.Join(w.data, "plans", p.Created.Format(nameLayout)))
	if _, err := p.Save(t.Context(), w.data); !errors.Is(err, os.ErrExist) {
		t.Errorf("err = %v", err)
	}
	if names, err := list(w.data + "/plans"); err != nil || len(names) != 1 {
		t.Errorf("%q, %v", names, err)
	}
}

func TestOverlapsAndCollides(t *testing.T) {
	at := func(files bool, ids ...uint64) source {
		s := source{files: files, above: map[fileID]string{}}
		for _, ino := range ids {
			s.id = fileID{1, ino}
			s.above[s.id] = ""
		}
		return s
	}
	for _, tc := range []struct {
		a, b source
		want bool
	}{
		{at(false, 1, 2), at(false, 1, 3), false},
		{at(false, 1, 2), at(false, 1, 2, 3), true},
		{at(true, 1, 2), at(false, 1, 2, 3), false},
		{at(true, 1, 2), at(true, 1, 2), true},
		{at(true, 1, 2), at(false, 1, 2), true},
		{at(false, 1), at(true, 1, 2), true},
	} {
		if tc.a.overlaps(tc.b) != tc.want || tc.b.overlaps(tc.a) != tc.want {
			t.Errorf("%+v and %+v: want %v", tc.a, tc.b, tc.want)
		}
	}
	folder := func(path string) Entry { return Entry{Kind: Folder, Destination: path} }
	files := func(path string, names ...string) Entry { return Entry{Kind: Files, Destination: path, names: names} }
	for _, tc := range []struct {
		a, b Entry
		want bool
	}{
		{folder("/d/a"), folder("/d/b"), false},
		{folder("/d/a"), folder("/d/ab"), false},
		{folder("/d/a"), folder("/d/A"), true},
		{folder("/d/a"), folder("/d/a/b"), true},
		{folder("/d/" + composed), folder("/d/" + decomposed + "/b"), true},
		{files("/d/a", "x"), folder("/d/a/b"), false},
		{files("/d/a", "B"), folder("/d/a/b/c"), true},
		{files("/d/a", "x"), files("/d/a", "y"), true},
		{folder("/d"), files("/d/a", "y"), true},
	} {
		if tc.a.collides(tc.b) != tc.want || tc.b.collides(tc.a) != tc.want {
			t.Errorf("%+v and %+v: want %v", tc.a, tc.b, tc.want)
		}
	}
}

func TestSameName(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"a", "A", true},
		{composed, decomposed, true},
		{"CAF\u00c9", decomposed, true},
		{"\u1ec7", "e\u0323\u0302", true},                              // two accents
		{"\u1eb9\u0302", "\u1ec7", true},                               // one of them separate
		{"\ud55c\uae00", "\u1112\u1161\u11ab\u1100\u1173\u11af", true}, // Korean
		{"\u30ac", "\u30ab\u3099", true},                               // Japanese
		{"cafe", composed, false},
		{"cafe", decomposed, false},
		{composed, "caf\u00e8", false},
		{"\u65e5\u672c", "\u4e2d\u56fd", false},
		{composed + "s", composed, false},
		{"e\u0301", "e\u0341", true},             // one accent with two code points
		{"a\u0323\u0301", "a\u0301\u0323", true}, // two accents in another order
		{"\u0344", "\u0308\u0301", true},         // one that stands for two
		{"K", "\u212a", true},
		{"stra\u00dfe", "STRASSE", true},
	} {
		if sameName(tc.a, tc.b) != tc.want || sameName(tc.b, tc.a) != tc.want {
			t.Errorf("%+q and %+q: want %v", tc.a, tc.b, tc.want)
		}
	}
}

// Not every filesystem finds a file by the other form of its name.
func TestLookalikes(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/"+decomposed+"/x", 1, 1)
	for path, want := range map[string]int{
		w.home + "/" + composed + "/X": 1,
		w.home + "/none/x":             0,
		w.home + "/new/x":              0,
		index.DataVolume + "/none/x":   0,
	} {
		found, err := lookalikes(path)
		if err != nil || len(found) != want {
			t.Errorf("%+q: %+q, %v", path, found, err)
		}
	}
}

func TestMake_MirrorOfTheWholeDisk(t *testing.T) {
	w := newWorld(t)
	clear(w.cfg.Destinations["nas"].Mirror)
	w.mirror("/", w.drive+"/mac")
	if p := w.make(); len(p.Entries) != 1 || p.Entries[0].Destination != w.drive+"/mac"+w.old {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestMake_ShortNames(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Documents/x/film", big, 800)
	w.mirror(w.home+"/Documents/x", w.drive+"/X")
	if p := w.make(); !strings.Contains(w.moves(p), "folder Documents/x > X") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

// On macOS, some folders at the top of the disk are on another volume than it, but only by their short path.
func TestLocate_Firmlink(t *testing.T) {
	w := newWorld(t)
	if walk.Alias(w.old) == "" {
		t.Skip("this system has one path for each file")
	}
	w.elsewhere(w.old, 1)
	p := planner{Plan: &Plan{}}
	if _, err := p.locate(w.old, false); err != nil {
		t.Error(err)
	}
}

func TestMake_DriveChangesDuringTheCheck(t *testing.T) {
	for name, change := range map[string]func(*mount.Volume) error{
		"gone":     func(*mount.Volume) error { return os.ErrNotExist },
		"leftover": func(v *mount.Volume) error { v.Mounted = false; return nil },
		"device":   func(v *mount.Volume) error { v.Device++; return nil },
		"UUID":     func(v *mount.Volume) error { v.UUID = "U-2"; return nil },
		"size":     func(v *mount.Volume) error { v.Total++; return nil },
	} {
		for _, late := range []bool{false, true} {
			w := newWorld(t)
			path := w.scan(w.home)
			req, calls, after := w.request(path), 0, 1
			if late {
				after = 2 // both lookups of Make find the right drive
			}
			req.Volume = func(string) (v mount.Volume, err error) {
				v = w.volume
				if calls++; calls > after {
					err = change(&v)
				}
				return v, err
			}
			p, err := Make(t.Context(), req)
			w.check(err)
			if len(p.Entries) != 1 || (p.Destinations[0].Problem == "") != late {
				t.Errorf("%s: %+v, %q", name, p.Destinations, w.why(p))
			}
			if saved, err := p.Save(t.Context(), w.data); err == nil || p.Destinations[0].Problem == "" {
				t.Errorf("%s, late %v: saved %q", name, late, saved)
			}
		}
	}
}

func TestMake_UsesTheNewestFreeSpace(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	w.volume.Free = gib
	if saved, err := p.Save(t.Context(), w.data); err == nil || !strings.Contains(err.Error(), "enough room") {
		t.Errorf("saved %q, %v", saved, err)
	}
}

// Two volumes of one APFS container have different devices and the same free space.
func TestMake_RoomIsSharedInOneContainer(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Videos/new", 1, 1)
	w.file(w.home+"/Videos/a/film", big, 800)
	other := w.drive + "2"
	w.mkdir(other)
	w.elsewhere(other, 2000)
	w.cfg.Destinations["b"] = config.Destination{Root: other, Mirror: map[string]string{w.home + "/Videos": other + "/V"}}
	req := w.request(w.scan(w.home))
	req.Volume = func(root string) (mount.Volume, error) {
		v := w.volume
		v.Free = gib + 2*big
		if root == other {
			v.Device += 1000
			v.UUID = "U-2"
		}
		return v, nil
	}
	p, err := Make(t.Context(), req)
	w.check(err)
	if len(p.Entries) != 2 || len(p.Destinations) != 2 || !p.Destinations[0].Short || !p.Destinations[1].Short {
		t.Errorf("%q, %+v, %q", w.moves(p), p.Destinations, w.why(p))
	}
}

func TestMake_NeedsRoomForEachFile(t *testing.T) {
	w := newWorld(t)
	for i := range 50 {
		w.file(fmt.Sprintf("%s/tiny/%d", w.old, i), 1, 800)
	}
	w.check(os.Link(w.old+"/video", w.old+"/again"))
	e := w.make().Entries[0]
	want := w.needs()
	if e.Needs != want || want <= 2*big+50 || e.Logical != big+10+50 {
		t.Errorf("needs %d, want %d, logical %d", e.Needs, want, e.Logical)
	}
	if sum(1<<62, 1<<62) != 1<<63-1 || sum(1, 2) != 3 {
		t.Error("sum overflows")
	}
}

func TestSave_RulesChanged(t *testing.T) {
	w := newWorld(t)
	path := w.scan(w.home)
	w.cfg.Rules.NASAfterDays++
	p, err := Make(t.Context(), w.request(path))
	w.check(err)
	if _, err := p.Save(t.Context(), w.data); err == nil || !strings.Contains(err.Error(), "run: diskmap classify '"+p.Index+"'") {
		t.Errorf("err = %v", err)
	}
}

func TestMake_ReasonHasTheLiveTime(t *testing.T) {
	w := newWorld(t)
	w.during = func() { w.file(w.old+"/sub/later", 1, 400) }
	e := w.make().Entries[0]
	// The file is dated after the scan, so its age can be just below 400 days.
	if e.IdleDays < 399 || e.IdleDays > 400 || !strings.Contains(e.Reason, "Newest file "+e.Newest.Format("2006-01-02")+".") {
		t.Errorf("%d days, newest %s: %s", e.IdleDays, e.Newest, e.Reason)
	}
}

func TestMake_CountsUndecidedFolders(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/Documents/half/film", big, 800)
	w.file(w.home+"/Documents/half/closed/x", 1, 800)
	w.check(os.Chmod(w.home+"/Documents/half/closed", 0))
	t.Cleanup(func() { _ = os.Chmod(w.home+"/Documents/half/closed", 0o700) })
	if p := w.make(); p.Unjudged != 1 {
		t.Errorf("%d, %q", p.Unjudged, w.why(p))
	}
}

func TestMake_StaysOutOfThePlaceholder(t *testing.T) {
	w := newWorld(t)
	cloud := w.home + "/Cloud"
	w.file(cloud+"/a/conf.toml", 1, 1)
	w.check(os.Symlink("Cloud/a", w.home+"/link"))
	w.cfg.Path = w.home + "/link/conf.toml"
	w.cfg.DataDir = cloud + "/a"
	w.cfg.Scan.Exclude = []string{cloud + "/a/b", w.home + "/link/x", w.home + "/link"}
	w.mirror(cloud+"/a", w.drive+"/Cloud")
	var top unix.Stat_t
	w.check(lstat(cloud, &top))
	real := lstat
	placeholder = func(st *unix.Stat_t) bool { return st.Ino == top.Ino }
	t.Cleanup(func() { placeholder, alias = walk.Placeholder, walk.Alias })
	alias = func(path string) string {
		if config.Within(cloud, path) {
			t.Errorf("looked for another path of %s", path)
		}
		return walk.Alias(path)
	}
	lstat = func(path string, st *unix.Stat_t) error {
		if path != cloud && config.Within(cloud, path) || path == w.home+"/link/x" {
			t.Errorf("looked at %s", path)
		}
		return real(path, st)
	}
	if p := w.make(); w.moves(p) != "folder Documents/old > Docs/old" {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
	p := planner{Plan: &Plan{}}
	if _, err := p.locate(cloud+"/a", false); err == nil || !strings.Contains(err.Error(), "Cloud is in the cloud") {
		t.Errorf("err = %v", err)
	}
}

func TestResolve(t *testing.T) {
	w := newWorld(t)
	w.check(os.Symlink("../Documents/old/sub", w.home+"/Documents/up"))
	w.check(os.Symlink(w.home+"/Documents/up/..", w.home+"/abs"))
	w.check(os.Symlink("loop", w.home+"/loop"))
	for path, want := range map[string]string{
		"/":                            "/",
		w.old:                          w.old,
		w.home + "/Documents/up/small": w.old + "/sub/small",
		w.home + "/abs/video":          w.old + "/video",
	} {
		if at, st, err := resolve(path); err != nil || at != want || st.Ino == 0 {
			t.Errorf("%s: %s, %v", path, at, err)
		}
	}
	for path, want := range map[string]error{w.home + "/loop": unix.ELOOP, w.home + "/none/x": unix.ENOENT, w.home + "/new/x": unix.ENOTDIR} {
		if at, _, err := resolve(path); !errors.Is(err, want) {
			t.Errorf("%s: %s, %v", path, at, err)
		}
	}
}

func TestCheckTarget_ManyNames(t *testing.T) {
	w := newWorld(t)
	var names []string
	for i := range 4000 {
		w.file(fmt.Sprintf("%s/V/%s %d", w.drive, composed, i), 1, 1)
		names = append(names, fmt.Sprintf("%s %d", composed, i+4000))
	}
	e := Entry{Kind: Files, Destination: w.drive + "/V", names: names}
	d := &Destination{Root: w.drive, volume: w.volume}
	start := time.Now()
	if err := checkTarget(t.Context(), d, e); err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
	e.names = append(e.names, strings.ToUpper(decomposed)+" 7")
	if err := checkTarget(t.Context(), d, e); err == nil {
		t.Error("missed the same name in another form")
	}
}

// None of these come from what is really in the selected folder.
func TestMake_LooksUpNothingOutside(t *testing.T) {
	for name, link := range map[string]string{"itself": "", "on the way": "..", "below": "sub"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.file(w.old+"/sub/film", big, 800)
			req := w.request(w.scan(w.home))
			moved, outside := filepath.Join(w.old, link), w.data+"/outside"
			w.check(os.Rename(moved, outside))
			w.check(os.Symlink(outside, moved))
			ask := req.LastUsed
			req.LastUsed = func(ctx context.Context, paths []string) ([]time.Time, error) {
				for _, path := range paths {
					if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
						t.Errorf("asked about %s, which is %s, %v", path, real, err)
					}
				}
				return ask(ctx, paths)
			}
			p, err := Make(t.Context(), req)
			w.check(err)
			if w.moves(p) != "" || len(p.Undecided) != 1 {
				t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
			}
		})
	}
}

// Both spellings are the same for macOS, and only their canonical form shows it.
func TestMake_FilesOnlyInAnotherSpelling(t *testing.T) {
	const name, same = "e\u0301", "e\u0341"
	w := newWorld(t)
	w.mirror(w.home+"/Videos", w.drive+"/Videos")
	w.file(w.home+"/Videos/"+name, big, 800)
	w.file(w.home+"/Videos/app/go.mod", 5, 1)
	w.file(w.drive+"/Videos/"+same, 5, 1)
	if p := w.make(); strings.Contains(w.moves(p), "Videos") || !strings.Contains(w.why(p), "Videos: ") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

// The filesystem can know a name that the listing doesn't show in any known form.
func TestCheckTarget_AsksTheFilesystem(t *testing.T) {
	w := newWorld(t)
	w.mkdir(w.drive + "/V")
	before := lstat
	lstat = func(path string, st *unix.Stat_t) error {
		if path == w.drive+"/V/x" {
			path = w.drive + "/V"
		}
		return before(path, st)
	}
	e := Entry{Kind: Files, Destination: w.drive + "/V", names: []string{"x"}}
	if err := checkTarget(t.Context(), &Destination{Root: w.drive, volume: w.volume}, e); err == nil {
		t.Error("the target is taken")
	}
}

func TestSave_NeedsAnExclusiveRename(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	real := rename
	t.Cleanup(func() { rename = real })
	rename = func(string, string) error { return &os.LinkError{Op: "rename", Err: unix.ENOTSUP} }
	before := snapshot(t, w.data)
	if path, err := p.Save(t.Context(), w.data); err == nil || path != "" || !strings.Contains(err.Error(), "replacing another plan") {
		t.Errorf("%q, %v", path, err)
	}
	if after := snapshot(t, w.data); len(after) != len(before) {
		t.Errorf("left behind: %v", after)
	}
}

func TestSave_OnlyOneWins(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	const savers = 16
	results := make(chan string, savers)
	for i := range savers {
		mine := *p
		mine.ID = fmt.Sprint("saver ", i)
		mine.Destinations = []*Destination{new(*p.Destinations[0])}
		go func() {
			if _, err := mine.Save(t.Context(), w.data); err != nil {
				results <- ""
				return
			}
			results <- mine.ID
		}()
	}
	var won []string
	for range savers {
		if id := <-results; id != "" {
			won = append(won, id)
		}
	}
	files, err := os.ReadDir(w.data + "/plans")
	w.check(err)
	if len(won) != 1 || len(files) != 1 {
		t.Fatalf("winners %q, %d files", won, len(files))
	}
	saved, err := os.ReadFile(w.data + "/plans/" + files[0].Name())
	w.check(err)
	if !strings.Contains(string(saved), `"`+won[0]+`"`) {
		t.Errorf("%s won, but the file is\n%s", won[0], saved)
	}
}

// No folder in ~/.vm is ever a project, but a repository there still only works as a whole.
func TestMake_RepositoryAboveInAHiddenFolder(t *testing.T) {
	w := newWorld(t)
	w.mirror(w.home+"/.vm", w.drive+"/Vm")
	w.file(w.home+"/.vm/new", 1, 1)
	w.file(w.home+"/.vm/images/disk", big, 800)
	if p := w.make(); !strings.Contains(w.moves(p), ".vm/images") {
		t.Fatalf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
	w.during = func() { w.mkdir(w.home + "/.vm/.git") }
	if p := w.make(); strings.Contains(w.moves(p), ".vm") || !strings.Contains(w.why(p), ".vm/images: it now belongs to a project") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestKeys(t *testing.T) {
	want := Keys("/a/B/" + composed)
	for _, path := range []string{"/A/b/" + decomposed, index.DataVolume + "/a/B/" + composed, strings.ToLower(index.DataVolume) + "/a/B/" + composed} {
		if got := Keys(path); len(got) != 3 || !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	if got := Keys(index.DataVolume + "s/a"); len(got) != 4 {
		t.Errorf("%q", got)
	}
}

// Files in the cache folder of Poetry stay, also if a mirror covers them.
func TestMake_PoetryCache(t *testing.T) {
	for name, folders := range map[string][]string{"only files": nil, "with folders": {"artifacts", "virtualenvs"}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.mirror(w.home+"/.cache", w.drive+"/cache")
			w.file(w.home+"/.cache/pypoetry/loose", big, 800)
			for _, folder := range folders {
				w.file(w.home+"/.cache/pypoetry/"+folder+"/x", big, 800)
			}
			if got := w.moves(w.make()); got != "folder Documents/old > Docs/old" {
				t.Errorf("moves = %s", got)
			}
		})
	}
}

func TestMake_Protected(t *testing.T) {
	const kept = ", which the config protects"
	for name, tc := range map[string]struct {
		protect func(*world) string
		during  func(*world)
		want    string // empty if the folder can still be moved
	}{
		"itself":          {func(w *world) string { return w.old }, nil, "it is "},
		"around":          {func(w *world) string { return w.home + "/Documents" }, nil, "it is inside "},
		"file inside":     {func(w *world) string { return w.old + "/sub/small" }, nil, "it contains "},
		"in another case": {func(w *world) string { return w.home + "/documents/OLD/Sub" }, nil, "it contains "},
		"by a link":       {func(w *world) string { w.check(os.Symlink(w.old+"/sub", w.home+"/link")); return w.home + "/link" }, nil, "it contains "},
		"by a link to around": {func(w *world) string {
			w.check(os.Symlink(w.home+"/Documents", w.home+"/link"))
			return w.home + "/link"
		}, nil, "it is inside "},
		"by a link that leaves it by ..": {func(w *world) string {
			w.file(w.home+"/kept/x", 1, 1)
			w.check(os.Symlink("Documents/old/../../kept/x", w.home+"/link"))
			return w.home + "/link"
		}, nil, "it is something on the way to "},
		"by a link that leaves the folder above by ..": {func(w *world) string {
			w.file(w.home+"/kept/x", 1, 1)
			w.check(os.Symlink("Documents/../kept/x", w.home+"/link"))
			return w.home + "/link"
		}, nil, ""},
		"by a link inside to outside": {func(w *world) string {
			w.file(w.home+"/kept/x", 1, 1)
			w.check(errors.Join(os.Symlink(w.home+"/kept", w.old+"/way"), os.Symlink(w.old, w.home+"/link")))
			at := unix.NsecToTimespec(time.Now().AddDate(-3, 0, 0).UnixNano()) // or the folder counts as used
			w.check(unix.UtimesNanoAt(unix.AT_FDCWD, w.old+"/way", []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW))
			return w.home + "/link/way/x"
		}, nil, "it contains "},
		"in the data volume": {func(w *world) string { return index.DataVolume + w.old }, nil, "it is "},
		"missing at first":   {func(w *world) string { return w.old + "/later" }, func(w *world) { w.file(w.old+"/later", 1, 700) }, "it contains "},
		"in the cloud too":   {func(w *world) string { w.cfg.Scan.Exclude = []string{w.old}; return w.old }, nil, "it is "},

		"sibling":               {func(w *world) string { w.file(w.home+"/Documents/ol/x", 1, 1); return w.home + "/Documents/ol" }, nil, ""},
		"sibling with a suffix": {func(w *world) string { w.file(w.old+"2/x", 1, 1); return w.old + "2" }, nil, ""},
		"nothing there":         {func(w *world) string { return w.old + "/none" }, nil, ""},

		"target":             {func(w *world) string { return w.drive + "/Docs/old" }, nil, "its target "},
		"around the target":  {func(w *world) string { return w.drive }, nil, "its target "},
		"target, other case": {func(w *world) string { return w.drive + "/DOCS" }, nil, "its target "},
		"in the target":      {func(w *world) string { return w.drive + "/Docs/old/sub/other" }, nil, "would hold "},
		"next to the target": {func(w *world) string { w.mkdir(w.drive + "/Docs/older"); return w.drive + "/Docs/older" }, nil, ""},
		"target, by a link": {func(w *world) string {
			w.mkdir(w.drive + "/Docs")
			w.check(os.Symlink(w.drive+"/Docs", w.home+"/link"))
			return w.home + "/link"
		}, nil, "its target "},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cfg.Protect.Paths = []string{tc.protect(w)}
			if tc.during != nil {
				w.during = func() { tc.during(w) }
			}
			p := w.make()
			moves, why := w.moves(p), w.why(p)
			if tc.want == "" {
				if moves != "folder Documents/old > Docs/old" {
					t.Errorf("entries %q, undecided %q", moves, why)
				}
				return
			}
			if moves != "" || !strings.Contains(why, tc.want) || !strings.Contains(why, kept) && !strings.Contains(why, "which the config excludes") {
				t.Errorf("entries %q, undecided %q, want %q", moves, why, tc.want+kept)
			}
		})
	}
}

// A link above the root of a destination is fine, so the config can have another path for a target.
func TestMake_ProtectedTargetBehindALink(t *testing.T) {
	for name, protect := range map[string]string{"nothing": "", "folder": "/Docs", "missing": "/Docs/old/sub/other"} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.mkdir(w.drive + "/Docs")
			link := filepath.Dir(w.drive) + "/link"
			w.check(os.Symlink(filepath.Dir(w.drive), link))
			w.elsewhere(link+"/drive", 1000)
			w.cfg.Destinations["nas"] = config.Destination{Root: link + "/drive", Mirror: map[string]string{w.home + "/Documents": link + "/drive/Docs"}}
			if protect != "" {
				w.cfg.Protect.Paths = []string{w.drive + protect}
			}
			p := w.make()
			if why := w.why(p); (len(p.Entries) == 0) != (protect != "") || protect != "" && !strings.Contains(why, "which the config protects") {
				t.Errorf("entries %q, undecided %q", w.moves(p), why)
			}
			if protect != "/Docs" {
				return
			}
			pl := &planner{Request: w.request(""), protected: map[fileID]keep{}, routes: map[fileID][]route{}}
			w.check(pl.loadConfig())
			pl.reserved = nil
			if err := pl.checkWay(Entry{Destination: link + "/drive/Docs/old", Kind: Folder}); err == nil {
				t.Error("not found by its file ID")
			}
		})
	}
}

// Only the link is kept, not everything else that is reached through it.
func TestMake_LinkOnTheWayToProtectedIsNoFolder(t *testing.T) {
	w := newWorld(t)
	link := filepath.Dir(w.drive) + "/link"
	w.check(os.Symlink(filepath.Dir(w.drive), link))
	w.elsewhere(link+"/drive", 1000)
	w.cfg.Destinations["nas"] = config.Destination{Root: link + "/drive", Mirror: map[string]string{w.home + "/Documents": link + "/drive/Docs"}}
	w.cfg.Protect.Paths = []string{link + "/kept"}
	if p := w.make(); len(p.Entries) != 1 {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

// Only the files in the folder move, so a folder that a protected path leaves by ".." stays.
func TestMake_FilesOnlyOnTheWayToProtected(t *testing.T) {
	w := newWorld(t)
	w.mirror(w.home+"/Videos", w.drive+"/Videos")
	w.file(w.home+"/Videos/film", big, 800)
	w.file(w.home+"/Videos/app/go.mod", 5, 1)
	w.file(w.home+"/kept/x", 1, 1)
	w.check(os.Symlink("Videos/../kept/x", w.home+"/link"))
	w.cfg.Protect.Paths = []string{w.home + "/link"}
	if p := w.make(); !strings.Contains(w.moves(p), "files Videos > Videos") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestMake_ProtectedTargetOnAMissingDrive(t *testing.T) {
	w := newWorld(t)
	w.check(os.Remove(w.drive))
	w.cfg.Protect.Paths = []string{w.drive + "/Docs"}
	if p := w.make(); w.moves(p) != "" || !strings.Contains(w.why(p), "which the config protects") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

// An archive drive is often left out of scans, and is still where the files go.
func TestMake_ExcludedTargetIsFine(t *testing.T) {
	w := newWorld(t)
	w.mkdir(w.drive + "/Docs")
	w.cfg.Scan.Exclude = []string{w.drive, w.drive + "/Docs"}
	if p := w.make(); w.moves(p) != "folder Documents/old > Docs/old" {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestCheckNames_FilesOnly(t *testing.T) {
	p := &planner{reserved: []reserved{{Keys("/nas/a/one"), keep{"one", true}}, {Keys("/nas/a/two/x"), keep{"x", true}}, {Keys("/nas/a/three"), keep{"three", false}}}}
	for name, refused := range map[string]bool{"one": true, "ONE": true, "two": true, "three": false, "four": false} {
		if err := p.checkNames(Entry{Kind: Files, names: []string{name}}, "/nas/a"); (err != nil) != refused {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMake_UncheckableProtectionStopsThePlan(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/closed/in/x", 1, 1)
	path := w.scan(w.home)
	w.check(os.Chmod(w.home+"/closed", 0))
	t.Cleanup(func() { _ = os.Chmod(w.home+"/closed", 0o700) })
	w.cfg.Protect.Paths = []string{w.home + "/closed/in/x"}
	if p, err := Make(t.Context(), w.request(path)); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("plan = %+v, err = %v", p, err)
	}
}

func TestProtection(t *testing.T) {
	w := newWorld(t)
	docs := w.home + "/Documents"
	w.file(docs+"/old2/x", 1, 1)
	w.file(w.home+"/kept/x", 1, 1)
	w.check(errors.Join(os.Symlink(w.old, w.home+"/link"), os.Symlink(w.home+"/kept", docs+"/way"), os.Symlink(docs+"/way/x", w.home+"/chain")))
	w.check(errors.Join(os.Symlink(w.home+"/kept/x", docs+"/file"), os.Symlink("/none/x", docs+"/broken"), os.Symlink(w.old+"/video", w.home+"/video")))
	for name, tc := range map[string]struct {
		protect, path string
		filesOnly     bool
		want          bool
	}{
		"itself":               {w.old, w.old, false, true},
		"inside":               {docs, w.old + "/sub", false, true},
		"holds a folder":       {w.old + "/sub", docs, false, true},
		"holds a file":         {w.old + "/video", docs, false, true},
		"same prefix":          {w.old, docs + "/old2", false, false},
		"same prefix, reverse": {docs + "/old2", w.old, false, false},
		"other case":           {w.home + "/documents/OLD", w.old, false, true},
		"other Unicode form":   {w.home + "/" + composed, w.home + "/" + decomposed + "/x", false, true},
		"path in the volume":   {w.old, index.DataVolume + w.old + "/sub", false, true},
		"entry in the volume":  {index.DataVolume + w.old, w.old, false, true},

		"by a link":                     {w.home + "/link", w.old + "/sub", false, true},
		"below a link":                  {w.home + "/link/sub", w.old, false, true},
		"next to it below a link":       {w.home + "/link/sub", w.old + "/other", false, false},
		"holds a link on the way":       {w.home + "/chain", docs, false, true},
		"next to a link on the way":     {w.home + "/chain", w.old, false, false},
		"files next to a link's way":    {w.home + "/chain", docs, true, false},
		"missing":                       {docs + "/gone", docs + "/gone", false, true},
		"inside missing":                {docs + "/gone", docs + "/gone/x", false, true},
		"holds missing":                 {docs + "/gone/x", docs + "/gone", false, true},
		"next to missing":               {docs + "/gone", docs + "/gone2", false, false},
		"missing drive":                 {"/none/a", "/none/a/b", false, true},
		"files in it":                   {w.old, w.old, true, true},
		"files, one is protected":       {w.old + "/video", w.old, true, true},
		"files, could be a missing":     {w.old + "/gone", w.old, true, true},
		"files next to a folder":        {w.old + "/sub", w.old, true, false},
		"files above a protected file":  {w.old + "/sub/small", w.old, true, false},
		"files next to a link":          {docs + "/way", docs, true, false},
		"files next to a file link":     {docs + "/file", docs, true, false},
		"files next to a broken link":   {docs + "/broken", docs, true, false},
		"files next to a linked folder": {w.home + "/link", docs, true, false},
		"files, one by a link":          {w.home + "/video", w.old, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			find, problems, err := Protection(t.Context(), []string{"/none/else", tc.protect})
			if err != nil || len(problems) > 0 {
				t.Fatal(problems, err)
			}
			want := ""
			if tc.want {
				want = tc.protect
			}
			if got := find(tc.path, tc.filesOnly); got != want {
				t.Errorf("%q, want %q", got, want)
			}
		})
	}
}

func TestProtection_LooksOnce(t *testing.T) {
	w := newWorld(t)
	find, _, err := Protection(t.Context(), []string{w.home + "/Documents"})
	w.check(err)
	before := lstat
	defer func() { lstat = before }()
	lstat = func(path string, _ *unix.Stat_t) error { t.Errorf("looked at %s", path); return unix.ENOENT }
	if find(w.old, false) == "" {
		t.Error("not found")
	}
}

func TestProtection_NothingAndCancelled(t *testing.T) {
	if find, problems, err := Protection(t.Context(), nil); find != nil || problems != nil || err != nil {
		t.Errorf("nothing protected: %q, %v", problems, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := Protection(ctx, []string{"/none"}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestProtection_GoesOnByName(t *testing.T) {
	w := newWorld(t)
	w.file(w.home+"/locked/in/x", 1, 1)
	w.check(errors.Join(os.Symlink(w.home+"/loop", w.home+"/loop"), os.Chmod(w.home+"/locked", 0)))
	t.Cleanup(func() { _ = os.Chmod(w.home+"/locked", 0o700) })
	limit := checkLimit
	checkLimit = time.Second
	defer func() { checkLimit = limit }()
	before, asked := lstat, make(chan struct{})
	lstat = func(at string, st *unix.Stat_t) error {
		if at == w.home+"/dead" {
			close(asked)
			select {} // a share that never answers
		}
		return before(at, st)
	}
	defer func() { lstat = before }()

	paths := []string{w.home + "/dead/a", w.home + "/locked/in", w.home + "/loop", w.old}
	find, problems, err := Protection(t.Context(), paths)
	<-asked
	w.check(err)
	var want []string
	for i, why := range []string{"no answer in time", "permission denied", "too many levels of symbolic links"} {
		want = append(want, paths[i]+", which the config protects, can't be checked ("+why+"). Rows are marked by its name only.")
	}
	if !slices.Equal(problems, want) {
		t.Errorf("problems = %q, want %q", problems, want)
	}
	for _, path := range paths {
		if find(path+"/x", false) != path || find(path+"2", false) != "" {
			t.Errorf("%s is not known by its name", path)
		}
	}
}

func TestProtection_NamesThePathInAnError(t *testing.T) {
	before := lstat
	defer func() { lstat = before }()
	lstat = func(string, *unix.Stat_t) error { return errors.New("boom") }
	if _, err := lookUp("/mnt/archive/a"); err == nil || !strings.HasPrefix(err.Error(), "/mnt/archive/a, which the config protects: ") {
		t.Errorf("err = %v", err)
	}
}
