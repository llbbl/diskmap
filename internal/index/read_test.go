package index

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// buildPath is like build but returns the path of the new index.
func buildPath(t *testing.T, dataDir string, dirs []Dir, files []File) string {
	t.Helper()
	build(t, dataDir, dirs, files)
	name, err := os.Readlink(filepath.Join(dataDir, current))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dataDir, name)
}

func openIndex(t *testing.T, path string) *Reader {
	t.Helper()
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestSnapshots_ListsOnlyFinishedIndexes(t *testing.T) {
	dir := t.TempDir()
	first := buildPath(t, dir, []Dir{{1, 0, "/first", 1}}, nil)
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	second := buildPath(t, dir, []Dir{{1, 0, "/second", 1}}, nil)
	const base = "index-20990101-000000.000.db"
	for _, suffix := range []string{".partial", ".partial-wal", ".partial-shm", "-wal", "-shm", "-journal"} {
		if err := os.WriteFile(filepath.Join(dir, base+suffix), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{base + ".link", "index-link.db"} {
		if err := os.Symlink(filepath.Base(first), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "index-folder.db"), 0o755); err != nil {
		t.Fatal(err)
	}

	check := func(want ...Snapshot) {
		t.Helper()
		if got, err := Snapshots(dir); err != nil || !slices.Equal(got, want) {
			t.Errorf("Snapshots = %v, %v, want %v", got, err, want)
		}
	}
	check(Snapshot{second, true}, Snapshot{first, false})
	if err := os.Remove(filepath.Join(dir, current)); err != nil {
		t.Fatal(err)
	}
	check(Snapshot{second, false}, Snapshot{first, false})
	if _, err := Snapshots(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing data_dir was accepted")
	}
}

func TestChildren_PagesHaveNoGapsOrRepeats(t *testing.T) {
	// Folder 2 has folders and files of equal size, and names that repeat.
	dirs := []Dir{{1, 0, "/r", 0}, {2, 1, "a", 0}}
	files := []File{{Dir: 1, Name: "elsewhere", Allocated: 5}}
	for i := range int64(10) {
		id := 3 + i
		dirs = append(dirs, Dir{ID: id, Parent: 2, Name: "same"})
		files = append(files,
			File{Dir: id, Name: "below", Size: 100 + i, Allocated: 7},
			File{Dir: 2, Name: "same", Size: 200 + i, Allocated: 7, Mtime: i%3 - 1}, // 0 is unknown
			File{Dir: 2, Name: string(rune('a' + i)), Size: 300 + i, Allocated: i / 3, Mtime: i % 4})
	}
	unknown := func(e Entry) int {
		if e.Mtime.IsZero() {
			return 1
		}
		return 0
	}
	bySize := func(a, b Entry) int {
		return cmp.Or(cmp.Compare(b.Allocated, a.Allocated), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Dir, b.Dir), cmp.Compare(a.Size, b.Size))
	}
	r := openIndex(t, buildPath(t, t.TempDir(), dirs, files))
	for by, before := range map[Order]func(a, b Entry) int{
		// Equal entries keep the order they were added in, files first.
		BySize: bySize,
		ByDate: func(a, b Entry) int {
			return cmp.Or(cmp.Compare(unknown(a), unknown(b)), a.Mtime.Compare(b.Mtime), bySize(a, b))
		},
		ByName: func(a, b Entry) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Dir, b.Dir), cmp.Compare(a.Size, b.Size))
		},
	} {
		var got []Entry
		sizes := map[int64]bool{} // every entry has its own size
		for {
			page, err := r.Children(t.Context(), 2, by, len(got), 4)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page {
				sizes[e.Size] = true
			}
			got = append(got, page...)
			if len(page) < 4 {
				break
			}
		}
		if len(got) != 30 || len(sizes) != 30 {
			t.Errorf("order %d: %d entries, %d different ones, want 30", by, len(got), len(sizes))
		}
		if !slices.IsSortedFunc(got, before) {
			t.Errorf("order %d is wrong: %v", by, got)
		}
	}
	for _, page := range [][2]int{{-1, 5}, {0, 0}, {0, -1}, {0, MaxPage + 1}} {
		if _, err := r.Children(t.Context(), 2, BySize, page[0], page[1]); err == nil {
			t.Errorf("page %v was accepted", page)
		}
	}
}

