package index

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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
	t.Cleanup(func() { _ = db.Close() })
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
	defer func() { _ = rows.Close() }()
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
		"skipped folder 7 was not sent":    func(w *Writer) error { return w.AddSkip(7, Unreadable) },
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
				_ = bad(w)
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

// finish ends a one-folder scan.
func finish(t *testing.T, w *Writer) error {
	t.Helper()
	if err := w.AddDir(Dir{ID: 1, Name: "/r"}); err != nil {
		t.Fatal(err)
	}
	_, err := w.Finish(Scan{Source: "walk"})
	return err
}

func TestFinish_KeepsWhatAppearedDuringTheScan(t *testing.T) {
	file := func(path string) error { return os.WriteFile(path, []byte("not ours"), 0o600) }
	link := func(path string) error { return os.Symlink("not ours", path) }
	for name, tc := range map[string]struct {
		path  func(w *Writer) string
		place func(path string) error
	}{
		"file at the final path":    {func(w *Writer) string { return w.path }, file},
		"symlink at the final path": {func(w *Writer) string { return w.path }, link},
		"file at the link path":     {func(w *Writer) string { return w.path + ".link" }, file},
		"symlink at the link path":  {func(w *Writer) string { return w.path + ".link" }, link},
		"file at current.db":        {func(w *Writer) string { return filepath.Join(filepath.Dir(w.path), current) }, file},
		"other link at current.db":  {func(w *Writer) string { return filepath.Join(filepath.Dir(w.path), current) }, link},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			build(t, dir, []Dir{{1, 0, "/first", 1}}, nil)
			time.Sleep(2 * time.Millisecond)
			w, err := Create(dir)
			if err != nil {
				t.Fatal(err)
			}
			path := tc.path(w)
			if filepath.Base(path) == current {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.place(path); err != nil {
				t.Fatal(err)
			}
			before := map[string]string{}
			for _, n := range names(t, dir) {
				if !strings.Contains(n, ".partial") {
					before[n] = content(t, filepath.Join(dir, n))
				}
			}
			if err := finish(t, w); err == nil {
				t.Error("Finish reported success")
			}
			after := map[string]string{}
			for _, n := range names(t, dir) {
				after[n] = content(t, filepath.Join(dir, n))
			}
			if !maps.Equal(after, before) {
				t.Errorf("data_dir has %d entries, want the %d from before, unchanged", len(after), len(before))
			}
		})
	}
}

