package report

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

func openFiles(t *testing.T, path string, search FileSearch, lastUsed LastUsed) *Report {
	t.Helper()
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, LastUsed: lastUsed, Files: &search})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// filesOf builds, classifies and opens an index of the whole disk.
func filesOf(t *testing.T, search FileSearch, items ...item) *Report {
	t.Helper()
	path := build(t, now, []string{"/"}, items...)
	classified(t, path, rules)
	return openFiles(t, path, search, nil)
}

func TestLargeFiles_OnlyLooseUserData(t *testing.T) {
	loads := home + "/Downloads"
	recent := file(loads+"/notes.txt", 1, 1)
	for name, tc := range map[string]struct {
		items          []item
		want           []string
		small, undated Total
		units          Total
	}{
		"old video next to a new file": {items: []item{file(loads+"/video", 10*gib, 500), recent}, want: []string{loads + "/video 10737418240"}},
		"covered by a folder row":      {items: []item{file(loads+"/old/video", 10*gib, 500), recent}},
		"covered by a row of files":    {items: []item{file(loads+"/video", gib, 500), file(loads+"/app/go.mod", 1, 1)}},
		"files next to a project": {items: []item{file(loads+"/video", gib, 500), recent, file(loads+"/app/go.mod", 1, 1), file(loads+"/app/data", gib, 500)},
			want: []string{loads + "/video 1073741824"}},
		"repository":                         {items: []item{file(loads+"/r/.git/x", 1, 1), file(loads+"/r/x", gib, 500), file(loads+"/r/a/x", gib, 500), recent}, units: Total{2, 2 * gib, 0}},
		"possible repository":                {items: []item{{path: loads + "/r", skip: index.Unreadable}, file(loads+"/r/x", gib, 500), recent}, units: Total{1, gib, 0}},
		"package":                            {items: []item{file(loads+"/P.photoslibrary/x", gib, 500), file(loads+"/P.photoslibrary/a/x", gib, 500), file(loads+"/P.photoslibrary/new", 1, 1)}, units: Total{2, 2 * gib, 0}},
		"next to a project in a package":     {items: []item{file(loads+"/P.app/p/go.mod", 1, 1), file(loads+"/P.app/other/x", gib, 500), file(loads+"/P.app/x", gib, 500), recent}, units: Total{2, 2 * gib, 0}},
		"in a package, but not old or large": {items: []item{file(loads+"/P.app/x", gib, 5), file(loads+"/P.app/y", gib/2, 500), recent}},
		"build output or cache":              {items: []item{file(loads+"/node_modules/x", gib, 500), file(home+"/.npm/x", gib, 500), recent}},
		"more caches": {items: []item{file(home+"/.go/pkg/mod/x", gib, 500), file(home+"/.bun/install/cache/x", gib, 500), file(home+"/.nuget/packages/x", gib, 500), file(home+"/.gradle/caches/x", gib, 500),
			file(home+"/.go/pkg/mod/new", 1, 1), file(home+"/.bun/install/cache/new", 1, 1), file(home+"/.nuget/packages/new", 1, 1), file(home+"/.gradle/caches/new", 1, 1)}},
		"files in the Poetry cache": {items: []item{file(home+"/.cache/pypoetry/artifacts/x", 2*gib, 500), file(home+"/.cache/pypoetry/virtualenvs/x", 3*gib, 500),
			file(home+"/.cache/pypoetry/x", gib, 500), file(home+"/.cache/pypoetry/new", 1, 1), recent}},
		"only files in the Poetry cache": {items: []item{file(home+"/.cache/pypoetry/x", gib, 500), file(home+"/.cache/pypoetry/new", 1, 1), recent}},
		"not user data":                  {items: []item{file(home+"/Library/Application Support/x", gib, 500), file("/other/x", gib, 500), recent}},
		"unknown and future times": {items: []item{{path: loads + "/x", size: gib, undated: true}, file(loads+"/y", 2*gib, -2), recent},
			undated: Total{2, 3 * gib, 0}},
		"exactly the age": {items: []item{file(loads+"/x", gib, 365), {path: loads + "/y", size: gib, age: 365*day + time.Second}, recent},
			want: []string{loads + "/y 1073741824"}},
		"little allocated": {items: []item{{path: loads + "/cloud", size: 9 * gib, allocated: 1, age: 500 * day}, file(loads+"/x", gib-1, 500), file(loads+"/y", gib-1, 9), recent},
			small: Total{1, gib - 1, 0}},
		"small in a small folder": {items: []item{file(loads+"/x", gib/2, 500), recent}, small: Total{1, gib / 2, 0}},
		"ties by path": {items: []item{file(home+"/b/x", gib, 500), file(home+"/b/new", 1, 1), file(home+"/a/y", gib, 500), file(home+"/a/new", 1, 1), file(home+"/a/x", gib, 400)},
			want: []string{home + "/a/x 1073741824", home + "/a/y 1073741824", home + "/b/x 1073741824"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := filesOf(t, FileSearch{}, tc.items...)
			same(t, "files", lines(page(t, r, LargeFiles)), tc.want...)
			if r.small != tc.small || r.undated != tc.undated || r.inUnits != tc.units {
				t.Errorf("small = %v, undated = %v, in units = %v", r.small, r.undated, r.inUnits)
			}
			for _, row := range page(t, r, Unused) {
				if row.Path == loads && slices.Contains(tc.items, recent) {
					t.Errorf("the folder is in the report too: %+v", row)
				}
			}
		})
	}
}