func TestReader_KeepsUnknownApartFromZero(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []record{
		{isDir: true, dir: Dir{ID: 1, Name: "/one"}},
		{isDir: true, dir: Dir{ID: 2, Name: "/two"}},
		{isDir: true, dir: Dir{ID: 3, Parent: 1, Name: "sub"}},
		{file: File{Dir: 3, Name: "dated", Size: 3, Allocated: 30, Mtime: -42}},
		{file: File{Dir: 1, Name: "empty"}},
		{file: File{Dir: 2, Name: "x", Size: 1, Allocated: 10}},
	} {
		if err := w.send(r); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(Scan{Source: "gdu", Roots: []string{"/one", "/two"}, FinishedAt: 9})
	if err != nil {
		t.Fatal(err)
	}
	r := openIndex(t, res.Path)
	s := r.Summary()
	if s.Source != "gdu" || !slices.Equal(s.Roots, []string{"/one", "/two"}) || !s.StartedAt.IsZero() ||
		!s.FinishedAt.Equal(time.Unix(9, 0)) || s.Dirs != 3 || s.Files != 3 || s.Allocated != 40 {
		t.Errorf("summary = %+v", s)
	}
	old := time.Unix(-42, 0)
	for dir, want := range map[int64][]Entry{
		0: {{1, "/one", 3, 30, 2, old, "", 0}, {2, "/two", 1, 10, 1, time.Time{}, "", 0}},
		1: {{3, "sub", 3, 30, 1, old, "", 0}, {0, "empty", 0, 0, 0, time.Time{}, "", 0}},
		3: {{0, "dated", 3, 30, 0, old, "", 0}},
	} {
		if got, err := r.Children(t.Context(), dir, BySize, 0, 10); err != nil || !slices.Equal(got, want) {
			t.Errorf("folder %d = %v, %v, want %v", dir, got, err, want)
		}
	}
}

func TestOpen_SaysWhyAnIndexIsUnusable(t *testing.T) {
	change := func(edit func(data []byte) []byte) func(t *testing.T, path string) string {
		return func(t *testing.T, path string) string {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, edit(data), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
	}
	const version = 60 // where the SQLite header has user_version, 4 bytes big-endian
	for name, tc := range map[string]struct {
		damage func(t *testing.T, path string) string
		want   error
	}{
		"missing": {func(_ *testing.T, path string) string { return path + "x" }, fs.ErrNotExist},
		"newer schema": {change(func(b []byte) []byte {
			b[version+3] = schemaVersion + 1
			return b
		}), ErrIncompatible},
		"other database": {change(func(b []byte) []byte {
			b[version+3] = 0
			return b
		}), ErrIncompatible},
		"not a database": {change(func([]byte) []byte { return bytes.Repeat([]byte("text "), 1000) }), ErrUnreadable},
		"cut off":        {change(func(b []byte) []byte { return b[:len(b)/2] }), ErrUnreadable},
		"no permission": {func(t *testing.T, path string) string {
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			return path
		}, ErrUnreadable},
		"through current.db": {func(_ *testing.T, path string) string {
			return filepath.Join(filepath.Dir(path), current)
		}, ErrUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.damage(t, buildPath(t, dir, []Dir{{1, 0, "/r", 1}}, nil))
			before := names(t, dir)
			r, err := Open(path)
			if err == nil {
				_ = r.Close()
			}
			for _, kind := range []error{fs.ErrNotExist, ErrIncompatible, ErrUnreadable} {
				if errors.Is(err, kind) != (kind == tc.want) {
					t.Errorf("err = %v, want only %v", err, tc.want)
				}
			}
			if after := names(t, dir); !slices.Equal(after, before) {
				t.Errorf("data_dir has %q, want %q", after, before)
			}
		})
	}
}

func TestOpen_CreatesAndChangesNothing(t *testing.T) {
	for name, mode := range map[string]fs.FileMode{"writable folder": 0o700, "read-only folder": 0o500} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := buildPath(t, dir, []Dir{{1, 0, "/r", 1}}, []File{{Dir: 1, Name: "f"}})
			// The header of a database in WAL mode, which SQLite normally opens by creating
			// -wal and -shm files.
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt([]byte{2, 2}, 18); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			before, data := names(t, dir), content(t, path)

			r := openIndex(t, path)
			if page, err := r.Children(t.Context(), 1, ByName, 0, 10); err != nil || len(page) != 1 {
				t.Errorf("Children = %v, %v", page, err)
			}
			if during := names(t, dir); !slices.Equal(during, before) {
				t.Errorf("data_dir has %q while open, want %q", during, before)
			}
			if err := r.Close(); err != nil {
				t.Error(err)
			}
			if after := names(t, dir); !slices.Equal(after, before) || content(t, path) != data {
				t.Errorf("data_dir has %q, want %q with the same index", after, before)
			}
		})
	}
}

