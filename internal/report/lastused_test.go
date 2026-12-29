package report

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/walk"
)

const big = LargeFile + 1

// live creates sparse files, all last changed 400 days ago, in a home folder of their own.
// Their index says that each takes up 1 GiB more than the one after it.
func live(t *testing.T, names ...string) (home, path string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(-400 * day)
	ids := map[string]int64{home: 1}
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.AddDir(index.Dir{ID: 1, Name: home}), w.AddFile(index.File{Dir: 1, Name: "new", Mtime: now.Unix()})); err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		dir, base := filepath.Join(home, filepath.Dir(name)), filepath.Base(name)
		if ids[dir] == 0 {
			ids[dir] = int64(len(ids) + 1)
			if err := errors.Join(os.Mkdir(dir, 0o700), w.AddDir(index.Dir{ID: ids[dir], Parent: 1, Name: filepath.Base(dir)})); err != nil {
				t.Fatal(err)
			}
		}
		file := filepath.Join(dir, base)
		if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Truncate(file, big), os.Chtimes(file, at, at),
			w.AddFile(index.File{Dir: ids[dir], Name: base, Size: big, Allocated: int64(len(names)-i) * gib, Mtime: at.Unix()})); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{home}, FinishedAt: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := classify.Run(t.Context(), classify.Request{Path: res.Path, Home: home, Rules: rules, Now: now}, nil); err != nil {
		t.Fatal(err)
	}
	return home, res.Path
}

// answers looks files up by name and remembers which were asked for.
type answers struct {
	dates map[string]time.Time
	asked []string
}

func (a *answers) lastUsed(_ context.Context, paths []string) (dates []time.Time, _ error) {
	for _, p := range paths {
		a.asked = append(a.asked, filepath.Base(p))
		dates = append(dates, a.dates[filepath.Base(p)])
	}
	return dates, nil
}

func names(rows []Row) (found []string) {
	for _, row := range rows {
		found = append(found, filepath.Base(row.Path))
	}
	return found
}