func TestLargeFiles_HardLinksCountOnce(t *testing.T) {
	link := func(path string, ino uint64) item { return item{path: path, size: gib, age: 500 * day, ino: ino} }
	r := filesOf(t, FileSearch{},
		file(home+"/a/new", 1, 1), file(home+"/b/new", 1, 1), file(home+"/a/single", 3*gib, 500),
		link(home+"/b/twice", 1), link(home+"/a/twice", 1),
		link(home+"/a/covered", 2), link(home+"/b/old/covered", 2),
		link(home+"/a/cached", 3), link(home+"/.npm/cached", 3),
		link(home+"/a/packed", 4), link(home+"/a/P.app/packed", 4), link(home+"/b/P.app/x", 5), link(home+"/b/P.app/y", 5),
		file(home+"/a/P.app/new", 1, 1), file(home+"/b/P.app/new", 1, 1))
	same(t, "files", lines(page(t, r, LargeFiles)), home+"/a/single 3221225472", home+"/a/packed 1073741824", home+"/a/twice 1073741824")
	if r.inUnits != (Total{1, gib, 0}) {
		t.Errorf("in units = %v", r.inUnits)
	}
	want := Total{3, 5 * gib, 0}
	if got := r.Total(LargeFiles, 0); got != want || r.windows[0].Total != want {
		t.Errorf("total = %v, windows = %v", got, r.windows)
	}
}