// marked builds an index with a read folder 2 and a skipped folder 3.
func marked(t *testing.T, scope *Scope) string {
	t.Helper()
	w, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(w.AddDir(Dir{ID: 1, Name: "/r"}), w.AddDir(Dir{ID: 2, Parent: 1, Name: "a"}),
		w.AddDir(Dir{ID: 3, Parent: 1, Name: "b"}), w.AddSkip(3, Unreadable), w.AddFile(File{Dir: 1, Name: "f"}))
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/r"}, Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func reasons(t *testing.T, r *Reader) (found []Reason) {
	t.Helper()
	page, err := r.Children(t.Context(), 1, ByName, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range page {
		found = append(found, e.Missing)
	}
	return found
}

func TestReader_SaysWhatIsMissing(t *testing.T) {
	for name, scope := range map[string]*Scope{
		"scope unknown":     nil,
		"nothing left out":  {Exclude: []string{}},
		"with an exclusion": {Exclude: []string{"/r/x"}, OneFilesystem: true},
		"one filesystem":    {Exclude: []string{}, OneFilesystem: true},
	} {
		r := openIndex(t, marked(t, scope))
		s := r.Summary()
		if !reflect.DeepEqual(s.Scope, scope) || len(s.Missing) != 1 || s.Missing[Unreadable] != 1 {
			t.Errorf("%s: scope %+v, missing %v", name, s.Scope, s.Missing)
		}
		if got := reasons(t, r); !slices.Equal(got, []Reason{"", Unreadable, ""}) {
			t.Errorf("%s: reasons %q", name, got)
		}
	}
}

// makeOld turns the index at path into one of version 1.
func makeOld(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`DROP TABLE skipped; ALTER TABLE scans DROP COLUMN exclude;
		ALTER TABLE scans DROP COLUMN one_filesystem; PRAGMA user_version=1`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestReader_OldIndexHasUnknownCoverage(t *testing.T) {
	path := marked(t, &Scope{})
	makeOld(t, path)
	r := openIndex(t, path)
	if s := r.Summary(); s.Scope != nil || s.Missing != nil || s.Dirs != 3 || s.Files != 1 {
		t.Errorf("summary = %+v", s)
	}
	if got := reasons(t, r); !slices.Equal(got, []Reason{"", "", ""}) {
		t.Errorf("reasons %q", got)
	}
}

func TestReader_LabelsChainAndReplaced(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}, {2, 1, "a", 1}, {3, 2, "a", 1}, {4, 1, "b", 1}, {5, 1, "c", 1}, {6, 1, "d", 1}}, nil)
	old := openIndex(t, path)
	if got, err := old.Labels(t.Context(), []int64{1, 2}); err != nil || len(got) != 0 {
		t.Errorf("unclassified: %v, %v", got, err)
	}
	if old.Replaced() {
		t.Error("replaced before it was classified")
	}
	if err := old.Classify(t.Context(), Classification{}, []Project{{Dir: 2, Kind: "go", LastActivity: time.Unix(5, 0)}, {Dir: 4, Kind: "git", Unknown: Undated}},
		[]Tag{{Dir: 3, Kind: BuildOutput, Rule: "target"}, {Dir: 5, Kind: Toolchain, Rule: "go"}, {Dir: 6, Kind: ToolData, Rule: "docker"}}); err != nil {
		t.Fatal(err)
	}
	r := openIndex(t, path)
	if !old.Replaced() || r.Replaced() {
		t.Errorf("Replaced = %v for the old file, %v for the new one", old.Replaced(), r.Replaced())
	}
	want := map[int64]Label{2: {Project: "go", LastActivity: time.Unix(5, 0)}, 3: {Tag: BuildOutput, Rule: "target"}}
	if got, err := r.Labels(t.Context(), []int64{1, 2, 3, 5, 6}); err != nil || !maps.Equal(got, want) {
		t.Errorf("labels = %v, %v, want %v", got, err, want)
	}
	if got, err := r.Chain(t.Context(), 3); err != nil || !slices.Equal(got, []int64{1, 2, 3}) {
		t.Errorf("chain = %v, %v", got, err)
	}
	if _, err := r.Chain(t.Context(), 9); err == nil {
		t.Error("found a folder that is not there")
	}
}