// content is a file's data, or where a symlink points.
func content(t *testing.T, path string) string {
	t.Helper()
	if to, err := os.Readlink(path); err == nil {
		return "-> " + to
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFinish_ReplacesDanglingCurrent(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("index-deleted.db", filepath.Join(dir, current)); err != nil {
		t.Fatal(err)
	}
	build(t, dir, []Dir{{1, 0, "/r", 1}}, nil)
	if got := names(t, dir); len(got) != 2 {
		t.Errorf("data_dir has %q", got)
	}
}

func TestFinish_ConcurrentWritersAllPublish(t *testing.T) {
	dir := t.TempDir()
	var writers []*Writer
	for range 8 {
		w, err := Create(dir)
		if err != nil {
			t.Fatal(err)
		}
		writers = append(writers, w)
		time.Sleep(2 * time.Millisecond)
	}
	var wg sync.WaitGroup
	for _, w := range writers {
		wg.Go(func() {
			if err := finish(t, w); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := names(t, dir); len(got) != 9 {
		t.Errorf("data_dir has %q, want 8 indexes and %s", got, current)
	}
	if _, err := os.Stat(filepath.Join(dir, current)); err != nil {
		t.Error(err)
	}
}

func TestFinish_SameInodeOnTwoDevicesIsTwoFiles(t *testing.T) {
	db := build(t, t.TempDir(), []Dir{{1, 0, "/r", 0}, {2, 1, "mount", 0}}, []File{
		{Dir: 1, Name: "a", Size: 1, Allocated: 512, Dev: 1, Ino: 7},
		{Dir: 2, Name: "b", Size: 2, Allocated: 1024, Dev: 2, Ino: 7},
		{Dir: 1, Name: "c", Size: 2, Allocated: 1024, Dev: 2, Ino: 7},
	})
	checkTotals(t, db, map[int64]total{1: {3, 1536, 3, 0}, 2: {2, 1024, 1, 0}})
}

func TestFinish_KeepsTimesBefore1970(t *testing.T) {
	db := build(t, t.TempDir(), []Dir{{1, 0, "/r", 0}, {2, 1, "old", 0}, {3, 1, "unknown", 0}}, []File{
		{Dir: 2, Name: "a", Mtime: -42}, {Dir: 2, Name: "b", Mtime: -99}, {Dir: 3, Name: "c"},
	})
	checkTotals(t, db, map[int64]total{1: {0, 0, 3, -42}, 2: {0, 0, 2, -42}, 3: {0, 0, 1, 0}})
}

func TestFinish_RejectsTotalsThatOverflow(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []record{{isDir: true, dir: Dir{ID: 1, Name: "/r"}},
		{file: File{Dir: 1, Name: "a", Size: math.MaxInt64}}, {file: File{Dir: 1, Name: "b", Size: 1}}} {
		_ = w.send(r) // the error can already show up here
	}
	if _, err := w.Finish(Scan{Source: "walk"}); err == nil {
		t.Error("a total above the largest number was accepted")
	}
	if got := names(t, dir); len(got) != 0 {
		t.Errorf("left behind: %q", got)
	}
}

func fakeRenamex(t *testing.T, fake func(from, to string, flag uint32) error) {
	t.Cleanup(func() { renamex = sysRename })
	renamex = fake
}

func TestFinish_WithoutExclusiveRename(t *testing.T) {
	for name, missing := range map[string]uint32{
		"exFAT": renameExcl | renameSwap,
		"HFS+":  renameSwap,
	} {
		t.Run(name, func(t *testing.T) {
			fakeRenamex(t, func(from, to string, flag uint32) error {
				if flag&missing != 0 {
					return unix.ENOTSUP
				}
				return sysRename(from, to, flag)
			})
			dir := t.TempDir()
			for range 2 {
				build(t, dir, []Dir{{1, 0, "/r", 1}}, nil)
				time.Sleep(2 * time.Millisecond)
			}
			if got := names(t, dir); len(got) != 3 {
				t.Errorf("data_dir has %q, want two indexes and %s", got, current)
			}
			w, err := Create(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(w.path, []byte("not ours"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := finish(t, w); err == nil {
				t.Error("Finish reported success")
			}
			if got := content(t, w.path); got != "not ours" {
				t.Error("a file at the final path was replaced")
			}
		})
	}
}

// Another program can replace current.db after the check, and again before it is put back.
func TestFinish_CurrentReplacedDuringTheSwitch(t *testing.T) {
	for replacements := 1; replacements <= 2; replacements++ {
		t.Run(fmt.Sprint(replacements), func(t *testing.T) {
			dir := t.TempDir()
			build(t, dir, []Dir{{1, 0, "/first", 1}}, nil)
			time.Sleep(2 * time.Millisecond)
			n := 0
			fakeRenamex(t, func(from, to string, flag uint32) error {
				if flag == renameSwap && n < replacements {
					n++
					if err := os.Remove(to); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(to, []byte(fmt.Sprint("not ours ", n)), 0o600); err != nil {
						t.Error(err)
					}
				}
				return sysRename(from, to, flag)
			})
			w, err := Create(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := finish(t, w); err == nil {
				t.Error("Finish reported success")
			}
			var kept []string
			for _, n := range names(t, dir) {
				if c := content(t, filepath.Join(dir, n)); strings.HasPrefix(c, "not ours") {
					kept = append(kept, c)
				}
			}
			if len(kept) != replacements {
				t.Errorf("kept %q, want %d files", kept, replacements)
			}
		})
	}
}

// Callers of RenameNew rely on it, unlike the index, which has a name of its own.
func TestRenameNew_NeverChecksAndReplaces(t *testing.T) {
	fakeRenamex(t, func(string, string, uint32) error { return unix.ENOTSUP })
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/from", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameNew(dir+"/from", dir+"/to"); !errors.Is(err, unix.ENOTSUP) {
		t.Errorf("err = %v", err)
	}
	if got := names(t, dir); len(got) != 1 || got[0] != "from" {
		t.Errorf("the folder has %q", got)
	}
}

func TestFinish_DestinationNeverBecomesCurrent(t *testing.T) {
	dir := t.TempDir()
	finish := func(s Scan) string {
		t.Helper()
		time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
		w, err := Create(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.AddDir(Dir{ID: 1, Name: "/mnt/archive"}); err != nil {
			t.Fatal(err)
		}
		s.Source, s.Roots = "walk", []string{"/mnt/archive"}
		res, err := w.Finish(s)
		if err != nil {
			t.Fatal(err)
		}
		return res.Path
	}
	first := finish(Scan{Destination: "nas", VolumeUUID: "U-1"})
	if got := names(t, dir); !slices.Equal(got, []string{filepath.Base(first)}) {
		t.Errorf("data_dir has %q", got)
	}
	normal := finish(Scan{VolumeUUID: "ignored"})
	last := finish(Scan{Destination: "nas"})
	if to, err := os.Readlink(filepath.Join(dir, current)); err != nil || to != filepath.Base(normal) {
		t.Errorf("current.db leads to %q, %v", to, err)
	}
	want := []string{current, filepath.Base(first), filepath.Base(normal), filepath.Base(last)}
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Errorf("data_dir has %q, want %q", got, want)
	}
	for path, want := range map[string]struct{ name, uuid, columns string }{
		first: {"nas", "U-1", "nas U-1"}, normal: {"", "", "NULL NULL"}, last: {"nas", "", "nas "},
	} {
		r := openIndex(t, path)
		var columns string
		err := r.db.QueryRow("SELECT IFNULL(destination, 'NULL') || ' ' || IFNULL(volume_uuid, 'NULL') FROM scans").Scan(&columns)
		if s := r.Summary(); err != nil || s.Destination != want.name || s.VolumeUUID != want.uuid || columns != want.columns {
			t.Errorf("destination %q, UUID %q, stored %q, %v, want %+v", s.Destination, s.VolumeUUID, columns, err, want)
		}
		if err := r.Summary().CheckInternal(); (err != nil) != (want.name != "") {
			t.Errorf("%q: err = %v", want.name, err)
		}
	}
}

func TestOpen_Version4ReadsAsBefore(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}, {2, 1, "a", 1}}, []File{{Dir: 2, Name: "f", Size: 3, Allocated: 30, Mtime: 7, Mode: unix.S_IFREG}})
	r := openIndex(t, path)
	summary := r.Summary()
	rows, err := r.Children(t.Context(), 2, BySize, 0, 10)
	if err := errors.Join(err, r.Close()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`ALTER TABLE scans DROP COLUMN destination; ALTER TABLE scans DROP COLUMN volume_uuid;
		ALTER TABLE files DROP COLUMN mode; PRAGMA user_version=4`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	old := openIndex(t, path)
	if got := old.Summary(); !reflect.DeepEqual(got, summary) || got.ID == "" || got.Destination != "" {
		t.Errorf("summary = %+v, want %+v", got, summary)
	}
	if got, err := old.Children(t.Context(), 2, BySize, 0, 10); err != nil || len(got) != 1 || !slices.Equal(got, rows) {
		t.Errorf("rows = %v, %v, want %v", got, err, rows)
	}
	if err := old.EachIn(t.Context(), 2, func(e Entry) error {
		if e.Name != "f" || e.Size != 3 || e.Mode != 0 {
			t.Errorf("entry = %+v", e)
		}
		return nil
	}); err != nil || old.HasModes() {
		t.Errorf("err = %v, has modes: %v", err, old.HasModes())
	}
	if err := old.Classify(t.Context(), Classification{}, nil, nil); err != nil {
		t.Error(err)
	}
}