func TestLargeFiles_DaysChangeOnlyThisSection(t *testing.T) {
	path := build(t, now, []string{"/"}, file(home+"/a/new", 1, 1), file(home+"/a/x", gib, 100), file(home+"/a/y", 2*gib, 200), file(home+"/a/z", 4*gib, 400),
		file(home+"/old/x", gib, 500), item{path: home + "/half/x", size: gib, undated: true}, file(home+"/small/x", gib/2, 500),
		file(home+"/p/go.mod", 1, 200), file(home+"/p/node_modules/x", 1, 1), file(home+"/.npm/x", 1, 1))
	classified(t, path, rules)
	plain := open(t, path, nil)
	if rows := plain.rows[LargeFiles]; rows != nil || plain.windows != nil {
		t.Errorf("not asked for, but found %v", rows)
	}
	for days, want := range map[int64][]string{
		0:   {"z"},
		90:  {"z", "y", "x"},
		150: {"z", "y"},
		500: nil,
	} {
		r := openFiles(t, path, FileSearch{Days: days}, nil)
		same(t, fmt.Sprint(days, " days"), names(page(t, r, LargeFiles)), want...)
		counts := []Window{{90, Total{3, 7 * gib, 0}}, {180, Total{2, 6 * gib, 0}}, {365, Total{1, 4 * gib, 0}}}
		switch days {
		case 150:
			counts = slices.Insert(counts, 1, Window{150, Total{2, 6 * gib, 0}})
		case 500:
			counts = append(counts, Window{Days: 500})
		}
		if !slices.Equal(r.windows, counts) {
			t.Errorf("%d days: windows = %v, want %v", days, r.windows, counts)
		}
		for s := range LargeFiles {
			if got, want := page(t, r, s), page(t, plain, s); !reflect.DeepEqual(got, want) || r.Total(s, 0) != plain.Total(s, 0) {
				t.Errorf("%d days, section %d: %+v, want %+v", days, s, got, want)
			}
		}
		if r.Undecided != plain.Undecided {
			t.Errorf("%d days: undecided = %d, want %d", days, r.Undecided, plain.Undecided)
		}
	}
}