func TestOpen_RelativePath(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{ID: 1, Name: "/r"}}, nil)
	t.Chdir(filepath.Dir(filepath.Dir(path)))
	openIndex(t, filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path)))
	t.Chdir(filepath.Dir(path))
	openIndex(t, filepath.Base(path))
}

func TestOpenFile_OnlyTheSameFile(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddDir(Dir{ID: 1, Name: "/r"}); err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/r"}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenFile(res.Path, res.File)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := r.Classify(t.Context(), Classification{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(res.Path, res.File); !errors.Is(err, ErrReplaced) {
		t.Errorf("another file: %v", err)
	}
	again := openIndex(t, res.Path)
	if !r.SameScan(t.Context(), again) {
		t.Error("the classified copy has another scan")
	}
	other := openIndex(t, buildPath(t, t.TempDir(), []Dir{{ID: 1, Name: "/other"}}, nil))
	if r.SameScan(t.Context(), other) {
		t.Error("another index has the same scan")
	}
	if err := os.Remove(res.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(res.Path, res.File); !errors.Is(err, ErrReplaced) {
		t.Errorf("deleted: %v", err)
	}
}

// The file keeps its number if something writes to it, but it isn't the same index any more.
func TestOpenFile_OverwrittenInPlace(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{ID: 1, Name: "/r"}}, nil)
	other, err := os.ReadFile(buildPath(t, t.TempDir(), []Dir{{ID: 1, Name: "/other"}}, nil))
	if err != nil {
		t.Fatal(err)
	}
	r := openIndex(t, path)
	if err := os.WriteFile(path, other, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Time{}, r.File().ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(path, r.File()); !errors.Is(err, ErrReplaced) || !r.Replaced() {
		t.Errorf("err = %v, replaced = %v", err, r.Replaced())
	}
	if err := r.Classify(t.Context(), Classification{}, nil, nil); !errors.Is(err, ErrReplaced) {
		t.Errorf("classified it: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !slices.Equal(got, other) {
		t.Errorf("the other index changed, err = %v", err)
	}
}

func reclaim(t *testing.T, r *Reader, folders, filesOnly []int64, want Reclaim) {
	t.Helper()
	if got, err := r.Reclaim(t.Context(), folders, filesOnly); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Reclaim(%v, %v) = %+v, %v, want %+v", folders, filesOnly, got, err, want)
	}
}

func TestReclaim_CreditsAnInodeOnlyWithAllItsLinks(t *testing.T) {
	const root, a, sub, b = 1, 2, 3, 4
	dirs := []Dir{{ID: root, Name: "/home/me"}, {ID: a, Parent: root, Name: "a"}, {ID: sub, Parent: a, Name: "sub"}, {ID: b, Parent: root, Name: "b"}}
	files := []File{
		{Dir: a, Name: "one", Size: 100, Allocated: 4096, Dev: 1, Ino: 10, Nlink: 1},
		{Dir: a, Name: "h1", Size: 1000, Allocated: 8192, Dev: 1, Ino: 11, Nlink: 2},
		{Dir: sub, Name: "h2", Size: 1000, Allocated: 8192, Dev: 1, Ino: 11, Nlink: 2},
		{Dir: a, Name: "x", Size: 5000, Allocated: 12288, Dev: 1, Ino: 12, Nlink: 2},
		{Dir: b, Name: "x", Size: 5000, Allocated: 12288, Dev: 1, Ino: 12, Nlink: 2},
		// The other link is not in the index. The same number on another device is another inode.
		{Dir: b, Name: "out", Size: 3000, Allocated: 4096, Dev: 2, Ino: 11, Nlink: 2},
		{Dir: a, Name: "sparse", Size: 1 << 30, Allocated: 4096, Dev: 1, Ino: 13, Nlink: 1},
		{Dir: a, Name: "link", Size: 7, Dev: 1, Ino: 14, Nlink: 1},
	}
	r := openIndex(t, buildPath(t, t.TempDir(), dirs, files))
	thin := []Cause{CauseThin}
	inA := Reclaim{6, 1<<30 + 6107, 28672, 16384, thin}
	all := Reclaim{8, 1<<30 + 9107, 32768, 28672, thin}
	for _, tc := range []struct {
		folders, filesOnly []int64
		want               Reclaim
	}{
		{[]int64{a}, nil, inA},
		{[]int64{b}, nil, Reclaim{2, 8000, 16384, 0, nil}},
		{[]int64{sub}, nil, Reclaim{1, 1000, 8192, 0, nil}},
		{[]int64{a, b}, nil, all},
		{[]int64{root}, nil, all},
		{[]int64{sub, a, a}, nil, inA},
		{[]int64{root, a}, []int64{b}, all},
		{nil, []int64{a}, Reclaim{5, 1<<30 + 6107, 28672, 8192, thin}},
		{[]int64{sub}, []int64{a}, inA},
		{nil, []int64{root}, Reclaim{}},
		{nil, nil, Reclaim{}},
	} {
		reclaim(t, r, tc.folders, tc.filesOnly, tc.want)
	}
}

