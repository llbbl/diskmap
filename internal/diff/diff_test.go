package diff

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/walk"
)

// item is a file, or a folder if the path ends in "/". skip says why its contents are missing.
type item struct {
	path string
	size int64
	ino  uint64 // of a hard link
	skip index.Reason
}

// scan is an index to build. The zero value is a complete walk of /r.
type scan struct {
	source  string
	roots   []string
	end     int64
	scope   *index.Scope
	unknown bool // the index has no scope
	shuffle bool
}

func (s scan) build(t testing.TB, items ...item) string {
	t.Helper()
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.source == "" {
		s.source = "walk"
	}
	if s.roots == nil {
		s.roots = []string{"/r"}
	}
	if s.scope == nil && !s.unknown {
		s.scope = &index.Scope{OneFilesystem: true}
	}
	if s.shuffle {
		rand.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
	}
	ids := map[string]int64{}
	var folder func(path string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			d := index.Dir{Name: path}
			if !slices.Contains(s.roots, path) {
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
	for _, root := range s.roots {
		folder(root)
	}
	for _, i := range items {
		if path, ok := strings.CutSuffix(i.path, "/"); ok {
			if id := folder(path); i.skip != "" {
				err = w.AddSkip(id, i.skip)
			}
		} else {
			err = w.AddFile(index.File{Dir: folder(filepath.Dir(i.path)), Name: filepath.Base(i.path), Size: i.size, Allocated: i.size, Ino: i.ino})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(index.Scan{Source: s.source, Roots: s.roots, FinishedAt: s.end, Scope: s.scope})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func open(t testing.TB, before, after string) *Comparison {
	t.Helper()
	c, err := Open(t.Context(), before, after)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func page(t testing.TB, c *Comparison, s Selection, offset, limit int) []Row {
	t.Helper()
	rows, err := c.Page(s, offset, limit)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// lines describes all rows. "/*" stands for the files directly in a folder.
func lines(t testing.TB, c *Comparison) (out []string) {
	t.Helper()
	for _, r := range page(t, c, All, 0, 1000) {
		line := string(r.State) + " " + r.Path
		if r.FilesOnly {
			line += "/*"
		}
		line += fmt.Sprintf(" %d>%d", r.Old, r.New)
		if r.State == Unknown {
			line += fmt.Sprintf(" [%s|%s]", r.OldMissing, r.NewMissing)
		}
		if r.Incomplete {
			line += " incomplete"
		}
		out = append(out, line)
	}
	return out
}

func check(t *testing.T, c *Comparison, want ...string) {
	t.Helper()
	if got := lines(t, c); !slices.Equal(got, want) {
		t.Errorf("rows:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func file(path string, size int64) item          { return item{path: path, size: size} }
func dir(path string) item                       { return item{path: path + "/"} }
func skipped(path string, why index.Reason) item { return item{path: path + "/", skip: why} }
func excluding(paths ...string) *index.Scope {
	return &index.Scope{Exclude: paths, OneFilesystem: true}
}
func warned(c *Comparison, w Warning) bool { return slices.Contains(c.Warnings, w) }
func sum(c *Comparison, s ...State) (delta, rows int64) {
	for _, s := range s {
		delta, rows = delta+c.State(s).Delta(), rows+int64(c.State(s).Rows)
	}
	return delta, rows
}

func sample() (before, after []item) {
	return []item{file("/r/a/x", 5), file("/r/a/deep/y", 10), file("/r/same/z", 3), file("/r/gone/1", 20), file("/r/gone/sub/2", 30), dir("/r/none")},
		[]item{file("/r/a/x", 6), file("/r/a/w", 1), file("/r/a/deep/y", 17), file("/r/same/z", 3), file("/r/new/p/q/3", 40), file("/r/new/4", 2)}
}

func TestOpen_RowsDoNotOverlap(t *testing.T) {
	before, after := sample()
	c := open(t, scan{end: 1}.build(t, before...), scan{end: 2}.build(t, after...))
	check(t, c, "removed /r/gone 50>0", "added /r/new 0>42", "changed /r/a/deep/* 10>17", "changed /r/a/* 5>7", "removed /r/none 0>0")
	if want := []Root{{"/r", 68, 69}}; !slices.Equal(c.Roots, want) || len(c.Warnings) != 0 {
		t.Errorf("roots %v, want %v; warnings %v", c.Roots, want, c.Warnings)
	}
	if delta, rows := sum(c, Added, Removed, Changed, Unknown); delta != 1 || rows != 5 {
		t.Errorf("the states add up to %d in %d rows", delta, rows)
	}
	for s, want := range map[Selection]Total{Growth: {3, 15, 66}, Shrinkage: {1, 50, 0}, Empty: {1, 0, 0}, Unresolved: {}, All: {5, 65, 66}} {
		if got := c.Total(s, 0); got != want {
			t.Errorf("selection %d = %+v, want %+v", s, got, want)
		}
	}
}

func TestOpen_IDsDoNotMatter(t *testing.T) {
	before, after := sample()
	want := lines(t, open(t, scan{}.build(t, before...), scan{}.build(t, after...)))
	for range 5 {
		check(t, open(t, scan{shuffle: true}.build(t, before...), scan{shuffle: true}.build(t, after...)), want...)
	}
}

func TestOpen_SwappedSidesReverse(t *testing.T) {
	before, after := sample()
	before = append(before, skipped("/r/lost", index.Unreadable), file("/r/part/a", 1), skipped("/r/part", index.Unreadable), file("/r/part/both/a", 1))
	after = append(after, file("/r/lost/a", 9), file("/r/part/a", 3), file("/r/part/both/a", 1), file("/r/part/c/d", 4), skipped("/r/newer/x", index.Excluded))
	a, b := scan{end: 1}.build(t, before...), scan{end: 2, scope: excluding("/r/newer/x")}.build(t, after...)
	c, back := open(t, a, b), open(t, b, a)
	rows, reversed := page(t, c, All, 0, 100), page(t, back, All, 0, 100)
	if len(rows) != 9 || len(reversed) != len(rows) {
		t.Fatalf("%d and %d rows, want 9", len(rows), len(reversed))
	}
	for i, r := range reversed {
		if r.swapped(); r != rows[i] {
			t.Errorf("row %d is %+v, want %+v", i, r, rows[i])
		}
	}
	if c.Total(Growth, 0).Delta() != -back.Total(Shrinkage, 0).Delta() || c.Roots[0].Delta() != -back.Roots[0].Delta() {
		t.Error("the totals are not reversed")
	}
	if warned(c, Reversed) || !warned(back, Reversed) || !warned(c, ExcludesChanged) || !warned(back, ExcludesChanged) {
		t.Errorf("warnings %v and %v", c.Warnings, back.Warnings)
	}
	if !equal(c.Swapped(), back) || !equal(back.Swapped(), c) {
		t.Errorf("Swapped differs from comparing again:\n%+v\n%+v", c.Swapped(), back)
	}
}

func TestOpen_OnlyLooksAreCompared(t *testing.T) {
	for name, tc := range map[string]struct {
		old, new       scan
		before, after  []item
		want           []string
		warning        Warning
		withoutWarning bool
	}{
		"unreadable folder": {
			before: []item{file("/r/a/x", 5), file("/r/a/b/y", 5)}, after: []item{skipped("/r/a", index.Unreadable)},
			want: []string{"unknown /r/a 10>0 [|unreadable]"},
		},
		"partly read folder": {
			before: []item{file("/r/a/x", 5), file("/r/a/b/y", 5), file("/r/a/c/y", 2)},
			after:  []item{skipped("/r/a", index.Unreadable), file("/r/a/c/y", 3), file("/r/a/new/y", 7)},
			want:   []string{"added /r/a/new 0>7", "unknown /r/a/* 5>0 [|unreadable]", "unknown /r/a/b 5>0 [|unreadable]", "changed /r/a/c/* 2>3"},
		},
		"unreadable on both sides": {
			before: []item{skipped("/r/a", index.Vanished)}, after: []item{skipped("/r/a", index.Unreadable)},
			want: []string{"unknown /r/a 0>0 [vanished|unreadable]"},
		},
		"incomplete below a removed folder": {
			before: []item{file("/r/a/x", 5), skipped("/r/a/b", index.Unreadable)},
			want:   []string{"removed /r/a 5>0 incomplete"},
		},
		"other filesystem, then unmounted": {
			before: []item{skipped("/r/m", index.OtherFilesystem)}, after: []item{file("/r/m/x", 1)},
			want: []string{"unknown /r/m 0>1 [other-filesystem|]"},
		},
		"newly excluded folder": {
			new:    scan{scope: excluding("/r/a")},
			before: []item{file("/r/a/x", 5), file("/r/x", 1)}, after: []item{skipped("/r/a", index.Excluded), file("/r/x", 2)},
			want: []string{"unknown /r/a 5>0 [|excluded]", "changed /r/* 1>2"}, warning: ExcludesChanged,
		},
		"excluded path without a row": {
			new:    scan{scope: excluding("/r/A")},
			before: []item{file("/r/a/x", 5)},
			want:   []string{"unknown /r/a 5>0 [|excluded]"}, warning: ExcludesChanged,
		},
		"newly excluded file": {
			new:    scan{scope: excluding("/r/a/big")},
			before: []item{file("/r/a/big", 50), file("/r/a/x", 1), file("/r/a/gone/x", 2), file("/r/a/b/x", 1)},
			after:  []item{file("/r/a/x", 1), skipped("/r/a", index.ExcludedFiles), file("/r/a/b/x", 4)},
			want:   []string{"unknown /r/a/* 51>1 [|excluded-files]", "changed /r/a/b/* 1>4", "removed /r/a/gone 2>0"}, warning: ExcludesChanged,
		},
		"an excluded path that is no file": {
			new:    scan{scope: excluding("/r/a/none")},
			before: []item{file("/r/a/x", 2)}, after: []item{file("/r/a/x", 1)},
			want: []string{"changed /r/a/* 2>1"}, warning: ExcludesChanged,
		},
		"excluded by the other path of the data volume": {
			old:    scan{scope: excluding("/System/Volumes/Data/r/a/big")},
			before: []item{file("/r/a/x", 1), skipped("/r/a", index.ExcludedFiles)}, after: []item{file("/r/a/big", 50), file("/r/a/x", 1)},
			want: []string{"unknown /r/a/* 1>51 [excluded-files|]"}, warning: ExcludesChanged,
		},
		"same file excluded twice": {
			old: scan{scope: excluding("/r/a/big")}, new: scan{scope: excluding("/r/a/big")},
			before: []item{file("/r/a/x", 1), skipped("/r/a", index.ExcludedFiles)}, after: []item{file("/r/a/x", 4), skipped("/r/a", index.ExcludedFiles)},
			want: []string{"changed /r/a/* 1>4"}, warning: ExcludesChanged, withoutWarning: true,
		},
		"excluded file next to a folder that differs in case": {
			new:    scan{scope: excluding("/r/a/big")},
			before: []item{file("/r/a/big", 50), file("/r/a/x", 1), file("/r/a/Big/y", 1)},
			after:  []item{file("/r/a/x", 1), file("/r/a/Big/y", 1), skipped("/r/a", index.ExcludedFiles)},
			want:   []string{"unknown /r/a/* 51>1 [|excluded-files]"}, warning: ExcludesChanged,
		},
		"a folder became an excluded file": {
			new:    scan{scope: excluding("/r/a/data")},
			before: []item{file("/r/a/data/y", 3), file("/r/a/x", 1)}, after: []item{file("/r/a/x", 2), skipped("/r/a", index.ExcludedFiles)},
			want: []string{"unknown /r/a/data 3>0 [|excluded]", "unknown /r/a/* 1>2 [|excluded-files]"}, warning: ExcludesChanged,
		},
		"excluded folder next to a file that both excluded": {
			old: scan{scope: excluding("/r/a/big")}, new: scan{scope: excluding("/r/a/big", "/r/a/SUB")},
			before: []item{file("/r/a/x", 1), dir("/r/a/sub"), skipped("/r/a", index.ExcludedFiles)},
			after:  []item{file("/r/a/x", 2), skipped("/r/a/sub", index.Excluded), skipped("/r/a", index.ExcludedFiles)},
			want:   []string{"changed /r/a/* 1>2", "unknown /r/a/sub 0>0 [|excluded]"}, warning: ExcludesChanged,
		},
		"same file excluded twice by a second path of its folder": {
			old: scan{scope: excluding("/other/big")}, new: scan{scope: excluding("/other/big")},
			before: []item{file("/r/a/x", 1), skipped("/r/a", index.ExcludedFiles)}, after: []item{file("/r/a/x", 4), skipped("/r/a", index.ExcludedFiles)},
			want: []string{"changed /r/a/* 1>4"},
		},
		"left out by both on purpose": {
			old: scan{scope: excluding("/r/a")}, new: scan{scope: excluding("/r/a")},
			before: []item{skipped("/r/a", index.Excluded), skipped("/r/m", index.OtherFilesystem), skipped("/r/b", index.Excluded)},
			after:  []item{skipped("/r/a", index.Excluded), skipped("/r/m", index.OtherFilesystem), skipped("/r/b", index.Placeholder)},
			want:   []string{"unknown /r/b 0>0 [excluded|placeholder]"},
		},
		"protected in both, or unreadable in an earlier version": {
			before: []item{skipped("/r/a", index.Protected), skipped("/r/b", index.Unreadable), file("/r/c/x", 1), skipped("/r/c", index.Unreadable), file("/r/d/x", 1), skipped("/r/e", index.Unreadable)},
			after:  []item{skipped("/r/a", index.Protected), skipped("/r/b", index.Protected), file("/r/c/x", 1), skipped("/r/c", index.Protected), skipped("/r/d", index.Protected), skipped("/r/e", index.Unreadable)},
			want:   []string{"unknown /r/d 1>0 [|protected]", "unknown /r/e 0>0 [unreadable|unreadable]"},
		},
		"another file in an index that doesn't say what it lacks": {
			old:    scan{source: "gdu", unknown: true},
			before: []item{file("/r/d/a", 1), file("/r/e/a", 1)}, after: []item{file("/r/d/b", 100), file("/r/e/a", 7)},
			want: []string{"unknown /r/d/* 1>100 [not-recorded|]", "changed /r/e/* 1>7"}, warning: OldNotRecorded,
		},
		"a removed folder without all its files": {
			old:    scan{scope: excluding("/r/a/big")},
			before: []item{file("/r/a/x", 1), skipped("/r/a", index.ExcludedFiles)},
			want:   []string{"removed /r/a 1>0 incomplete"}, warning: ExcludesChanged,
		},
		"one scan crossed filesystems": {
			new: scan{scope: &index.Scope{}}, want: nil, warning: FilesystemsChanged,
		},
		"gdu export doesn't say what it ignored": {
			old:    scan{source: "gdu", unknown: true},
			before: []item{file("/r/a/x", 1), file("/r/b/x", 1), file("/r/gone/x", 4), file("/r/bad\uFFFD/x", 3)},
			after:  []item{file("/r/a/x", 2), file("/r/b/x", 1), file("/r/b/y", 1), file("/r/new/x", 5), file("/r/bad\xff/x", 3)},
			want: []string{"unknown /r/new 0>5 [not-recorded|]", "removed /r/gone 4>0", "unknown /r/bad\uFFFD 3>0 [unmatched|]",
				"unknown /r/bad\xff 0>3 [not-recorded|]", "changed /r/a/* 1>2", "unknown /r/b/* 1>2 [not-recorded|]"},
			warning: OldNotRecorded,
		},
		"replaced bytes in two gdu exports": {
			old: scan{source: "gdu", unknown: true}, new: scan{source: "gdu", unknown: true},
			before: []item{file("/r/a\uFFFD/x", 3)}, after: []item{file("/r/a\uFFFD/x", 4)},
			want: []string{"changed /r/a\uFFFD/* 3>4"}, warning: NewNotRecorded,
		},
		"case matters": {
			before: []item{file("/r/Photos/x", 5)}, after: []item{file("/r/photos/x", 5)},
			want: []string{"removed /r/Photos 5>0", "added /r/photos 0>5"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := tc.old.build(t, tc.before...), tc.new.build(t, tc.after...)
			c := open(t, a, b)
			check(t, c, tc.want...)
			if tc.warning != "" && warned(c, tc.warning) == tc.withoutWarning {
				t.Errorf("warnings %v", c.Warnings)
			}
			if warned(c, HardLinks) {
				t.Error("the rows don't add up to the overall change")
			}
		})
	}
}

// Two folders can have the same name only after gdu replaced invalid bytes in both.
func TestOpen_RepeatedNamesAreNotMatched(t *testing.T) {
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(w.AddDir(index.Dir{ID: 1, Name: "/r"}), w.AddDir(index.Dir{ID: 2, Parent: 1, Name: "x"}), w.AddDir(index.Dir{ID: 3, Parent: 1, Name: "x"}),
		w.AddFile(index.File{Dir: 2, Name: "f", Allocated: 1}), w.AddFile(index.File{Dir: 3, Name: "f", Allocated: 2}))
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(index.Scan{Source: "gdu", Roots: []string{"/r"}, Scope: &index.Scope{}})
	if err != nil {
		t.Fatal(err)
	}
	check(t, open(t, res.Path, scan{}.build(t, file("/r/x/f", 1))),
		"unknown /r/x 2>0 [unmatched|]", "unknown /r/x 0>1 [|unmatched]", "unknown /r/x 1>0 [unmatched|]")
}

func TestOpen_FirstSchemaHasUnknownCoverage(t *testing.T) {
	path := scan{}.build(t, file("/r/a/x", 1))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`DROP TABLE skipped; ALTER TABLE scans DROP COLUMN exclude;
		ALTER TABLE scans DROP COLUMN one_filesystem; PRAGMA user_version=1`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	c := open(t, path, scan{}.build(t, file("/r/a/x", 1), file("/r/b/x", 2)))
	check(t, c, "unknown /r/b 0>2 [not-recorded|]")
	if !warned(c, OldNotRecorded) || warned(c, NewNotRecorded) {
		t.Errorf("warnings %v", c.Warnings)
	}
}

func TestOpen_OnlyCommonRoots(t *testing.T) {
	a := scan{roots: []string{"/Volumes/one", "/b"}}.build(t, file("/Volumes/one/p/x", 5), file("/b/p/x", 1))
	b := scan{roots: []string{"/Volumes/two", "/b"}}.build(t, file("/Volumes/two/p/x", 9), file("/b/p/x", 2))
	c := open(t, a, b)
	check(t, c, "changed /b/p/* 1>2")
	if !slices.Equal(c.OnlyOld, []string{"/Volumes/one"}) || !slices.Equal(c.OnlyNew, []string{"/Volumes/two"}) || len(c.Roots) != 1 || warned(c, OtherDrive) {
		t.Errorf("%+v", c)
	}
	if _, err := Open(t.Context(), a, scan{roots: []string{"/c"}}.build(t)); !errors.Is(err, ErrNoCommonRoot) {
		t.Errorf("err = %v", err)
	}
	if !warned(open(t, a, scan{roots: []string{"/Volumes/one"}}.build(t)), OtherDrive) {
		t.Error("no warning for a root on a drive")
	}
	whole := scan{roots: []string{"/"}, scope: &index.Scope{}}
	if c := open(t, whole.build(t, file("/Volumes/one/x", 5)), whole.build(t, file("/a/x", 5))); !warned(c, OtherDrive) {
		t.Error("no warning for drives below a root")
	} else {
		check(t, c, "removed /Volumes 5>0", "added /a 0>5")
	}
}

func TestOpen_HardLinks(t *testing.T) {
	link := func(path string) item { return item{path: path, size: 10, ino: 7} }
	old := scan{}.build(t, link("/r/a/x"), link("/r/a/y"))
	// The links in one folder count once, so nothing changed there.
	check(t, open(t, old, scan{}.build(t, link("/r/a/x"))))
	c := open(t, old, scan{}.build(t, link("/r/a/x"), link("/r/a/y"), link("/r/b/z")))
	check(t, c, "added /r/b 0>10")
	if c.Roots[0].Delta() != 0 || !warned(c, HardLinks) {
		t.Errorf("roots %v, warnings %v", c.Roots, c.Warnings)
	}
}

func TestOpen_ConflictingSizesOfHardLinks(t *testing.T) {
	links := func(dir string, ino uint64, sizes ...int64) (out []item) {
		for i, n := range sizes {
			out = append(out, item{path: fmt.Sprintf("%s/%d", dir, i), size: n, ino: ino})
		}
		return out
	}
	oldA, newA := links("/r/a", 7, 1, 10), links("/r/a", 7, 5, 5)
	oldB, newB := links("/r/b", 8, 5, 5), links("/r/b", 8, 1, 10)
	for name, tc := range map[string]struct {
		before, after []item
		delta         int64
		want          []string
	}{
		"one folder": {oldA, newA, 4, []string{"unknown /r/a/* 10>5 [conflicting|]"}},
		"two that cancel out": {slices.Concat(oldA, oldB), slices.Concat(newA, newB), 0,
			[]string{"unknown /r/a/* 10>5 [conflicting|]", "unknown /r/b/* 5>10 [|conflicting]"}},
		// The same largest size on both sides doesn't prove that nothing changed.
		"the same size": {oldA, links("/r/a", 7, 10, 10), 9, []string{"unknown /r/a/* 10>10 [conflicting|]"}},
	} {
		t.Run(name, func(t *testing.T) {
			before, after := scan{}.build(t, tc.before...), scan{}.build(t, tc.after...)
			c, back := open(t, before, after), open(t, after, before)
			check(t, c, tc.want...)
			if got := c.Roots[0].Delta(); got != tc.delta || back.Roots[0].Delta() != -tc.delta {
				t.Errorf("overall change %d, and %d the other way round", got, back.Roots[0].Delta())
			}
			if !equal(c.Swapped(), back) {
				t.Errorf("Swapped differs from comparing again:\n%+v\n%+v", c.Swapped(), back)
			}
			for _, c := range []*Comparison{c, back} {
				if n := c.Total(Unresolved, 0).Rows; n != len(tc.want) || c.Total(Growth, 0).Rows+c.Total(Shrinkage, 0).Rows != 0 {
					t.Errorf("%d unknown rows, increases %v, decreases %v", n, c.Total(Growth, 0), c.Total(Shrinkage, 0))
				}
			}
		})
	}
}

func TestPage_IsStable(t *testing.T) {
	var before, after []item
	for i := range 25 {
		before = append(before, file(fmt.Sprintf("/r/old-%02d/x", i), 5))
		after = append(after, file(fmt.Sprintf("/r/new-%02d/x", i), 5))
	}
	c := open(t, scan{shuffle: true}.build(t, before...), scan{shuffle: true}.build(t, after...))
	for s, want := range map[Selection]int{All: 50, Growth: 25, Shrinkage: 25, Empty: 0} {
		var paths []string
		for {
			rows := page(t, c, s, len(paths), 7)
			for _, r := range rows {
				paths = append(paths, r.Path)
			}
			if len(rows) < 7 {
				break
			}
		}
		if len(paths) != want || !slices.IsSorted(paths) || len(slices.Compact(paths)) != want {
			t.Errorf("selection %d: %q", s, paths)
		}
	}
	if got := c.Total(All, 48); got.Rows != 2 {
		t.Errorf("%d rows left, want 2", got.Rows)
	}
	for _, bad := range [][3]int{{-1, 0, 1}, {int(selections), 0, 1}, {0, -1, 1}, {0, 0, 0}} {
		if _, err := c.Page(Selection(bad[0]), bad[1], bad[2]); err == nil {
			t.Errorf("page %v was accepted", bad)
		}
	}
}

// This checks what the walker really records about what it left out.
func TestOpen_ScansWithAnotherExclusion(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"files/big", "files/small", "folder/x", "gone/x"} {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, make([]byte, 100_000), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	index := func(exclude ...string) string {
		res, err := walk.Scan(t.Context(), walk.Request{Roots: []string{root}, Exclude: exclude, OneFilesystem: true, DataDir: t.TempDir()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.Path
	}
	before := index()
	if err := os.RemoveAll(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	c := open(t, before, index(filepath.Join(root, "files/big"), filepath.Join(root, "folder")))
	got := map[string]State{}
	for _, r := range page(t, c, All, 0, 10) {
		got[strings.TrimPrefix(r.Path, root+"/")] = r.State
	}
	if len(got) != 3 || got["files"] != Unknown || got["folder"] != Unknown || got["gone"] != Removed {
		t.Errorf("states %v", got)
	}
}

// The IDs lead to the folder of the row in the file that was read.
func TestOpenFiles_IDsAndFiles(t *testing.T) {
	before, after := sample()
	before = append(before, skipped("/r/lost", index.Unreadable))
	after = append(after, file("/r/lost/a", 9))
	inputs := []Input{{Path: scan{shuffle: true}.build(t, before...)}, {Path: scan{shuffle: true}.build(t, after...)}}
	for range 2 {
		c, err := OpenFiles(t.Context(), inputs[0], inputs[1])
		if err != nil {
			t.Fatal(err)
		}
		inputs[0].File, inputs[1].File = c.OldFile, c.NewFile
		for _, row := range page(t, c, All, 0, 100) {
			if (row.OldDir == 0) != (row.State == Added) || (row.NewDir == 0) != (row.State == Removed) {
				t.Errorf("%+v", row)
			}
			for i, dir := range []int64{row.OldDir, row.NewDir} {
				if dir == 0 {
					continue
				}
				r, err := index.OpenFile(inputs[i].Path, inputs[i].File)
				if err != nil {
					t.Fatal(err)
				}
				if path, err := r.Path(t.Context(), dir); err != nil || path != row.Path {
					t.Errorf("folder %d of side %d is %s, want %s, err = %v", dir, i, path, row.Path, err)
				}
				_ = r.Close()
			}
		}
		inputs[0], inputs[1] = inputs[1], inputs[0]
	}
	if err := os.Rename(scan{}.build(t), inputs[1].Path); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFiles(t.Context(), inputs[0], inputs[1]); !errors.Is(err, index.ErrReplaced) || !strings.Contains(err.Error(), inputs[1].Path) {
		t.Errorf("err = %v", err)
	}
}

func TestOpen_Refuses(t *testing.T) {
	a, b := scan{}.build(t, file("/r/x", 1)), scan{}.build(t, file("/r/x", 2))
	linked := filepath.Join(filepath.Dir(a), "linked.db")
	if err := os.Link(a, linked); err != nil {
		t.Fatal(err)
	}
	for _, same := range []string{a, linked} {
		if _, err := Open(t.Context(), a, same); !errors.Is(err, ErrSame) {
			t.Errorf("err = %v", err)
		}
	}
	if _, err := Open(t.Context(), a, b+"x"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Open(ctx, a, b); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// equal leaves out when the files were last read, which reading them again changes.
func equal(a, b *Comparison) bool {
	x, y := *a, *b
	x.OldFile, x.NewFile, y.OldFile, y.NewFile = nil, nil, nil, nil
	return reflect.DeepEqual(x, y) && index.SameFile(a.OldFile, b.OldFile) && index.SameFile(a.NewFile, b.NewFile)
}

func TestMemory_LimitStopsAComparison(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	old, new := sample()
	before, after := scan{roots: []string{"/r"}}.build(t, old...), scan{roots: []string{"/r"}}.build(t, new...)
	if c, err := Open(memlimit.With(t.Context(), 1), before, after); !errors.Is(err, memlimit.ErrReached) || c != nil {
		t.Errorf("%+v, %v", c, err)
	}
	c, err := Open(memlimit.With(t.Context(), 1<<40), before, after)
	if err != nil {
		t.Fatal(err)
	}
	if !equal(c, open(t, before, after)) {
		t.Error("a generous limit changes the result")
	}

	var sides []*side
	for _, path := range []string{before, after} {
		r, err := index.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		s, err := load(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		sides = append(sides, s)
	}
	if c, err := compare(memlimit.With(t.Context(), 1), sides[0], sides[1]); !errors.Is(err, memlimit.ErrReached) || c != nil {
		t.Errorf("after the rows: %+v, %v", c, err)
	}
}