func TestPage_RecentUseRemovesAFolder(t *testing.T) {
	_, path := live(t, "recent/a", "recent/b", "exact/c", "over/d", "after/e", "undated/f", "part/g", "part/h", "last/i")
	a := &answers{dates: map[string]time.Time{"b": now.Add(-3 * day), "c": now.Add(-365 * day), "d": now.Add(-365*day - time.Second),
		"e": now.Add(9 * day), "g": now.Add(-500 * day), "i": now.Add(-401 * day)}}
	r := open(t, path, a.lastUsed)
	if got := r.Total(Unused, 0).Rows; got != 7 {
		t.Fatalf("%d candidates", got)
	}
	rows, err := r.Page(t.Context(), Unused, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The first two are removed and make room for the next. Nothing after that is looked up.
	same(t, "first page", names(rows), "over")
	same(t, "asked", a.asked, "a", "b", "c", "d")
	if used, changed := r.LeftOut(Unused); used != (Total{2, 24 * gib, 0}) || changed != (Total{}) || r.Total(Unused, 0).Rows != 5 {
		t.Errorf("left out %v and %v of %v", used, changed, r.Total(Unused, 0))
	}
	all := page(t, r, Unused)
	same(t, "all", names(all), "over", "part", "undated", "last")
	if used, _ := r.LeftOut(Unused); len(a.asked) != 9 || used != (Total{3, 29 * gib, 0}) {
		t.Errorf("asked for %q, left out %v", a.asked, used)
	}
	if known, unknown := r.LastUses(Unused); known != (Total{2, 7 * gib, 0}) || unknown != (Total{2, 9 * gib, 0}) {
		t.Errorf("last use known %v, unknown %v", known, unknown)
	}
	for i, want := range []struct {
		unknown index.Unknown
		dated   int
	}{{"", 1}, {NoDate, 1}, {NoDate, 0}, {"", 1}} {
		row := all[i]
		if row.Unknown != want.unknown || row.LastUse.Dated != want.dated || row.LastUse.CheckedAt.IsZero() ||
			strings.Contains(row.Explanation, "Last use unknown") != (want.unknown != "") ||
			strings.Contains(row.Explanation, "Spotlight says now") != (want.dated > 0) {
			t.Errorf("row %d = %+v", i, row)
		}
	}
}

func TestPage_FailedChecksAreUnknown(t *testing.T) {
	old := func(_ context.Context, paths []string) ([]time.Time, error) {
		return slices.Repeat([]time.Time{now.Add(-900 * day)}, len(paths)), nil
	}
	recent := func(_ context.Context, paths []string) ([]time.Time, error) {
		return slices.Repeat([]time.Time{now}, len(paths)), nil
	}
	keep := func(string) error { return nil }
	for name, tc := range map[string]struct {
		change   func(file string) error
		lastUsed LastUsed
		want     index.Unknown
	}{
		"known":     {keep, old, ""},
		"no lookup": {keep, nil, NoSpotlight},
		"no date": {keep, func(_ context.Context, paths []string) ([]time.Time, error) {
			return make([]time.Time, len(paths)), nil
		}, NoDate},
		"error": {keep, func(context.Context, []string) ([]time.Time, error) { return nil, errors.New("broken") }, CheckFailed},
		"too few dates": {keep, func(_ context.Context, paths []string) ([]time.Time, error) {
			return make([]time.Time, len(paths)-1), nil
		}, CheckFailed},
		"missing file": {os.Remove, recent, Changed},
		"other size": {func(f string) error {
			return errors.Join(os.Truncate(f, big+1), os.Chtimes(f, now.Add(-400*day), now.Add(-400*day)))
		}, recent, Changed},
		"other time":             {func(f string) error { return os.Chtimes(f, now, now.Add(-401*day)) }, recent, Changed},
		"modified, but long ago": {func(f string) error { return os.Chtimes(f, now, now.Add(-399*day)) }, recent, Changed},
		"modified in the future": {func(f string) error { return os.Chtimes(f, now, time.Now().Add(9*day)) }, recent, Changed},
		"date is the time of the file": {keep, func(_ context.Context, paths []string) ([]time.Time, error) {
			return []time.Time{now.Add(-400*day + time.Second/2)}, nil
		}, NoDate},
		"date is a second later": {keep, func(_ context.Context, paths []string) ([]time.Time, error) {
			return []time.Time{now.Add(-400*day + time.Second)}, nil
		}, ""},
		"link instead": {func(f string) error { return errors.Join(os.Rename(f, f+"2"), os.Symlink(f+"2", f)) }, recent, Changed},
		"nothing asked for a changed file": {os.Remove, func(context.Context, []string) ([]time.Time, error) {
			t.Error("asked")
			return nil, nil
		}, Changed},
	} {
		t.Run(name, func(t *testing.T) {
			home, path := live(t, "a/-x\n y")
			if err := tc.change(filepath.Join(home, "a/-x\n y")); err != nil {
				t.Fatal(err)
			}
			rows := page(t, open(t, path, tc.lastUsed), Unused)
			if len(rows) != 1 || rows[0].Unknown != tc.want {
				t.Fatalf("rows = %+v, want one with %q", rows, tc.want)
			}
			if known := !strings.Contains(rows[0].Explanation, "Last use unknown"); known != (tc.want == "") {
				t.Errorf("explanation = %q", rows[0].Explanation)
			}
		})
	}
}

func TestPage_RecentChangeRemovesAFolder(t *testing.T) {
	old := func(_ context.Context, paths []string) ([]time.Time, error) {
		return slices.Repeat([]time.Time{now.Add(-900 * day)}, len(paths)), nil
	}
	home, path := live(t, "a/x", "a/y", "b/x")
	at := now.Add(-300 * day)
	if err := os.Chtimes(filepath.Join(home, "a/y"), at, at); err != nil {
		t.Fatal(err)
	}
	r := open(t, path, old)
	same(t, "rows", names(page(t, r, Unused)), "b")
	if used, changed := r.LeftOut(Unused); used != (Total{}) || changed != (Total{1, 5 * gib, 0}) {
		t.Errorf("left out %v for a use and %v for a change", used, changed)
	}
	if row := r.changed[Unused][0]; !row.LastUse.Modified.Equal(at) || row.LastUse.Dated != 0 {
		t.Errorf("last use = %+v", row.LastUse)
	}
}

func TestPage_ShowsDatesInLocalTime(t *testing.T) {
	before := time.Local
	t.Cleanup(func() { time.Local = before })
	time.Local = time.FixedZone("east", 14*60*60)
	_, path := live(t, "a/x")
	r := open(t, path, func(context.Context, []string) ([]time.Time, error) {
		return []time.Time{time.Date(2024, 5, 1, 23, 0, 0, 0, time.UTC)}, nil
	})
	if rows := page(t, r, Unused); len(rows) != 1 || !strings.Contains(rows[0].Explanation, "newest last use 2024-05-02") {
		t.Errorf("rows = %+v", rows)
	}
}

func TestPage_AsksOnlyAboutLargeFiles(t *testing.T) {
	path := build(t, now, []string{"/"}, file(home+"/a/exact", LargeFile, 400), file(home+"/a/x", 2*gib, 1), file(home+"/b/exact", LargeFile, 400),
		file(home+"/b/c/small", gib/16, 400))
	small := rules
	small.MinUnusedSize = LargeFile
	classified(t, path, small)
	r := open(t, path, func(context.Context, []string) ([]time.Time, error) {
		t.Error("asked")
		return nil, nil
	})
	rows := page(t, r, Unused)
	if len(rows) != 1 || rows[0].Unknown != NoLargeFile || rows[0].LastUse.Files != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

func TestPage_LimitsTheFiles(t *testing.T) {
	var files []string
	for i := range maxRowFile + 1 {
		files = append(files, fmt.Sprintf("many/%02d", i))
	}
	_, path := live(t, append(files, "x/x", "y/y")...)
	batches := []int{}
	r := open(t, path, func(_ context.Context, paths []string) ([]time.Time, error) {
		batches = append(batches, len(paths))
		return slices.Repeat([]time.Time{now.Add(-900 * day)}, len(paths)), nil
	})
	r.files = maxRowFile + 1
	rows := page(t, r, Unused)
	if !slices.Equal(batches, []int{maxRowFile, 1}) {
		t.Errorf("batches = %v", batches)
	}
	// One file of the first folder is left out, and the last folder gets no check at all.
	if len(rows) != 3 || rows[0].Unknown != NotChecked || rows[1].Unknown != "" || rows[2].Unknown != NotChecked || !rows[2].LastUse.CheckedAt.IsZero() {
		t.Errorf("rows = %+v", rows)
	}
}

func TestPage_LimitsTheTime(t *testing.T) {
	_, path := live(t, "a/x", "b/x", "c/x")
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32 // the lookup outlives the page
		r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, LastUsed: func(_ context.Context, paths []string) ([]time.Time, error) {
			if calls.Add(1) == 2 {
				time.Sleep(time.Hour) // like a drive that doesn't respond, whatever ctx says
			}
			return slices.Repeat([]time.Time{now.Add(-900 * day)}, len(paths)), nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		start := time.Now()
		rows := page(t, r, Unused)
		if took := time.Since(start); took != maxWait || calls.Load() != 2 {
			t.Errorf("took %s and %d calls", took, calls.Load())
		}
		if len(rows) != 3 || rows[0].Unknown != "" || rows[1].Unknown != NotChecked || rows[2].Unknown != NotChecked {
			t.Errorf("rows = %+v", rows)
		}
		time.Sleep(2 * time.Hour) // until the lookup has ended
	})
}

func TestPage_StopsDuringACheck(t *testing.T) {
	_, path := live(t, "a/x")
	ctx, cancel := context.WithCancel(t.Context())
	stopped := false
	r := open(t, path, func(ctx context.Context, paths []string) ([]time.Time, error) {
		if !stopped {
			stopped = true
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []time.Time{now}, nil
	})
	if rows, err := r.Page(ctx, Unused, 0, 1); !errors.Is(err, context.Canceled) || rows != nil {
		t.Errorf("Page = %v, %v", rows, err)
	}
	// The viewer can ask again, and then the check counts.
	if rows := page(t, r, Unused); len(rows) != 0 || len(r.used[Unused]) != 1 {
		t.Errorf("rows = %+v", rows)
	}
	if _, err := Open(ctx, Request{Path: path}); !errors.Is(err, context.Canceled) {
		t.Errorf("Open: %v", err)
	}
}

func TestParseDates(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for in, want := range map[string][]time.Time{
		"(null)":                    {{}},
		"2026-01-02 03:04:05 +0000": {at},
		"2026-01-02 05:04:05 +0200\x00(null)\x00": {at, {}},
	} {
		if got, err := parseDates(in); err != nil || !slices.EqualFunc(got, want, time.Time.Equal) {
			t.Errorf("%q: %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "/x: could not find /x.\n", "(null)\x00\x00(null)"} {
		if got, err := parseDates(in); err == nil {
			t.Errorf("%q: %v", in, got)
		}
	}
}

func TestSpotlight(t *testing.T) {
	lastUsed := Spotlight()
	if runtime.GOOS != "darwin" {
		if lastUsed != nil {
			t.Error("there is a lookup")
		}
		return
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(dir, "-name"), filepath.Join(dir, "a\nb; c")}
	var files []index.File
	for _, p := range paths {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, index.File{Mtime: st.ModTime().Unix()})
	}
	never := func(time.Time) bool { return false }
	if dates, _, _, err := lookUp(t.Context(), lastUsed, never, files, paths); err != nil || len(dates) != 2 || !dates[0].IsZero() || !dates[1].IsZero() {
		t.Errorf("new files, which were never opened: %v, %v", dates, err)
	}
	if dates, err := lastUsed(t.Context(), append(paths, filepath.Join(dir, "gone"))); err == nil {
		t.Errorf("a missing file: %v", dates)
	}
}

// The walker decides here what the index says about a file it left out.
func TestOpen_AnExcludedFileIsNoProofOfDisuse(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	for name, days := range map[string]int{"docs/old.txt": 500, "docs/child/x": 500, "docs/working.txt": 0, "new": 0,
		"app/package.json": 0, "app/main.js": 0, "app/assets/x": 500, "app/dist/x": 500} {
		path, size, at := filepath.Join(home, name), int64(0), end.AddDate(0, 0, -days)
		if name == "docs/old.txt" {
			size = big
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("data"), 0o600)); err != nil {
			t.Fatal(err)
		}
		if size > 0 {
			err = os.Truncate(path, size)
		}
		if err := errors.Join(err, os.Chtimes(path, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	rules := config.Rules{StaleDays: 90, NASAfterDays: 365, MinUnusedSize: 1}
	old := &answers{dates: map[string]time.Time{"old.txt": end.AddDate(0, 0, -499)}}
	for name, tc := range map[string]struct {
		exclude   []string
		undecided int
	}{
		"all files included":        {nil, 0},
		"the recent file excluded":  {[]string{home + "/docs/working.txt"}, 1},
		"a project marker excluded": {[]string{home + "/app/package.json"}, 0},
	} {
		for source, lastUsed := range map[string]LastUsed{"with last uses": old.lastUsed, "without": nil} {
			t.Run(name+", "+source, func(t *testing.T) {
				built, err := walk.Scan(t.Context(), walk.Request{Roots: []string{home}, Exclude: tc.exclude, DataDir: t.TempDir()}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := classify.Run(t.Context(), classify.Request{Path: built.Path, Home: home, Rules: rules, Now: time.Now()}, nil); err != nil {
					t.Fatal(err)
				}
				r, err := Open(t.Context(), Request{Path: built.Path, Home: home, Rules: rules, LastUsed: lastUsed})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = r.Close() }()
				same(t, "unused", names(page(t, r, Unused)), "child")
				if r.Undecided != tc.undecided {
					t.Errorf("undecided = %d, want %d", r.Undecided, tc.undecided)
				}
			})
		}
	}
}

func TestDirect(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(base+"/a/b", 0o700), os.WriteFile(base+"/a/b/file", nil, 0o600),
		os.Symlink("a", base+"/link"), os.Symlink("file", base+"/a/b/link")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"/a/b/file": true, "/link/b/file": false, "/a/b/link": false, "/a/b": false, "/a/none": false} {
		if _, ok := direct(base + path); ok != want {
			t.Errorf("%s: %v", path, ok)
		}
	}
	t.Cleanup(func() { placeholder = walk.Placeholder })
	for _, path := range []string{"/a", "/a/b/file"} {
		var cloud unix.Stat_t
		if err := lstat(base+path, &cloud); err != nil {
			t.Fatal(err)
		}
		placeholder = func(st *unix.Stat_t) bool { return st.Ino == cloud.Ino }
		if _, ok := direct(base + "/a/b/file"); ok {
			t.Errorf("%s is a cloud placeholder", path)
		}
	}
}

func TestEstimate_LeavesOutWhatPageRemoved(t *testing.T) {
	_, path := live(t, "recent/a", "old/b", "recent/c", "old/d")
	a := &answers{dates: map[string]time.Time{"a": now.Add(-day), "b": now.Add(-400 * day), "d": now.Add(-400 * day)}}
	r := open(t, path, a.lastUsed)
	// A folder is only left out once its page is read, also after an earlier estimate.
	same(t, "before", estimated(t, r, Unused), "Removing all of it would free about 10 GiB.", caveat)
	same(t, "after", estimate(t, r, Unused), "Removing all of it would free about 4.0 GiB.", caveat)
}

func TestEstimate_LeavesOutWhatChanged(t *testing.T) {
	home, path := live(t, "changed/a", "old/b")
	at := now.Add(-300 * day)
	if err := os.Chtimes(filepath.Join(home, "changed/a"), at, at); err != nil {
		t.Fatal(err)
	}
	a := &answers{dates: map[string]time.Time{"b": now.Add(-400 * day)}}
	r := open(t, path, a.lastUsed)
	same(t, "before", estimated(t, r, Unused), "Removing all of it would free about 3.0 GiB.", caveat)
	same(t, "after", estimate(t, r, Unused), "Removing all of it would free about 1.0 GiB.", caveat)
}