func TestReclaim_WithoutLinkCounts(t *testing.T) {
	const root, a, b, c = 1, 2, 3, 4
	r := openIndex(t, buildPath(t, t.TempDir(),
		[]Dir{{ID: root, Name: "/home/me"}, {ID: a, Parent: root, Name: "a"}, {ID: b, Parent: root, Name: "b"}, {ID: c, Parent: root, Name: "c"}},
		[]File{
			{Dir: a, Name: "x", Size: 5000, Allocated: 8192, Ino: 7},
			{Dir: b, Name: "x", Size: 5000, Allocated: 8192, Ino: 7},
			{Dir: b, Name: "mounted", Size: 100, Allocated: 16384, Dev: 3, Ino: 7},
			{Dir: c, Name: "plain", Size: 4000, Allocated: 4096},
			{Dir: root, Name: "other", Size: 100, Allocated: 4096},
		}))
	unsure := []Cause{CauseNoLinkCounts}
	reclaim(t, r, []int64{a}, nil, Reclaim{1, 5000, 8192, 0, unsure})
	reclaim(t, r, []int64{b}, nil, Reclaim{2, 5100, 24576, 16384, unsure})
	reclaim(t, r, []int64{c}, nil, Reclaim{1, 4000, 4096, 4096, nil})
	reclaim(t, r, []int64{a, b}, nil, Reclaim{3, 5100, 24576, 24576, unsure})
	reclaim(t, r, []int64{root}, nil, Reclaim{5, 9200, 32768, 32768, unsure})
}

func TestReclaim_SaysWhyItIsUnsure(t *testing.T) {
	path := marked(t, nil) // folder 3 was skipped
	r := openIndex(t, path)
	reclaim(t, r, []int64{1}, nil, Reclaim{Files: 1, Causes: []Cause{CauseIncomplete}})
	reclaim(t, r, []int64{2}, nil, Reclaim{})
	reclaim(t, r, nil, []int64{1}, Reclaim{Files: 1})
	reclaim(t, r, nil, []int64{3}, Reclaim{Causes: []Cause{CauseIncomplete}})

	makeOld(t, path)
	reclaim(t, openIndex(t, path), []int64{3}, nil, Reclaim{Causes: []Cause{CauseNotRecorded}})

	if got := (Reclaim{}).Unsure(); got != "" {
		t.Errorf("Unsure = %q without a cause", got)
	}
	const want = "Unsure: some contents are missing from the scan; some files take up less space than their size, as sparse, compressed and cloud files do."
	if got := (Reclaim{Causes: []Cause{CauseIncomplete, CauseThin}}).Unsure(); got != want {
		t.Errorf("Unsure = %q, want %q", got, want)
	}
}

