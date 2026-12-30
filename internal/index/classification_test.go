package index

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
)

func TestClassify_FailedWriteKeepsTheEarlierResult(t *testing.T) {
	dir := t.TempDir()
	path := buildPath(t, dir, []Dir{{1, 0, "/", 1}, {2, 1, "a", 1}}, nil)
	c := Classification{EvaluatedAt: time.Unix(9, 0), AsOf: time.Unix(8, 0), Rules: config.Rules{StaleDays: 5}}
	good := []Project{{Dir: 2, Kind: "go", LastActivity: time.Unix(-7, 0)}}
	if err := openIndex(t, path).Classify(t.Context(), c, good, []Tag{{Dir: 1, Kind: UserData, Rule: "x"}}); err != nil {
		t.Fatal(err)
	}
	before, data := names(t, dir), content(t, path)
	r := openIndex(t, path)
	// The second row breaks the transaction after the old tables were dropped.
	if err := r.Classify(t.Context(), Classification{}, append(good, good...), nil); err == nil {
		t.Error("two rows for one folder were accepted")
	}
	if err := r.Classify(t.Context(), Classification{}, nil, []Tag{{Dir: 1}, {Dir: 1}}); err == nil {
		t.Error("two tags for one folder were accepted")
	}
	if after := names(t, dir); !slices.Equal(after, before) || content(t, path) != data {
		t.Errorf("data_dir has %q, want %q with the same index", after, before)
	}
	got, err := openIndex(t, path).Projects(t.Context(), 0, 10)
	good[0].Path = "/a"
	if err != nil || !slices.Equal(got, good) {
		t.Errorf("projects = %+v, %v, want %+v", got, err, good)
	}
}