func TestLargeFiles_LastUse(t *testing.T) {
	home, path := live(t, "recent", "exact", "over", "undated", "changed", "last")
	at := now.Add(-300 * day)
	if err := os.Chtimes(filepath.Join(home, "changed"), at, at); err != nil {
		t.Fatal(err)
	}
	a := &answers{dates: map[string]time.Time{"recent": now.Add(-250 * day), "exact": now.Add(-365 * day),
		"over": now.Add(-366 * day), "last": now.Add(-900 * day)}}
	r := openFiles(t, path, FileSearch{}, a.lastUsed)
	first, err := r.Page(t.Context(), LargeFiles, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	same(t, "first page", names(first), "over")
	same(t, "asked", a.asked, "recent", "exact", "over")
	if more := r.More(LargeFiles, 1); more != "and 3 more, 6.0 GiB, not checked for a recent use" {
		t.Errorf("more = %q", more)
	}
	rows := page(t, r, LargeFiles)
	same(t, "all", names(rows), "over", "undated", "last")
	used, changed := r.LeftOut(LargeFiles)
	known, unknown := r.LastUses(LargeFiles)
	if used != (Total{2, 11 * gib, 0}) || changed != (Total{1, 2 * gib, 0}) || known != (Total{2, 5 * gib, 0}) || unknown != (Total{1, 3 * gib, 0}) {
		t.Errorf("used %v, changed %v, known %v, unknown %v", used, changed, known, unknown)
	}
	if all := r.windows[2].Allocated; all != used.Allocated+changed.Allocated+known.Allocated+unknown.Allocated {
		t.Errorf("the rest doesn't add up to %d", all)
	}
	if e := rows[0].Explanation; !strings.Contains(e, "last used "+date(now.Add(-366*day))) || rows[0].Unknown != "" {
		t.Errorf("explanation = %q", e)
	}
	if e := rows[1].Explanation; !strings.Contains(e, "Last use unknown: Spotlight has no date for it.") || rows[1].Unknown != NoDate {
		t.Errorf("explanation = %q", e)
	}
	if used, _ := r.LeftOut(Unused); used != (Total{}) {
		t.Errorf("Unused also left out %v", used)
	}

	// With fewer days, less recent uses and changes don't matter.
	r = openFiles(t, path, FileSearch{Days: 200}, a.lastUsed)
	same(t, "200 days", names(page(t, r, LargeFiles)), "recent", "exact", "over", "undated", "changed", "last")
	if err := os.Remove(filepath.Join(home, "last")); err != nil {
		t.Fatal(err)
	}
	rows = page(t, openFiles(t, path, FileSearch{}, a.lastUsed), LargeFiles)
	if last := rows[len(rows)-1]; last.Unknown != Changed || !strings.Contains(last.Explanation, "Last use unknown: it changed, is gone") {
		t.Errorf("a missing file: %+v", last)
	}
}

func TestLargeFiles_NeedTheEndOfTheScan(t *testing.T) {
	path := build(t, time.Time{}, []string{"/"}, file(home+"/new", 1, 1), file(home+"/x", 2*gib, 500))
	classified(t, path, rules)
	r := openFiles(t, path, FileSearch{}, nil)
	_, _, below := r.Text(LargeFiles)
	if rows := page(t, r, LargeFiles); len(rows) != 0 || r.undated != (Total{1, 2 * gib, 0}) || !strings.Contains(strings.Join(below, "\n"), "when the scan ended: 1 file") {
		t.Errorf("rows = %+v, below = %q", rows, below)
	}
}

func TestRoutes(t *testing.T) {
	destinations := map[string]config.Destination{
		"nas":  {Mirror: map[string]string{"/a/b": "/nas/b", "/a/both": "/nas/both"}},
		"deep": {Mirror: map[string]string{"/a/b/c": "/deep/c", "/a/both/": "/deep/both"}},
	}
	for dir, want := range map[string][]string{
		"/a/b": {"nas"}, "/a/b/x/y": {"nas"}, "/a/b/c": {"deep"}, "/a/b/c/d": {"deep"}, "/a/b/cc": {"nas"},
		"/a/bc": nil, "/a": nil, "/": nil, "/a/both/x": {"deep", "nas"}, "/a/b/../bc": nil,
		index.DataVolume + "/a/b/x": {"nas"}, index.DataVolume + "/a/b/c": {"deep"}, index.DataVolume + "x/a/b": nil,
	} {
		same(t, dir, routes(destinations, dir), want...)
	}
	mixed := map[string]config.Destination{"far": {Mirror: map[string]string{index.DataVolume + "/a": "/far"}}, "near": {Mirror: map[string]string{"/a/b": "/near"}}}
	for _, volume := range []string{"", index.DataVolume} {
		same(t, "the closest", routes(mixed, volume+"/a/b/x"), "near")
		same(t, "the other", routes(mixed, volume+"/a/x"), "far")
	}
	same(t, "a mirror of everything", routes(map[string]config.Destination{"all": {Mirror: map[string]string{"/": "/all"}}}, "/x"), "all")
	if got := routes(nil, "/a"); got != nil {
		t.Errorf("without destinations: %q", got)
	}
}

func TestLargeFiles_Routes(t *testing.T) {
	search := FileSearch{Destinations: map[string]config.Destination{
		"nas": {Mirror: map[string]string{home + "/a": "/nas/a", home + "/b/x": "/nas/x", home + "/c": "/nas/c"}},
		"usb": {Mirror: map[string]string{home + "/c": "/usb/c"}}}}
	r := filesOf(t, search, file(home+"/a/new", 1, 1), file(home+"/a/x", 3*gib, 500), file(home+"/b/new", 1, 1), file(home+"/b/x", 2*gib, 500),
		file(home+"/c/new", 1, 1), file(home+"/c/x", gib, 500))
	rows := page(t, r, LargeFiles)
	if len(rows) != 3 || !strings.HasSuffix(rows[0].Explanation, " Archive route: nas.") || !strings.HasSuffix(rows[1].Explanation, " No archive route.") ||
		!strings.HasSuffix(rows[2].Explanation, " No single archive route: nas and usb mirror the same folder.") {
		t.Fatalf("rows = %+v", rows)
	}
	_, above, _ := r.Text(LargeFiles)
	if !strings.Contains(strings.Join(above, "\n"), "With an archive route: 1 file, 3.0 GiB. Without one: 2 files, 3.0 GiB.") {
		t.Errorf("above = %q", above)
	}
}

func TestLargeFiles_NoSizeLimit(t *testing.T) {
	path := build(t, now, []string{"/"}, file(home+"/new", 1, 1), file(home+"/x", big, 500), item{path: home + "/cloud", size: gib, allocated: -1, age: 500 * day})
	classified(t, path, config.Rules{StaleDays: 90, NASAfterDays: 365})
	r := openFiles(t, path, FileSearch{}, nil)
	same(t, "files", names(page(t, r, LargeFiles)), "x")
	if r.small != (Total{}) {
		t.Errorf("small = %v", r.small)
	}
}

func TestLargeFiles_FoldersOfTheReportStayMentioned(t *testing.T) {
	_, path := live(t, "old/used", "old/never")
	a := &answers{dates: map[string]time.Time{"used": now.Add(-3 * day)}}
	r := openFiles(t, path, FileSearch{}, a.lastUsed)
	_, _, before := r.Text(LargeFiles)
	page(t, r, Unused)
	_, _, after := r.Text(LargeFiles)
	if !slices.Equal(before, after) || !strings.Contains(strings.Join(after, "\n"), "1 folder") || !strings.Contains(strings.Join(after, "\n"), "in neither list") {
		t.Errorf("before %q, after %q", before, after)
	}
}

// A file can change between reading two of its names, so either one can have the newer time.
func TestLargeFiles_NewestNameDecides(t *testing.T) {
	items := []item{file(home+"/a/new", 1, 1), file(home+"/b/new", 1, 1), file(home+"/p/go.mod", 1, 1)}
	var want []string
	var windows [3]Total
	var undated Total
	var ino uint64
	name := func(path string, days int64) item {
		return item{path: path, size: gib, age: time.Duration(days) * day, ino: ino, undated: days == 0}
	}
	for _, tc := range []struct {
		first, second int64 // days, 0 if unknown and negative in the future
		windows       int   // that count it
		undated       int
	}{
		{500, 400, 3, 0}, {500, 200, 2, 0}, {500, 100, 1, 0}, {500, 1, 0, 0}, {500, 0, 0, 1}, {500, -2, 0, 1},
	} {
		for _, days := range [][2]int64{{tc.first, tc.second}, {tc.second, tc.first}} {
			for _, folder := range []string{"/a", "/b", "/p"} { // the same one, another one and a project
				ino++
				path := fmt.Sprintf("%s/a/%02d: %d or %d", home, ino, days[0], days[1])
				items = append(items, name(path, days[0]), name(fmt.Sprintf("%s%s/%02d~other", home, folder, ino), days[1]))
				for i := range tc.windows {
					windows[i].count(index.File{Allocated: gib})
				}
				if undated.Rows += tc.undated; tc.undated > 0 {
					undated.Allocated += gib
				}
				if tc.windows == 3 {
					want = append(want, path+" 1073741824")
				}
			}
		}
	}
	// A name can be too small to look at, if the file was cut off meanwhile.
	ino++
	items = append(items, name(home+"/a/whole", 500), item{path: home + "/a/cut", size: 1, age: day, ino: ino})
	r := filesOf(t, FileSearch{}, items...)
	same(t, "files", lines(page(t, r, LargeFiles)), want...)
	for i, w := range r.windows {
		if w.Total != windows[i] {
			t.Errorf("%d days: %v, want %v", w.Days, w.Total, windows[i])
		}
	}
	if r.undated != undated {
		t.Errorf("undated = %v, want %v", r.undated, undated)
	}
}

func TestLargeFiles_LastUseOfEveryName(t *testing.T) {
	path := linkedPair(t)
	for what, tc := range map[string]struct {
		uses   [2]int64 // days, 0 if unknown
		listed bool
		why    index.Unknown
	}{
		"both long ago":        {[2]int64{400, 700}, true, ""},
		"one recent":           {[2]int64{400, 3}, false, ""},
		"one unknown":          {[2]int64{400, 0}, true, NoDate},
		"unknown and a recent": {[2]int64{0, 3}, false, ""},
	} {
		for _, uses := range [][2]int64{tc.uses, {tc.uses[1], tc.uses[0]}} {
			a := &answers{dates: map[string]time.Time{}}
			for i, name := range []string{"a", "b"} {
				if uses[i] != 0 {
					a.dates[name] = now.Add(-time.Duration(uses[i]) * day)
				}
			}
			r := openFiles(t, path, FileSearch{}, a.lastUsed)
			rows := page(t, r, LargeFiles)
			same(t, what+": asked", a.asked, "a", "b")
			used, _ := r.LeftOut(LargeFiles)
			if tc.listed {
				if len(rows) != 1 || rows[0].Unknown != tc.why || filepath.Base(rows[0].Path) != "a" || used.Rows != 0 {
					t.Errorf("%s %v: rows = %+v, used = %v", what, uses, rows, used)
				}
			} else if len(rows) != 0 || used != (Total{1, gib, 0}) {
				t.Errorf("%s %v: rows = %+v, used = %v", what, uses, rows, used)
			}
			if r.windows[2].Total != (Total{1, gib, 0}) {
				t.Errorf("%s: windows = %v", what, r.windows)
			}
		}
	}
	if rows := page(t, openFiles(t, path, FileSearch{}, nil), LargeFiles); len(rows) != 1 || rows[0].Unknown != NoSpotlight {
		t.Errorf("without a provider: %+v", rows)
	}
}

// linkedPair returns an index of a folder with the names a and b of one old file, and a new file.
func linkedPair(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(-500 * day)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := errors.Join(os.WriteFile(a, nil, 0o600), os.Truncate(a, big), os.Chtimes(a, at, at), os.Link(a, b)); err != nil {
		t.Fatal(err)
	}
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := index.File{Dir: 1, Name: "b", Size: big, Allocated: gib, Mtime: at.Unix(), Dev: 1, Ino: 7, Nlink: 2}
	err = errors.Join(w.AddDir(index.Dir{ID: 1, Name: dir}), w.AddFile(index.File{Dir: 1, Name: "new", Mtime: now.Unix()}), w.AddFile(link))
	link.Name = "a"
	if err := errors.Join(err, w.AddFile(link)); err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{dir}, FinishedAt: now.Unix(), Scope: &index.Scope{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := classify.Run(t.Context(), classify.Request{Path: res.Path, Home: dir, Rules: rules, Now: now}, nil); err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func TestLargeFiles_HomeIsNoRepository(t *testing.T) {
	r := filesOf(t, FileSearch{}, item{path: home, skip: index.Unreadable}, file(home+"/new", 1, 1), file(home+"/x", gib, 500))
	same(t, "files", lines(page(t, r, LargeFiles)), home+"/x 1073741824")
}

func TestLargeFiles_Over100MBWhateverTheLimit(t *testing.T) {
	path := build(t, now, []string{"/"}, file(home+"/new", 1, 1), file(home+"/under", 75_000_000, 500), file(home+"/equal", LargeFile, 500), file(home+"/over", LargeFile+1, 500),
		item{path: home + "/sparse", size: 2 * LargeFile, allocated: 55_000_000, age: 500 * day}, item{path: home + "/sparser", size: 2 * LargeFile, allocated: 45_000_000, age: 500 * day})
	classified(t, path, config.Rules{StaleDays: 90, NASAfterDays: 365, MinUnusedSize: 50_000_000})
	r := openFiles(t, path, FileSearch{}, nil)
	same(t, "files", names(page(t, r, LargeFiles)), "over", "sparse")
	if _, above, _ := r.Text(LargeFiles); !strings.Contains(above[0], "Single files over 100 MB, with at least 48 MiB allocated, in your user data") {
		t.Errorf("above = %q", above[0])
	}
}
