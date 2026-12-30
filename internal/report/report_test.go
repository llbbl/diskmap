package report

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
)

const (
	home = "/homes/me"
	day  = 24 * time.Hour
	gib  = 1 << 30
)

var (
	now   = time.Unix(1_800_000_000, 0)
	rules = config.Rules{StaleDays: 90, NASAfterDays: 365, MinUnusedSize: gib}
)

// item is a file, or a folder with missing contents if skip is set.
type item struct {
	path string
	size int64
	age  time.Duration
	ino  uint64 // of a hard link

	allocated int64 // the size if 0, nothing if negative
	undated   bool
	skip      index.Reason
}

func file(path string, size int64, days int) item {
	return item{path: path, size: size, age: time.Duration(days) * day}
}

// build writes an index of a scan that ended at end. Folders in between are added.
func build(t testing.TB, end time.Time, roots []string, items ...item) string {
	t.Helper()
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	var folder func(path string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			d := index.Dir{Name: path}
			if !slices.Contains(roots, path) {
				if path == "/" {
					t.Fatal("an item is not below a root")
				}
				d.Parent, d.Name = folder(filepath.Dir(path)), filepath.Base(path)
			}
			d.ID = int64(len(ids) + 1)
			ids[path] = d.ID
			if err := w.AddDir(d); err != nil {
				t.Fatal(err)
			}
		}
		return ids[path]
	}
	for _, root := range roots {
		folder(root)
	}
	for _, i := range items {
		if i.skip != "" {
			err = w.AddSkip(folder(i.path), i.skip)
		} else {
			f := index.File{Dir: folder(filepath.Dir(i.path)), Name: filepath.Base(i.path), Size: i.size, Allocated: max(0, cmp.Or(i.allocated, i.size)),
				Mtime: now.Add(-i.age).Unix(), Ino: i.ino}
			if i.undated {
				f.Mtime = 0
			}
			err = w.AddFile(f)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	s := index.Scan{Source: "walk", Roots: roots}
	if !end.IsZero() {
		s.FinishedAt = end.Unix()
	}
	res, err := w.Finish(s)
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func classified(t testing.TB, path string, rules config.Rules) {
	t.Helper()
	if _, err := classify.Run(t.Context(), classify.Request{Path: path, Home: home, Rules: rules, Now: now}, nil); err != nil {
		t.Fatal(err)
	}
}

func open(t testing.TB, path string, lastUsed LastUsed) *Report {
	t.Helper()
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, LastUsed: lastUsed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// of builds, classifies and opens an index of the whole disk.
func of(t testing.TB, items ...item) *Report {
	t.Helper()
	path := build(t, now, []string{"/"}, items...)
	classified(t, path, rules)
	return open(t, path, nil)
}

func page(t testing.TB, r *Report, s Section) []Row {
	t.Helper()
	rows, err := r.Page(t.Context(), s, 0, index.MaxPage)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// lines shows rows as "path size", in the order of the report.
func lines(rows []Row) (found []string) {
	for _, row := range rows {
		found = append(found, fmt.Sprintf("%s %d", row.Path, row.Allocated))
	}
	return found
}

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func TestOpen_BuildOutputByProject(t *testing.T) {
	r := of(t,
		file("/old/package.json", 1, 100), file("/old/node_modules/x", 10, 1), file("/old/lib/__pycache__/x", 5, 1),
		file("/older/go.mod", 1, 200), file("/older/node_modules/x", 20, 1),
		file("/active/.git/HEAD", 1, 300), file("/active/a/package.json", 1, 300), file("/active/a/dist/x", 100, 300), file("/active/b/main.go", 1, 3),
		file("/half/go.mod", 1, 300), file("/half/node_modules/x", 7, 300), item{path: "/half/src", skip: index.Unreadable},
		item{path: "/undated/go.mod", undated: true}, file("/undated/node_modules/x", 3, 300),
		file("/nobody/node_modules/x", 2, 300), file("/nobody/else/node_modules/x", 4, 300),
		file("/idle/go.mod", 1, 300), // has no build output
	)
	stale := page(t, r, Stale)
	same(t, "stale", lines(stale), "/older 20", "/old 15")
	if row := stale[1]; row.IdleDays != 100 || !row.Newest.Equal(now.Add(-100*day)) || row.Unknown != "" || row.Category != index.BuildOutput ||
		row.Scan != r.path || !slices.Equal(row.Rules, []string{"__pycache__", "node_modules"}) || row.Explanation == "" {
		t.Errorf("row = %+v", row)
	}
	same(t, "unclear", lines(page(t, r, Unclear)), "/half 7", "/nobody/else/node_modules 4", "/undated 3", "/nobody/node_modules 2")
	if got, want := r.Total(Active, 0), (Total{1, 100, 0}); got != want {
		t.Errorf("active = %v, want %v", got, want)
	}
	if got, want := r.Reasons(), map[index.Unknown]Total{index.Incomplete: {1, 7, 0}, index.Undated: {1, 3, 0}, NoOwner: {2, 6, 0}}; !maps.Equal(got, want) {
		t.Errorf("reasons = %v, want %v", got, want)
	}
	if got, want := r.Total(Stale, 1), (Total{1, 15, 0}); got != want {
		t.Errorf("rest = %v, want %v", got, want)
	}
}

func TestOpen_StaleOnlyAfterTheThreshold(t *testing.T) {
	r := of(t, file("/exact/go.mod", 1, 90), file("/exact/node_modules/x", 1, 1),
		item{path: "/over/go.mod", age: 90*day + time.Second}, file("/over/node_modules/x", 1, 1))
	same(t, "stale", lines(page(t, r, Stale)), "/over 1")
}

func TestOpen_MissingBuildOutputMakesTheSizeAMinimum(t *testing.T) {
	r := of(t, file("/a/go.mod", 1, 100), file("/a/node_modules/x", 1, 1), item{path: "/a/node_modules/y", skip: index.Unreadable})
	rows := page(t, r, Stale)
	if len(rows) != 1 || !rows[0].Incomplete || !strings.Contains(rows[0].Explanation, "minimum") {
		t.Errorf("rows = %+v", rows)
	}
}

func TestTotal_HardLinksCountOnce(t *testing.T) {
	link := func(path string, size int64, ino uint64) item {
		return item{path: path, size: size, age: 1 * day, ino: ino}
	}
	r := of(t,
		// Inode 1 is twice in one folder, in two folders of a project, in two projects and in a cache.
		file("/a/go.mod", 1, 100), link("/a/node_modules/x", 1000, 1), link("/a/node_modules/deep/er/x", 1000, 1), link("/a/b/node_modules/x", 1000, 1),
		file("/a/node_modules/own", 20, 1),
		file("/b/go.mod", 1, 100), link("/b/node_modules/x", 1000, 1), link("/b/node_modules/y", 300, 2),
		item{path: "/b/src/y", size: 300, age: 100 * day, ino: 2},
		link(home+"/.npm/x", 1000, 1),
		file("/c/go.mod", 1, 1), link("/c/node_modules/x", 1000, 1),
		link("/d/node_modules/x", 1000, 1),
		link("/e/node_modules/y", 300, 2), link("/f/node_modules/y", 300, 2),
	)
	same(t, "stale", lines(page(t, r, Stale)), "/b 1300", "/a 1020")
	for s, want := range map[Section]Total{Stale: {2, 1320, 0}, Active: {1, 1000, 0}, Unclear: {3, 1300, 0}, Caches: {1, 1000, 0}} {
		if got := r.Total(s, 0); got != want {
			t.Errorf("section %d = %v, want %v", s, got, want)
		}
	}
	if got, want := r.Total(Stale, 1), (Total{1, 1020, 0}); got != want {
		t.Errorf("rest = %v, want %v", got, want)
	}
}

func TestOpen_UnusedUserData(t *testing.T) {
	docs := home + "/Documents"
	for name, tc := range map[string]struct {
		items     []item
		want      []string
		undecided int
	}{
		"whole folder": {items: []item{file(docs+"/a/x", gib, 400), file(docs+"/b/x", gib, 500), file(home+"/new", 1, 1)},
			want: []string{docs + " 2147483648"}},
		"new file next to an old folder": {items: []item{file(docs+"/new", 1, 1), file(docs+"/a/b/x", gib, 400), file(docs+"/a/c/x", gib, 400)},
			want: []string{docs + "/a 2147483648"}},
		"new file far down": {items: []item{file(docs+"/a/b/new", 1, 1), file(docs+"/a/b/old/x", gib, 400), file(docs+"/a/x", gib, 400), file(docs+"/c/x", 2*gib, 400)},
			want: []string{docs + "/c 2147483648", docs + "/a/b/old 1073741824"}},
		"a byte too small": {items: []item{file(docs+"/x", gib-1, 400), file(home+"/new", 1, 1)}},
		"exactly the age":  {items: []item{file(docs+"/x", gib, 365)}},
		"a second older":   {items: []item{{path: docs + "/x", size: gib, age: 365*day + time.Second}, file(home+"/new", 1, 1)}, want: []string{docs + " 1073741824"}},
		"missing contents": {items: []item{file(docs+"/a/x", gib, 400), {path: docs + "/a/y", skip: index.Unreadable}, file(docs+"/b/x", gib, 400)},
			want: []string{docs + "/b 1073741824"}, undecided: 1},
		"missing contents with a new file": {items: []item{file(docs+"/a/x", gib, 400), {path: docs + "/a/y", skip: index.Unreadable}, file(docs+"/a/new", 1, 1)}},
		"missing time": {items: []item{file(docs+"/a/x", gib, 400), {path: docs + "/a/y", undated: true}, file(docs+"/a/b/x", gib, 400)},
			want: []string{docs + "/a/b 1073741824"}, undecided: 1},
		"no times":    {items: []item{{path: docs + "/x", size: gib, undated: true}}, undecided: 1},
		"future time": {items: []item{file(docs+"/x", gib, 400), file(docs+"/y", 1, -2)}, undecided: 1},
		"files next to a project": {items: []item{file(docs+"/x", gib, 400), file(docs+"/a/go.mod", gib, 400), file(docs+"/b/new", 1, 1)},
			want: []string{docs + " 1073741824"}},
		"files next to a project, one new":      {items: []item{file(docs+"/x", gib, 400), file(docs+"/y", 1, 1), file(docs+"/a/go.mod", gib, 400)}},
		"files next to a project, one undated":  {items: []item{file(docs+"/x", gib, 400), {path: docs + "/y", undated: true}, file(docs+"/a/go.mod", gib, 400)}, undecided: 1},
		"files next to a project, some missing": {items: []item{file(docs+"/x", gib, 400), {path: docs, skip: index.Unreadable}, file(docs+"/a/go.mod", 1, 400)}, undecided: 1},
		"not user data": {items: []item{file(home+"/p/go.mod", 1, 400), file(home+"/p/data/x", gib, 400), file(home+"/p/node_modules/x", gib, 400),
			file(home+"/.go/pkg/mod/x", gib, 400), file(home+"/.bun/install/cache/x", gib, 400), file(home+"/.nuget/packages/x", gib, 400), file(home+"/.gradle/caches/x", gib, 400),
			file(home+"/.cache/uv/x", gib, 400), file(home+"/.cache/pypoetry/virtualenvs/x", gib, 400), file(home+"/.cache/pypoetry/cache/x", gib, 400),
			file(home+"/.npm/x", gib, 400), file(home+"/Library/Application Support/x", gib, 400), file(home+"/Library/Mail/x", gib, 400), file("/other/x", gib, 400)}},
	} {
		t.Run(name, func(t *testing.T) {
			r := of(t, tc.items...)
			rows := page(t, r, Unused)
			same(t, "unused", lines(rows), tc.want...)
			if r.Undecided != tc.undecided {
				t.Errorf("undecided = %d, want %d", r.Undecided, tc.undecided)
			}
			for _, row := range rows {
				if row.Unknown == "" || !strings.Contains(row.Explanation, "Last use unknown") {
					t.Errorf("the last use counts as known: %+v", row)
				}
				if row.FilesOnly != strings.HasPrefix(name, "files next") {
					t.Errorf("FilesOnly = %v", row.FilesOnly)
				}
				if row.FilesOnly && row.LastUse.Files != 1 {
					t.Errorf("%d large files, but only one is directly in the folder", row.LastUse.Files)
				}
			}
		})
	}
}

func TestOpen_UnitsQualifyAsAWholeOrNotAtAll(t *testing.T) {
	docs := home + "/Documents"
	active := func(dir string, more ...item) []item {
		return append(more, file(docs+"/new", 1, 1), file(dir+"/new", 1, 1), file(dir+"/sub/x", gib, 400))
	}
	idle := func(dir string, more ...item) []item {
		return append(more, file(docs+"/new", 1, 1), file(dir+"/a", 1, 400), file(dir+"/sub/x", gib, 400))
	}
	for name, tc := range map[string]struct {
		roots []string // "/" if empty
		items []item
		want  []string
	}{
		"plain folder":                {items: active(docs + "/plain"), want: []string{docs + "/plain/sub 1073741824"}},
		"extension with a digit":      {items: active(docs + "/trip.2019"), want: []string{docs + "/trip.2019/sub 1073741824"}},
		"dot-folder":                  {items: active(docs + "/.notes"), want: []string{docs + "/.notes/sub 1073741824"}},
		"space after the dot":         {items: active(docs + "/Dr. Who"), want: []string{docs + "/Dr. Who/sub 1073741824"}},
		"active library":              {items: active(docs + "/Photos.photoslibrary")},
		"deep in an active library":   {items: append(active(docs+"/P.photoslibrary"), file(docs+"/P.photoslibrary/a/b/c/x", 2*gib, 500))},
		"idle library":                {items: idle(docs + "/Photos.photoslibrary"), want: []string{docs + "/Photos.photoslibrary 1073741825"}},
		"active repository":           {items: active(docs+"/r", file(docs+"/r/.git/objects/x", gib, 400))},
		"idle repository":             {items: idle(docs+"/r", file(docs+"/r/.git/objects/x", gib, 400)), want: []string{docs + "/r 2147483649"}},
		"active, .git is a file":      {items: active(docs+"/r", file(docs+"/r/.git", 1, 400))},
		"idle, .git is a file":        {items: idle(docs+"/r", file(docs+"/r/.git", 1, 400)), want: []string{docs + "/r 1073741826"}},
		"active bare repository":      {items: active(docs + "/r.git")},
		"a .git could be missing":     {items: active(docs+"/r", item{path: docs + "/r", skip: index.Unreadable})},
		"active, with build output":   {items: active(docs+"/r", file(docs+"/r/.git/x", 1, 400), file(docs+"/r/node_modules/x", 1, 400))},
		"idle files in a mixed unit":  {items: []item{file(docs+"/r/.git/x", 1, 1), file(docs+"/r/x", gib, 400), file(docs+"/r/node_modules/x", 1, 400)}},
		"repository in the home":      {items: active(docs+"/plain", file(home+"/.git/x", 2*gib, 400)), want: []string{docs + "/plain/sub 1073741824"}},
		"scan of a part of a library": {roots: []string{docs + "/P.photoslibrary/a"}, items: []item{file(docs+"/P.photoslibrary/a/x", gib, 400)}},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.roots == nil {
				tc.roots = []string{"/"}
			}
			path := build(t, now, tc.roots, tc.items...)
			classified(t, path, rules)
			same(t, "unused", lines(page(t, open(t, path, nil), Unused)), tc.want...)
		})
	}
}

func TestOpen_HomeIsNoUnit(t *testing.T) {
	const home = "/my.disk/jo.doe"
	path := build(t, now, []string{"/"}, file(home+"/new", 1, 1), file(home+"/.git/x", 2*gib, 400), file(home+"/old/x", gib, 400))
	if _, err := classify.Run(t.Context(), classify.Request{Path: path, Home: home, Rules: rules, Now: now}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	same(t, "unused", lines(page(t, r, Unused)), home+"/old 1073741824")
}

func TestOpen_AgesNeedTheEndOfTheScanAndWhatIsMissing(t *testing.T) {
	items := []item{file(home+"/x", 2*gib, 400), file("/a/go.mod", 1, 400), file("/a/node_modules/x", 1, 1), file(home+"/.npm/x", 1, 400)}
	unfinished, old := build(t, time.Time{}, []string{"/"}, items...), build(t, now, []string{"/"}, items...)
	db, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`DROP TABLE skipped; ALTER TABLE scans DROP COLUMN exclude; ALTER TABLE scans DROP COLUMN one_filesystem;
		ALTER TABLE scans DROP COLUMN allocated; PRAGMA user_version=1`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"no end": unfinished, "version 1": old} {
		classified(t, path, rules)
		r := open(t, path, nil)
		if stale, unused := r.Total(Stale, 0), r.Total(Unused, 0); stale.Rows != 0 || unused.Rows != 0 || r.Undecided != 1 {
			t.Errorf("%s: stale %v, unused %v, %d undecided", name, stale, unused, r.Undecided)
		}
		if _, ok := r.Reasons()[index.NotRecorded]; !ok {
			t.Errorf("%s: reasons = %v", name, r.Reasons())
		}
		if row := page(t, r, Caches)[0]; row.Unknown != index.NotRecorded || !row.Newest.IsZero() {
			t.Errorf("%s: cache = %+v", name, row)
		}
	}
}

func TestOpen_CachesAndReview(t *testing.T) {
	library := home + "/Library"
	r := of(t,
		file(home+"/.npm/x", 6, 500), file(home+"/go/pkg/mod/x", 5, 500), file(library+"/Caches/go-build/x", 4, 500),
		file(library+"/pnpm/store/x", 3, 500), file(home+"/.cargo/registry/x", 2, 500), file(library+"/Caches/app/x", 1, 500),
		file(home+"/.cache/uv/x", 12, 500), file(home+"/.bun/install/cache/x", 11, 500), file(home+"/.nuget/packages/x", 10, 500), file(home+"/.gradle/caches/x", 9, 500),
		file(library+"/Caches/pypoetry/virtualenvs/venv/pyvenv.cfg", 8, 500), file(library+"/Caches/pypoetry/virtualenvs/venv/node_modules/x", 20, 500), file(library+"/Caches/pypoetry/cache/x", 7, 500),
		file(library+"/Application Support/app/x", 9*gib, 900), file(library+"/Application Support/app/node_modules/x", gib, 900))
	want := map[string]struct {
		inUse   bool
		command string
	}{
		"npm": {false, "npm cache clean --force"}, "go-mod": {true, "go clean -modcache"}, "go-build": {true, "go clean -cache"},
		"pnpm": {true, "pnpm store prune"}, "cargo": {true, ""}, "other": {false, ""},
		"uv": {true, "uv cache prune"}, "bun": {false, "bun pm cache rm"}, "nuget": {true, "dotnet nuget locals global-packages --clear"},
		"gradle": {true, ""}, "poetry-envs": {false, ""},
	}
	rows := page(t, r, Caches)
	if len(rows) != len(want)+1 || !slices.IsSortedFunc(rows, func(a, b Row) int { return int(b.Allocated - a.Allocated) }) { // two are "other"
		t.Errorf("caches = %q", lines(rows))
	}
	for _, row := range rows {
		if w := want[row.Rules[0]]; row.InUse != w.inUse || row.Command != w.command ||
			strings.Contains(row.Explanation, "In use, don't clear wholesale") != w.inUse {
			t.Errorf("%s: %+v", row.Path, row)
		}
	}
	if total := r.Total(Caches, 0); total.Allocated != 98 {
		t.Errorf("total = %v", total)
	}
	for rule, want := range map[string]string{"npm": "not _npx or _logs", "go-build": "all but the fuzz cache", "go-mod": "clears all of it",
		"uv": "only unused entries and cached environments", "bun": "clears all of it", "nuget": "clears all of it", "gradle": "No cleanup command",
		"poetry-envs": "not downloads. A project may still use them"} {
		if i := slices.IndexFunc(rows, func(r Row) bool { return r.Rules[0] == rule }); !strings.Contains(rows[i].Explanation, want) {
			t.Errorf("%s: %q", rule, rows[i].Explanation)
		}
	}
	review := page(t, r, Review)
	same(t, "review", lines(review), fmt.Sprintf("%s/Application Support %d", library, 10*gib))
	if review[0].Command != "" || !strings.Contains(review[0].Explanation, "by hand") {
		t.Errorf("review = %+v", review[0])
	}
	for _, s := range []Section{Stale, Active, Unclear, Unused} {
		if total := r.Total(s, 0); total.Rows != 0 {
			t.Errorf("section %d also has %v", s, total)
		}
	}
}

func TestOpen_StoredRulesAndTimeApply(t *testing.T) {
	path := build(t, now, []string{"/"}, file("/a/go.mod", 1, 20), file("/a/node_modules/x", 1, 1), file(home+"/x", 5, 40))
	stored := config.Rules{StaleDays: 10, NASAfterDays: 30, MinUnusedSize: 5}
	classified(t, path, stored)
	r := open(t, path, nil)
	if !r.RulesChanged || r.Rules != stored || !r.AsOf.Equal(now) {
		t.Errorf("report = %+v", r.Classification)
	}
	if stale := page(t, r, Stale); len(stale) != 1 || stale[0].IdleDays != 20 {
		t.Errorf("stale = %+v", stale)
	}
	same(t, "unused", lines(page(t, r, Unused)), home+" 5")
	classified(t, path, rules)
	if again := open(t, path, nil); again.RulesChanged || again.Total(Stale, 0).Rows != 0 {
		t.Error("the new rules don't apply")
	}
	// The open report still reads the index it started with.
	same(t, "after another classification", lines(page(t, r, Stale)), "/a 1")
	if rows := page(t, r, Unused); len(rows) != 1 || rows[0].Path != home {
		t.Errorf("unused = %+v", rows)
	}
}

func TestOpen_ScanBelowHome(t *testing.T) {
	for root, want := range map[string]bool{"/": false, "/homes": false, home: false, home + "/Documents": true, home + "/.config": true,
		"/homes/me2": false, "/srv": false, home + "/Library/Mail": false} {
		path := build(t, now, []string{root}, file(filepath.Join(root, "x"), 1, 1))
		classified(t, path, rules)
		if r := open(t, path, nil); r.BelowHome != want {
			t.Errorf("%s: %v, want %v", root, r.BelowHome, want)
		}
	}
}

func TestOpen_Unclassified(t *testing.T) {
	path := build(t, now, []string{"/"}, file("/x", 1, 1))
	if _, err := Open(t.Context(), Request{Path: path, Home: home}); !errors.Is(err, index.ErrUnclassified) {
		t.Errorf("err = %v", err)
	}
}

func TestOpen_FilesInThePoetryCache(t *testing.T) {
	poetry := home + "/.cache/pypoetry"
	r := of(t, file(poetry+"/artifacts/x", 2*gib, 500), file(poetry+"/virtualenvs/x", 3*gib, 500), file(poetry+"/x", gib, 500), file(poetry+"/y", 5, 500))
	rows := page(t, r, Caches)
	same(t, "caches", lines(rows), fmt.Sprintf("%s/virtualenvs %d", poetry, 3*gib), fmt.Sprintf("%s/artifacts %d", poetry, 2*gib), fmt.Sprintf("%s %d", poetry, gib+5))
	for _, row := range rows {
		if row.FilesOnly != (row.Path == poetry) {
			t.Errorf("%+v", row)
		}
	}
	if total := r.Total(Caches, 0); total.Allocated != 6*gib+5 {
		t.Errorf("total = %v", total)
	}
	if total := r.Total(Unused, 0); total.Rows != 0 {
		t.Errorf("unused = %v", total)
	}
}

func TestPage_NoOverlapAndNoWrites(t *testing.T) {
	var items []item
	for i := range 7 {
		items = append(items, file(fmt.Sprintf("/p%d/go.mod", i), 1, 100), file(fmt.Sprintf("/p%d/node_modules/x", i), int64(i/2), 1),
			file(fmt.Sprintf("%s/u%d/x", home, i), gib, 400))
	}
	path := build(t, now, []string{"/"}, append(items, file(home+"/new", 1, 1))...)
	classified(t, path, rules)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r := open(t, path, nil)
	for _, s := range []Section{Stale, Unused} {
		var found []string
		for offset := 0; offset < 9; offset += 3 {
			rows, err := r.Page(t.Context(), s, offset, 3)
			if err != nil {
				t.Fatal(err)
			}
			found = append(found, lines(rows)...)
		}
		if all := lines(page(t, r, s)); len(all) != 7 || !slices.Equal(found, all) {
			t.Errorf("section %d: pages have %q, want %q", s, found, all)
		}
	}
	for _, bad := range [][3]int{{-1, 0, 1}, {int(sections), 0, 1}, {0, -1, 1}, {0, 0, 0}, {0, 0, index.MaxPage + 1}} {
		if _, err := r.Page(t.Context(), Section(bad[0]), bad[1], bad[2]); err == nil {
			t.Errorf("page %v was accepted", bad)
		}
	}
	if err := r.Close(); err != nil {
		t.Error(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("the index changed: %v", err)
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 2 {
		t.Errorf("files = %v, %v", files, err)
	}
}

const caveat = "Clones, snapshots and later changes can make that less."

// estimate returns what Text says above the rows of a section about freeing space.
func estimate(t *testing.T, r *Report, s Section) (found []string) {
	t.Helper()
	page(t, r, s)
	return estimated(t, r, s)
}

// estimated is estimate without reading the rows first.
func estimated(t *testing.T, r *Report, s Section) (found []string) {
	t.Helper()
	if err := r.Estimate(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	_, above, _ := r.Text(s)
	for _, line := range above {
		if strings.HasPrefix(line, "Removing") || strings.HasPrefix(line, "Unsure") || line == caveat {
			found = append(found, line)
		}
	}
	return found
}

func TestEstimate_StaleCountsOnlyBuildFolders(t *testing.T) {
	link := func(path string) item { return item{path: path, size: gib, age: 100 * day, ino: 1} }
	r := of(t,
		file("/a/go.mod", 1, 100), file("/a/src/x", 50*gib, 100), link("/a/src/y"),
		file("/a/node_modules/x", 3*gib, 1), link("/a/node_modules/y"), file("/a/b/node_modules/x", gib, 1),
		file("/active/go.mod", 1, 1), file("/active/node_modules/x", gib, 1), file("/nobody/node_modules/x", gib, 1),
		file(home+"/Library/Application Support/x", gib, 1))
	same(t, "stale", estimate(t, r, Stale), "Removing all of it would free about 4.0 GiB. 1.0 GiB stays in use through hard links elsewhere.",
		"Unsure: the scan doesn't say how many hard links each file has.", caveat)
	for _, s := range []Section{Active, Unclear, Caches, Unused, Review, LargeFiles} {
		same(t, fmt.Sprintf("section %d", s), estimate(t, r, s))
	}
}

func TestEstimate_SaysWhyItIsUnsure(t *testing.T) {
	r := of(t, file("/a/go.mod", 1, 100), file("/a/node_modules/x", gib, 1), item{path: "/a/node_modules/y", skip: index.Unreadable})
	same(t, "stale", estimate(t, r, Stale), "Removing all of it would free about 1.0 GiB.", "Unsure: some contents are missing from the scan.", caveat)
}

func TestEstimate_FilesOnly(t *testing.T) {
	docs := home + "/Documents"
	r := of(t, file(docs+"/x", gib, 400), file(docs+"/a/go.mod", 5*gib, 400), file(docs+"/b/new", 1, 1))
	same(t, "unused", estimate(t, r, Unused), "Removing all of it would free about 1.0 GiB.", caveat)
}

func TestEstimate_NotForLargeFiles(t *testing.T) {
	r := filesOf(t, FileSearch{}, file(home+"/Downloads/x", gib, 400), file(home+"/Downloads/new", 1, 1))
	if rows := page(t, r, LargeFiles); len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if found := estimated(t, r, LargeFiles); len(found) != 0 || r.frees[LargeFiles] != nil {
		t.Errorf("large files = %q, %+v", found, r.frees[LargeFiles])
	}
}

func TestEstimate_IncludesRowsAfterThePage(t *testing.T) {
	r := of(t, file(home+"/a/x", 3*gib, 400), file(home+"/b/x", 2*gib, 400), file(home+"/new", 1, 1))
	if rows, err := r.Page(t.Context(), Unused, 0, 1); err != nil || len(rows) != 1 {
		t.Fatalf("Page = %+v, %v", rows, err)
	}
	same(t, "unused", estimated(t, r, Unused), "Removing all of it would free about 5.0 GiB.", caveat)
}

func TestEstimate_ReturnsErrors(t *testing.T) {
	r := of(t, file("/a/go.mod", 1, 100), file("/a/node_modules/x", gib, 1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Estimate(ctx, Stale); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Estimate(t.Context(), Stale); err == nil {
		t.Error("no error from a closed index")
	}
	if _, above, _ := r.Text(Stale); len(above) != 0 {
		t.Errorf("Text says %q without an estimate", above)
	}
}

func TestMemory_LimitStopsAReport(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	path := build(t, now, []string{"/"}, file("/old/go.mod", 1, 100), file("/old/node_modules/x", 10, 100))
	classified(t, path, rules)
	req := Request{Path: path, Home: home, Rules: rules}
	if _, err := Open(memlimit.With(t.Context(), 1), req); !errors.Is(err, memlimit.ErrReached) {
		t.Errorf("err = %v", err)
	}
	r, err := Open(memlimit.With(t.Context(), 1<<40), req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	same(t, "stale", lines(page(t, r, Stale)), "/old 10")
	if _, err := r.Page(memlimit.With(t.Context(), 1), Stale, 0, 1); !errors.Is(err, memlimit.ErrReached) {
		t.Errorf("a page: %v", err)
	}
}