func TestClassify_LeftoversOfACrashAreHarmless(t *testing.T) {
	dir := t.TempDir()
	path := buildPath(t, dir, []Dir{{1, 0, "/r", 1}}, nil)
	leftover := path + ".partial-123"
	err := errors.Join(os.Mkdir(leftover, 0o700), os.WriteFile(filepath.Join(leftover, "index.db"), []byte("half"), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if err := openIndex(t, path).Classify(t.Context(), Classification{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := Snapshots(dir); err != nil || !slices.Equal(got, []Snapshot{{path, true}}) {
		t.Errorf("Snapshots = %v, %v", got, err)
	}
	if _, err := openIndex(t, path).Classification(); err != nil {
		t.Error(err)
	}
}

func TestClassify_StaleReaderReplacesNothing(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}}, nil)
	first, second := openIndex(t, path), openIndex(t, path)
	if err := first.Classify(t.Context(), Classification{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	data := content(t, path)
	if err := second.Classify(t.Context(), Classification{}, nil, nil); !errors.Is(err, ErrReplaced) {
		t.Errorf("err = %v", err)
	}
	if content(t, path) != data {
		t.Error("the newer result was replaced")
	}
}

func TestReader_StaysOnItsFile(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}}, []File{{Dir: 1, Name: "f"}})
	store := func(kind string) {
		t.Helper()
		if err := openIndex(t, path).Classify(t.Context(), Classification{}, []Project{{Dir: 1, Kind: kind}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	store("old")
	r := openIndex(t, path)
	store("new")
	check := func() {
		if page, err := r.Projects(t.Context(), 0, 1); err != nil || len(page) != 1 || page[0].Kind != "old" {
			t.Errorf("projects = %+v, %v", page, err)
		}
	}
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			for range 20 {
				check()
			}
		})
	}
	readers.Wait()

	// The driver wants to replace a connection after it interrupted a query.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	var n int64
	err := r.db.QueryRowContext(ctx, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c").Scan(&n)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	check()
}

func TestClassify_KeepsTheGroup(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}}, nil)
	group := func() int {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return int(st.Sys().(*syscall.Stat_t).Gid)
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	usual := group()
	i := slices.IndexFunc(groups, func(g int) bool { return g != usual && os.Chown(path, -1, g) == nil })
	if i < 0 {
		t.Skip("the user has only one group")
	}
	if err := openIndex(t, path).Classify(t.Context(), Classification{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := group(); got != groups[i] {
		t.Errorf("group = %d, want %d", got, groups[i])
	}
}

// onCheck calls do the first time someone asks whether the context is done.
type onCheck struct {
	context.Context
	do func()
}

func (c *onCheck) Err() error {
	if do := c.do; do != nil {
		c.do = nil
		do()
	}
	return c.Context.Err()
}

func TestClassify_NeverCopiesAnotherIndex(t *testing.T) {
	for name, temporary := range map[string]bool{"for a moment": true, "for good": false} {
		t.Run(name, func(t *testing.T) {
			dir, otherDir := t.TempDir(), t.TempDir()
			path := buildPath(t, dir, []Dir{{1, 0, "/original", 1}, {2, 1, "a", 1}}, nil)
			other := buildPath(t, otherDir, []Dir{{1, 0, "/substitute", 1}, {2, 1, "b", 1}}, nil)
			data, otherData, link := content(t, path), content(t, other), content(t, filepath.Join(dir, current))
			r, aside := openIndex(t, path), path+".aside"
			rename := func(from, to string) {
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			rename(path, aside)
			rename(other, path)
			restore := func() { rename(path, other); rename(aside, path) }
			ctx := &onCheck{Context: t.Context()}
			if temporary {
				ctx.do = restore // the source of the copy is open by then
			}
			err := r.Classify(ctx, Classification{}, []Project{{Dir: 2, Kind: "go"}}, nil)
			if !errors.Is(err, ErrReplaced) {
				t.Errorf("err = %v", err)
			}
			if _, err := os.Lstat(aside); err == nil {
				restore()
			}
			if content(t, path) != data || content(t, other) != otherData || content(t, filepath.Join(dir, current)) != link {
				t.Error("an index or the link to it changed")
			}
			if got := names(t, dir); len(got) != 2 {
				t.Errorf("data_dir has %q", got)
			}
		})
	}
}

// Another file at the path while Open runs can give a reader the rows of one index and the
// identity of the other.
func TestClassify_RefusesRowsOfAnotherIndex(t *testing.T) {
	r := openIndex(t, buildPath(t, t.TempDir(), []Dir{{1, 0, "/substitute", 1}, {2, 1, "b", 1}}, nil))
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/original", 1}, {2, 1, "a", 1}, {3, 1, "c", 1}}, nil)
	data := content(t, path)
	r.path, r.file = path, openIndex(t, path).file
	if err := r.Classify(t.Context(), Classification{}, []Project{{Dir: 2, Kind: "go"}}, nil); !errors.Is(err, ErrReplaced) {
		t.Errorf("err = %v", err)
	}
	if content(t, path) != data {
		t.Error("the index changed")
	}
}

func TestEachMissing_NamesOfExcludedFiles(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []Dir{{1, 0, "/", 1}, {2, 1, "a", 1}, {3, 1, "b", 1}, {4, 3, "c", 1}, {5, 1, "d", 1}, {6, 1, "e", 1}} {
		if err := w.AddDir(d); err != nil {
			t.Fatal(err)
		}
	}
	for id, reason := range map[int64]Reason{1: ExcludedFiles, 2: ExcludedFiles, 4: ExcludedFiles, 5: ExcludedFiles, 6: Unreadable} {
		if err := w.AddSkip(id, reason); err != nil {
			t.Fatal(err)
		}
	}
	exclude := []string{"/top", "/a/x", "/a/y", DataVolume + "/b/c/z", "/none/other"}
	res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/"}, Scope: &Scope{Exclude: exclude}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]string{}
	if err := openIndex(t, res.Path).EachMissing(t.Context(), func(dir int64, _ Reason, names []string) error {
		got[dir] = strings.Join(names, " ")
		if names == nil {
			got[dir] = "anything"
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The path of the last but one matches none of the excluded ones, so it can be any of them.
	want := map[int64]string{1: "top", 2: "x y", 4: "z", 5: "top x y z other", 6: "anything"}
	if !maps.Equal(got, want) {
		t.Errorf("names = %v, want %v", got, want)
	}
}

func TestOpen_Version2DoesNotSayWhichFilesWereExcluded(t *testing.T) {
	for name, tc := range map[string]struct {
		exclude  []string
		recorded bool
	}{
		"nothing excluded":  {nil, true},
		"only a folder":     {[]string{"/r/a"}, true},
		"possibly a file":   {[]string{"/r/a", "/r/f"}, false},
		"possibly not even": {[]string{"/none"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w, err := Create(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			err = errors.Join(w.AddDir(Dir{1, 0, "/r", 1}), w.AddDir(Dir{2, 1, "a", 1}))
			if slices.Contains(tc.exclude, "/r/a") {
				err = errors.Join(err, w.AddSkip(2, Excluded))
			}
			if err != nil {
				t.Fatal(err)
			}
			res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/r"}, Scope: &Scope{Exclude: tc.exclude}})
			if err != nil {
				t.Fatal(err)
			}
			if openIndex(t, res.Path).Summary().Missing == nil {
				t.Error("a new index doesn't record what is missing")
			}
			db, err := sql.Open("sqlite", res.Path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("PRAGMA user_version=2")
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			if s := openIndex(t, res.Path).Summary(); (s.Missing != nil) != tc.recorded || s.Scope == nil {
				t.Errorf("summary = %+v", s)
			}
		})
	}
}

func TestClassification_OfEarlierRulesIsNone(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}}, nil)
	if err := openIndex(t, path).Classify(t.Context(), Classification{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE classification SET version = version - 1")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := openIndex(t, path).Classification(); !errors.Is(err, ErrUnclassified) {
		t.Errorf("err = %v", err)
	}
}
