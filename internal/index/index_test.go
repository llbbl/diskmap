package index

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// build writes the rows and returns the open index.
func build(t *testing.T, dataDir string, dirs []Dir, files []File) *sql.DB {
	t.Helper()
	w, err := Create(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := w.AddDir(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files {
		if err := w.AddFile(f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Finish(Scan{Source: "walk", Roots: []string{"/r"}, StartedAt: 5, FinishedAt: 9}); err != nil {
		t.Fatal(err)
	}
	return openCurrent(t, dataDir)
}

func openCurrent(t *testing.T, dataDir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(dataDir, current), RawQuery: "mode=ro"}).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

type total struct{ bytes, allocated, files, newest int64 }

func checkTotals(t *testing.T, db *sql.DB, want map[int64]total) {
	t.Helper()
	for id, w := range want {
		var got total
		err := db.QueryRow("SELECT bytes, allocated, files, IFNULL(newest_mtime, 0) FROM dir_totals WHERE dir_id = ?", id).
			Scan(&got.bytes, &got.allocated, &got.files, &got.newest)
		if err != nil {
			t.Fatalf("folder %d: %v", id, err)
		}
		if got != w {
			t.Errorf("folder %d = %+v, want %+v", id, got, w)
		}
	}
}

func TestFinish_TotalsOfNestedFolders(t *testing.T) {
	// /r(1) has a(2) and b(3); a has deep(4); b is empty and has an unknown time.
	db := build(t, mkdir(t, "odd #1?% dir"),
		[]Dir{{1, 0, "/r", 100}, {2, 1, "a", 900}, {3, 1, "b", 0}, {4, 2, "deep", 50}},
		[]File{
			{Dir: 1, Name: "x", Size: 1, Allocated: 10, Mtime: 90},
			{Dir: 2, Name: "y", Size: 2, Allocated: 20, Mtime: 150},
			{Dir: 4, Name: "z", Size: 4, Allocated: 40, Mtime: 300},
			{Dir: 4, Name: "one-link", Size: 8, Allocated: 80, Mtime: 10, Ino: 7, Nlink: 1},
		})
	checkTotals(t, db, map[int64]total{
		1: {15, 150, 4, 300},
		2: {14, 140, 3, 300},
		3: {0, 0, 0, 0},
		4: {12, 120, 2, 300},
	})

	var version, dirs, files, started, finished int64
	var roots, source, mode, check string
	if err := db.QueryRow("SELECT dirs, files, started_at, finished_at, roots, source FROM scans").
		Scan(&dirs, &files, &started, &finished, &roots, &source); err != nil {
		t.Fatal(err)
	}
	if dirs != 4 || files != 4 || started != 5 || finished != 9 || roots != `["/r"]` || source != "walk" {
		t.Errorf("scans = %d %d %d %d %s %s", dirs, files, started, finished, roots, source)
	}
	for query, dest := range map[string]any{
		"PRAGMA user_version": &version, "PRAGMA journal_mode": &mode, "PRAGMA integrity_check": &check,
	} {
		if err := db.QueryRow(query).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	if version != schemaVersion || mode != "delete" || check != "ok" {
		t.Errorf("user_version = %d, journal_mode = %s, integrity_check = %s", version, mode, check)
	}
}

func mkdir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFinish_HardLinksCountOncePerFolder(t *testing.T) {
	// /r(1) has a(2) and b(3); a has a1(4) and a2(5).
	link := func(dir int64, ino uint64, size int64) File {
		return File{Dir: dir, Name: "l", Size: size, Allocated: size * 10, Mtime: 1, Ino: ino}
	}
	db := build(t, t.TempDir(),
		[]Dir{{1, 0, "/r", 1}, {2, 1, "a", 1}, {3, 1, "b", 1}, {4, 2, "a1", 1}, {5, 2, "a2", 1}},
		[]File{
			link(4, 70, 1), link(4, 71, 2), link(4, 70, 1), // 70 twice in one folder, not in a row
			link(5, 71, 2),                 // 71 in two folders below a
			link(5, 72, 4), link(3, 72, 4), // on both sides of the root
			link(3, 73, 8), link(1, 73, 8), // in a folder and its parent
			{Dir: 5, Name: "plain", Size: 16, Allocated: 160, Mtime: 1},
		})
	checkTotals(t, db, map[int64]total{
		4: {1 + 2, 30, 3, 1},
		5: {2 + 4 + 16, 220, 3, 1},
		2: {1 + 2 + 4 + 16, 230, 6, 1},
		3: {4 + 8, 120, 2, 1},
		1: {1 + 2 + 4 + 8 + 16, 310, 9, 1},
	})
}

func TestFinish_LeavesOneFilePerIndexAndMovesCurrent(t *testing.T) {
	dir := t.TempDir()
	build(t, dir, []Dir{{1, 0, "/first", 1}}, nil)
	first, err := os.Readlink(filepath.Join(dir, current))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	db := build(t, dir, []Dir{{1, 0, "/second", 1}}, nil)
	second, err := os.Readlink(filepath.Join(dir, current))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(t, dir), []string{current, first, second}; !slices.Equal(got, want) {
		t.Errorf("data_dir has %q, want %q", got, want)
	}
	var root string
	if err := db.QueryRow("SELECT name FROM dirs").Scan(&root); err != nil || root != "/second" {
		t.Errorf("current root = %q, %v", root, err)
	}
	if st, err := os.Stat(filepath.Join(dir, second)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("index mode = %v, %v", st.Mode(), err)
	}
}

func TestWriter_KeepsOddNames(t *testing.T) {
	odd := []string{"invalid \xff\xfe utf-8", `quote " ' \ back`, "new\nline\r\ttab", "\x01\x7f", "e\u0301 \U0001F600"}
	var files []File
	for _, n := range odd {
		files = append(files, File{Dir: 1, Name: n})
	}
	db := build(t, t.TempDir(), []Dir{{ID: 1, Name: "/r"}}, files)
	rows, err := db.Query("SELECT name FROM files ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		got = append(got, n)
	}
	if !slices.Equal(got, odd) {
		t.Errorf("names = %q, want %q", got, odd)
	}
}

func TestWriter_ErrorStopsEverySender(t *testing.T) {
	for want, bad := range map[string]func(*Writer) error{
		"UNIQUE constraint failed":         func(w *Writer) error { return w.AddDir(Dir{ID: 1, Name: "same id again"}) },
		"folder 99 was not sent before it": func(w *Writer) error { return w.AddFile(File{Dir: 99, Name: "f"}) },
		"must be greater than its parent":  func(w *Writer) error { return w.AddDir(Dir{ID: 1, Parent: 1, Name: "d"}) },
		"parent 8 was not sent before it":  func(w *Writer) error { return w.AddDir(Dir{ID: 9, Parent: 8, Name: "d"}) },
	} {
		t.Run(want, func(t *testing.T) {
			dir := t.TempDir()
			w, err := Create(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.AddDir(Dir{ID: 1, Name: "/r"}); err != nil {
				t.Fatal(err)
			}
			finished := make(chan error, 1)
			go func() {
				var senders sync.WaitGroup
				for range 8 {
					senders.Go(func() {
						for w.AddFile(File{Dir: 1, Name: "f"}) == nil {
						}
					})
				}
				bad(w)
				senders.Wait() // returns only if every sender got an error
				_, err := w.Finish(Scan{Source: "walk"})
				finished <- err
			}()
			select {
			case err := <-finished:
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("Finish = %v, want %q", err, want)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("deadlock: a sender or Finish never returned")
			}
			if got := names(t, dir); len(got) != 0 {
				t.Errorf("left behind: %q", got)
			}
		})
	}
}

func TestFinish_PublishFailureLeavesNoIndex(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A folder in the way makes the very last rename fail.
	if err := os.MkdirAll(filepath.Join(dir, current, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.AddDir(Dir{ID: 1, Name: "/r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(Scan{Source: "walk"}); err == nil {
		t.Error("Finish reported success")
	}
	if got := names(t, dir); !slices.Equal(got, []string{current}) {
		t.Errorf("left behind: %q", got)
	}
}

func TestCreate_RejectsUnusableDataDir(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	taken := filepath.Join(base, "taken")
	if err := os.Mkdir(taken, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, filepath.Join(taken, current)} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for dir, want := range map[string]string{
		"":                             "data_dir is not set",
		filepath.Join(base, "missing"): "drive not mounted?",
		file:                           "not a folder",
		taken:                          "not a symlink",
	} {
		if _, err := Create(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Create(%q) = %v, want %q", dir, err, want)
		}
	}
	if got := names(t, base); !slices.Equal(got, []string{"file", "taken"}) {
		t.Errorf("created something: %q", got)
	}
}

func TestWriter_KeepsRowsAcrossBatches(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddDir(Dir{ID: 1, Name: "/r"}); err != nil {
		t.Fatal(err)
	}
	const n = batchRows + 1
	for range n {
		if err := w.AddFile(File{Dir: 1, Name: "f", Allocated: 2}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/r"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != n || res.Allocated != 2*n {
		t.Errorf("result = %+v", res)
	}
	var rows int
	if err := openCurrent(t, dir).QueryRow("SELECT count(*) FROM files").Scan(&rows); err != nil || rows != n {
		t.Errorf("%d rows in the index, want %d (%v)", rows, n, err)
	}
}