func TestReclaim_LinksReadAtDifferentTimes(t *testing.T) {
	const root, freed, kept = 1, 2, 3
	r := openIndex(t, buildPath(t, t.TempDir(), []Dir{{ID: root, Name: "/home/me"}, {ID: freed, Parent: root, Name: "freed"}, {ID: kept, Parent: root, Name: "kept"}},
		[]File{
			{Dir: freed, Name: "before", Size: 5000, Allocated: 8192, Dev: 1, Ino: 7, Nlink: 1},
			{Dir: freed, Name: "after", Size: 6000, Allocated: 12288, Dev: 1, Ino: 7, Nlink: 2},
			{Dir: kept, Name: "after", Size: 6000, Allocated: 12288, Dev: 1, Ino: 8, Nlink: 3},
			{Dir: kept, Name: "before", Size: 5000, Allocated: 8192, Dev: 1, Ino: 8, Nlink: 1},
		}))
	reclaim(t, r, []int64{freed}, nil, Reclaim{2, 6000, 12288, 12288, nil})
	reclaim(t, r, []int64{kept}, nil, Reclaim{2, 6000, 12288, 0, nil})
}

func TestReclaim_ThinOnlyAboveOneBlock(t *testing.T) {
	const root, symlink, block, links = 1, 2, 3, 4
	r := openIndex(t, buildPath(t, t.TempDir(),
		[]Dir{{ID: root, Name: "/home/me"}, {ID: symlink, Parent: root, Name: "a"}, {ID: block, Parent: root, Name: "b"}, {ID: links, Parent: root, Name: "c"}},
		[]File{
			{Dir: symlink, Name: "link", Size: 7, Dev: 1, Ino: 5, Nlink: 1},
			{Dir: block, Name: "inline", Size: 4096, Dev: 1, Ino: 6, Nlink: 1},
			{Dir: links, Name: "x", Size: 4097, Allocated: 4096, Dev: 1, Ino: 7, Nlink: 2},
			{Dir: links, Name: "y", Size: 4097, Allocated: 4096, Dev: 1, Ino: 7, Nlink: 2},
		}))
	reclaim(t, r, []int64{symlink}, nil, Reclaim{1, 7, 0, 0, nil})
	reclaim(t, r, []int64{block}, nil, Reclaim{1, 4096, 0, 0, nil})
	reclaim(t, r, []int64{links}, nil, Reclaim{2, 4097, 4096, 4096, []Cause{CauseThin}})
}

func TestReclaim_TwoSkippedFoldersAreOneCause(t *testing.T) {
	w, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.AddDir(Dir{ID: 1, Name: "/home/me"}), w.AddDir(Dir{ID: 2, Parent: 1, Name: "a"}),
		w.AddSkip(1, ExcludedFiles), w.AddSkip(2, Unreadable)); err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/home/me"}})
	if err != nil {
		t.Fatal(err)
	}
	reclaim(t, openIndex(t, res.Path), []int64{1}, nil, Reclaim{Causes: []Cause{CauseIncomplete}})
}

func TestReclaim_ReturnsTheErrorOfEachQuery(t *testing.T) {
	// The view fails for every inode number read from one folder. Only the search for links that
	// are not selected reads folder 2.
	const broken = `ALTER TABLE files RENAME TO stored; CREATE VIEW files AS SELECT rowid, dir_id, name, size, allocated, mtime, dev,
		IIF(dir_id = %d, abs(-9223372036854775807 - dir_id / dir_id), ino) AS ino, nlink FROM stored`
	for name, change := range map[string]string{
		"selected files": fmt.Sprintf(broken, 1),
		"all files":      fmt.Sprintf(broken, 2),
		"skipped":        "ALTER TABLE skipped RENAME COLUMN dir_id TO gone",
	} {
		path := buildPath(t, t.TempDir(), []Dir{{ID: 1, Name: "/home/me"}, {ID: 2, Name: "/mnt/archive"}},
			[]File{{Dir: 1, Name: "x", Ino: 7}, {Dir: 2, Name: "x", Ino: 7}})
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(change)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		if got, err := openIndex(t, path).Reclaim(t.Context(), []int64{1}, nil); err == nil || !reflect.DeepEqual(got, Reclaim{}) {
			t.Errorf("%s: %+v, %v, want only an error", name, got, err)
		}
	}
}

func TestReclaim_StopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := openIndex(t, marked(t, nil)).Reclaim(ctx, []int64{1}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestEachIn_ListsAFolder(t *testing.T) {
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}, {2, 1, "a", 1}, {3, 2, "deeper", 1}},
		[]File{{Dir: 1, Name: "f\xff", Size: 3, Allocated: 30, Mtime: 7, Mode: unix.S_IFREG}, {Dir: 1, Name: "l", Mode: unix.S_IFLNK}, {Dir: 2, Name: "x", Mode: unix.S_IFREG}})
	r := openIndex(t, path)
	for dir, want := range map[int64][]Entry{
		0: {{Dir: 1, Name: "/r"}},
		1: {{Dir: 2, Name: "a"}, {Name: "f\xff", Size: 3, Mtime: time.Unix(7, 0), Mode: unix.S_IFREG}, {Name: "l", Mode: unix.S_IFLNK}},
		3: nil,
	} {
		var got []Entry
		err := r.EachIn(t.Context(), dir, func(e Entry) error {
			got = append(got, e)
			return nil
		})
		slices.SortFunc(got, func(a, b Entry) int { return cmp.Compare(a.Name, b.Name) })
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("folder %d = %v, %v, want %v", dir, got, err, want)
		}
	}
	if !r.HasModes() {
		t.Error("the modes are not found")
	}
}

func TestEachSameSize_OnlyRegularFilesThatShareTheirSize(t *testing.T) {
	const reg = unix.S_IFREG
	path := buildPath(t, t.TempDir(), []Dir{{1, 0, "/r", 1}, {2, 1, "a", 1}, {3, 2, "deeper", 1}, {4, 1, "b", 1}}, []File{
		{Dir: 4, Name: "z", Size: 9, Mtime: 7, Dev: 1, Ino: 5, Mode: reg}, {Dir: 3, Name: "y\xff", Size: 9, Mtime: 7, Dev: 1, Ino: 5, Mode: reg},
		{Dir: 1, Name: "x", Size: 9, Mtime: 7, Dev: 1, Ino: 4, Mode: reg}, {Dir: 2, Name: "w", Size: 9, Mtime: 7, Mode: reg},
		{Dir: 4, Name: "b", Size: 20, Mtime: 7, Dev: 2, Ino: 1<<64 - 1, Mode: reg}, {Dir: 4, Name: "a", Size: 20, Mtime: 7, Dev: 2, Ino: 1<<64 - 1, Mode: reg},
		{Dir: 1, Name: "single", Size: 30, Mtime: 7, Mode: reg}, {Dir: 1, Name: "link", Size: 30, Mtime: 7, Mode: unix.S_IFLNK},
		{Dir: 1, Name: "undated", Size: 30, Mode: reg}, {Dir: 1, Name: "socket", Size: 30, Mtime: 7, Mode: unix.S_IFSOCK},
		{Dir: 1, Name: "small1", Size: 8, Mtime: 7, Mode: reg}, {Dir: 1, Name: "small2", Size: 8, Mtime: 7, Mode: reg},
		{Dir: 1, Name: "empty1", Ino: 8, Mode: reg}, {Dir: 3, Name: "empty2", Ino: 8, Mode: reg}, {Dir: 3, Name: "empty3", Mode: reg}, {Dir: 3, Name: "empty4", Mode: reg},
		{Dir: 1, Name: "device", Mode: unix.S_IFCHR},
	})
	r := openIndex(t, path)
	b, a := Sized{4, 20, "b", 2, 1<<64 - 1, 7}, Sized{4, 20, "a", 2, 1<<64 - 1, 7}
	w, x, y, z := Sized{2, 9, "w", 0, 0, 7}, Sized{1, 9, "x", 1, 4, 7}, Sized{3, 9, "y\xff", 1, 5, 7}, Sized{4, 9, "z", 1, 5, 7}
	for _, tc := range []struct {
		folders []int64
		empty   int64
		want    []Sized
	}{
		{nil, 3, []Sized{a, b, w, x, y, z}},
		{[]int64{1}, 3, []Sized{a, b, w, x, y, z}},
		{[]int64{2}, 3, []Sized{w, y}},
		{[]int64{2, 3}, 3, []Sized{w, y}},
		{[]int64{4}, 0, []Sized{a, b}},
		{[]int64{3, 4}, 3, []Sized{a, b, y, z}},
	} {
		var got []Sized
		err := r.EachSameSize(t.Context(), tc.folders, 9, func(f Sized) error {
			got = append(got, f)
			return nil
		})
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%v: %v, %v, want %v", tc.folders, got, err, tc.want)
		}
		if n, err := r.EmptyFiles(t.Context(), tc.folders); err != nil || n != tc.empty {
			t.Errorf("%v: %d empty files, %v, want %d", tc.folders, n, err, tc.empty)
		}
	}
}
