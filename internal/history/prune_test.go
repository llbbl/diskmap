package history

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
)

// scanned writes an index with one file of 1 GiB in each root.
func scanned(t *testing.T, dir string, end int64, roots ...string) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, root := range roots {
		id := int64(i + 1)
		if err := errors.Join(w.AddDir(index.Dir{ID: id, Name: root}), w.AddFile(index.File{Dir: id, Name: "x", Allocated: 1 << 30})); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: roots, FinishedAt: end, Scope: &index.Scope{Exclude: []string{"/home/me/skip"}}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func deletes(p Pruning) (paths []string) {
	for _, s := range p.Delete {
		paths = append(paths, s.Path)
	}
	return paths
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestPreview_PicksTheOldestUnprotected(t *testing.T) {
	dir := t.TempDir()
	const home, archive = "/home/me", "/mnt/archive"
	// The order of the end times differs from that of the names, and that of the roots doesn't matter.
	second := scanned(t, dir, 200, home)
	first := scanned(t, dir, 100, home)
	pinned := scanned(t, dir, 50, home)
	scanned(t, dir, 10, archive, home)
	scanned(t, dir, 20, home, archive)
	scanned(t, dir, 300, home)
	third := scanned(t, dir, 250, home)
	scanned(t, dir, 400, home)
	current := scanned(t, dir, 1, home)
	if _, err := SetPin(dir, pinned, true); err != nil {
		t.Fatal(err)
	}
	used, err := Usage(dir)
	if err != nil {
		t.Fatal(err)
	}
	size := used / 9
	for name, tc := range map[string]struct {
		budget int64
		want   []string
	}{
		"no limit":        {0, nil},
		"exactly full":    {used, nil},
		"one byte over":   {used - 1, []string{first}},
		"over by two":     {used - size - size/2, []string{first, second}},
		"far over budget": {1, []string{first, second, third}},
	} {
		p, err := Preview(dir, tc.budget)
		if err != nil || !slices.Equal(deletes(p), tc.want) || (p.Code == "") != (tc.want == nil) || p.Used != used {
			t.Errorf("%s: %q, code %q, used %d, %v, want %q", name, deletes(p), p.Code, p.Used, err, tc.want)
		}
	}
	if !exists(current) {
		t.Error("a preview deleted the current scan")
	}
}

func TestPrune_StopsBetweenScans(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for i := range 5 {
		paths = append(paths, scanned(t, dir, int64(i+1), "/home/me"))
	}
	p, err := Preview(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := index.Open(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	p, deleted, err := Prune(goneContext{t.Context(), paths[0]}, dir, 1, p.Code)
	if deleted != 1 || len(p.Delete) != 3 || !errors.Is(err, context.Canceled) {
		t.Errorf("deleted %d of %d, %v", deleted, len(p.Delete), err)
	}
	if !Pruned(paths[0]) || !exists(paths[1]) || exists(summaryPath(paths[1])) {
		t.Error("a scan is neither whole nor pruned")
	}
	files, err := viewer.Children(t.Context(), 1, index.BySize, 0, 10)
	if err := errors.Join(err, viewer.Close()); err != nil || len(files) != 1 {
		t.Errorf("a viewer that had it open reads %v, %v", files, err)
	}
}

// goneContext is cancelled once path is gone.
type goneContext struct {
	context.Context
	path string
}

func (c goneContext) Err() error {
	if !exists(c.path) {
		return context.Canceled
	}
	return nil
}

func TestPrune_ListsAgainWithTheLock(t *testing.T) {
	dir := t.TempDir()
	oldest := scanned(t, dir, 1, "/home/me")
	scanned(t, dir, 2, "/home/me")
	scanned(t, dir, 3, "/home/me")
	p, err := Preview(dir, 1)
	if err != nil || len(p.Delete) != 1 {
		t.Fatal(p, err)
	}
	unlock, err := index.LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := Prune(t.Context(), dir, 1, p.Code)
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	err = os.WriteFile(marker(oldest), nil, 0o600)
	unlock()
	if pruned := <-done; err != nil || !errors.Is(pruned, ErrCode) || !exists(oldest) {
		t.Errorf("%v, %v", err, pruned)
	}
}

func TestRemove_ChecksAgainJustBefore(t *testing.T) {
	for name, change := range map[string]func(dir, path string) error{
		"pinned":         func(_, path string) error { return os.WriteFile(marker(path), nil, 0o600) },
		"strange marker": func(_, path string) error { return os.Mkdir(marker(path), 0o700) },
		"replaced":       func(_, path string) error { return os.WriteFile(path, []byte("mine"), 0o600) },
		"another scan":   func(_, path string) error { return os.Rename(scanned(t, t.TempDir(), 1, "/home/me"), path) },
		"now a link": func(dir, path string) error {
			return errors.Join(os.Rename(path, dir+"/kept"), os.Symlink(dir+"/kept", path))
		},
		"current by another link": func(dir, path string) error {
			return errors.Join(os.Remove(dir+"/current.db"), os.Symlink(path, dir+"/current.db"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := scanned(t, dir, 1, "/home/me")
			scanned(t, dir, 2, "/home/me")
			scans, err := List(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := change(dir, path); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := remove(t.Context(), dir, scans[1]); err == nil {
				t.Error("it was deleted")
			}
			if after, err := os.ReadFile(path); err != nil || !slices.Equal(before, after) {
				t.Errorf("it changed: %v", err)
			}
		})
	}
}

func TestPrune_FinishesAnInterruptedRun(t *testing.T) {
	dir := t.TempDir()
	oldest := scanned(t, dir, 1, "/home/me", "/mnt/archive")
	scanned(t, dir, 2, "/home/me", "/mnt/archive")
	scanned(t, dir, 3, "/home/me", "/mnt/archive")
	scans, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := summarize(scans[2]); err != nil {
		t.Fatal(err)
	}
	if all, err := All(dir); err != nil || len(all) != 3 || all[2].Pruned || Pruned(oldest) {
		t.Errorf("the summary hides the index: %+v, %v", all, err)
	}
	r, err := index.Open(oldest)
	if err != nil {
		t.Fatal(err)
	}
	want := r.Summary()
	if err := errors.Join(r.Classify(t.Context(), index.Classification{}, nil, []index.Tag{{Dir: 1, Kind: index.ToolCache, Rule: "x"}}), r.Close()); err != nil {
		t.Fatal(err)
	}

	p, err := Preview(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, deleted, err := Prune(t.Context(), dir, 1, p.Code); deleted != 1 || err != nil {
		t.Fatal(deleted, err)
	}
	all, err := All(dir)
	if err != nil || len(all) != 3 || !all[2].Pruned || all[2].Path != oldest || !reflect.DeepEqual(all[2].Summary, want) {
		t.Errorf("listed %+v, %v, want the summary %+v", all, err, want)
	}
	if left, err := filepath.Glob(filepath.Join(dir, ".summary-*")); err != nil || len(left) != 0 {
		t.Errorf("left behind: %q, %v", left, err)
	}
}

// The files outlive the diskmap that wrote them, so their fields must not change.
func TestReadSummary_Format(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index-1.db")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(summaryPath(path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const saved = `{"format": 1, "scan": {"id": "A", "source": "walk", "roots": ["/home/me"], "started_at": "2026-01-02T08:00:00Z",
		"finished_at": "2026-01-02T08:55:00Z", "dirs": 2, "files": 3, "allocated": 4, "scope": {"exclude": ["/home/me/x"], "one_filesystem": true},
		"missing": {"excluded": 1}}}`
	write(saved)
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	want := summary{1, index.Summary{ID: "A", Source: "walk", Roots: []string{"/home/me"}, StartedAt: at, FinishedAt: at.Add(55 * time.Minute).Local(),
		Dirs: 2, Files: 3, Allocated: 4, Scope: &index.Scope{Exclude: []string{"/home/me/x"}, OneFilesystem: true},
		Missing: map[index.Reason]int64{index.Excluded: 1}}}
	if got, err := readSummary(path); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v, %v, want %+v", got, err, want)
	}
	for data, want := range map[string]string{
		"mine": "is not a summary of a scan",
		strings.Replace(saved, `["/home/me"]`, `[]`, 1):         "is not a summary of a scan: it has no scanned folders",
		strings.Replace(saved, `"format": 1`, `"format": 2`, 1): "has format 2, and this diskmap reads format 1",
	} {
		write(data)
		if got, err := readSummary(path); err == nil || !strings.Contains(err.Error(), want) || !reflect.DeepEqual(got.Scan, index.Summary{}) && want[0] == 'i' {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if _, err := readSummary(path + "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
}

func TestAll_HugeSummary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index-20200101-000000.000.db")
	f, err := os.Create(summaryPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Truncate(maxSummary+1), f.Close()); err != nil {
		t.Fatal(err)
	}
	all, err := All(dir)
	if err != nil || len(all) != 1 || all[0].Err == nil || !strings.HasSuffix(all[0].Err.Error(), " is too large to be a summary of a scan") {
		t.Errorf("listed %+v, %v", all, err)
	}
}

func TestPreview_IgnoresTheOrderOfRoots(t *testing.T) {
	dir := t.TempDir()
	oldest := scanned(t, dir, 1, "/mnt/archive", "/home/me")
	scanned(t, dir, 2, "/home/me", "/mnt/archive")
	scanned(t, dir, 3, "/mnt/archive", "/home/me")
	if p, err := Preview(dir, 1); err != nil || !slices.Equal(deletes(p), []string{oldest}) {
		t.Errorf("%q, %v, want %q", deletes(p), err, oldest)
	}
}

func TestPreview_SkipsWhatIsNoScanOfItsOwn(t *testing.T) {
	dir := t.TempDir()
	oldest := scanned(t, dir, 1, "/home/me")
	scanned(t, dir, 2, "/home/me")
	newest := scanned(t, dir, 3, "/home/me")
	for from, name := range map[string]string{oldest: "index-before-upgrade.db", newest: "index-newest copy.db"} {
		data, err := os.ReadFile(from)
		if err := errors.Join(err, os.WriteFile(filepath.Join(dir, name), data, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	// Three, or else they could stay as the newest two that have no known folders.
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, "index-20000101-00000"+string(rune('0'+i))+".000.db"), []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := Preview(dir, 1); err != nil || !slices.Equal(deletes(p), []string{oldest}) {
		t.Errorf("%q, %v, want only %q", deletes(p), err, oldest)
	}
}

func TestPrune_CodeIsForExactlyTheListedScans(t *testing.T) {
	for name, change := range map[string]func(dir, path string) error{
		"the next one listed": func(dir, path string) error {
			_, err := SetPin(dir, path, true)
			return err
		},
		"another name": func(dir, path string) error { return os.Rename(path, dir+"/index-20000101-000000.000.db") },
		"another scan": func(_, path string) error { return os.Rename(scanned(t, t.TempDir(), 1, "/home/me"), path) },
		"another size": func(_, path string) error {
			r, err := index.Open(path)
			if err != nil {
				return err
			}
			return errors.Join(r.Classify(t.Context(), index.Classification{}, nil, nil), r.Close())
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			oldest := scanned(t, dir, 1, "/home/me")
			for i := range 3 {
				scanned(t, dir, int64(i+2), "/home/me")
			}
			used, err := Usage(dir)
			if err != nil {
				t.Fatal(err)
			}
			budget := used - 1 // asks for one scan
			before, err := Preview(dir, budget)
			if err != nil || !slices.Equal(deletes(before), []string{oldest}) {
				t.Fatal(deletes(before), err)
			}
			if err := change(dir, oldest); err != nil {
				t.Fatal(err)
			}
			now, deleted, err := Prune(t.Context(), dir, budget, before.Code)
			if !errors.Is(err, ErrCode) || deleted != 0 || len(now.Delete) != 1 || now.Code == before.Code {
				t.Fatalf("deleted %d of %q, %v", deleted, deletes(now), err)
			}
			if same := now.Size == before.Size; same != (name != "another size") {
				t.Errorf("the size was %d and is %d", before.Size, now.Size)
			}
			if !exists(now.Delete[0].Path) {
				t.Error("it was deleted")
			}
		})
	}
}

func TestPrune_WithoutASummary(t *testing.T) {
	for name, scan := range map[string]func(dir string) string{
		"no folders":         func(dir string) string { return scanned(t, dir, -1) },
		"an impossible time": func(dir string) string { return scanned(t, dir, -1<<50, "/home/me") },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bad := scan(dir)
			roots := []string{"/home/me"}
			if name == "no folders" {
				roots = nil
			}
			next := scanned(t, dir, 1, "/home/me")
			for i := range 2 {
				scanned(t, dir, int64(i+2), roots...)
				scanned(t, dir, int64(i+2), "/home/me")
			}
			p, err := Preview(dir, 1)
			if err != nil || p.Delete[0].Path != bad {
				t.Fatal(deletes(p), err)
			}
			_, deleted, err := Prune(t.Context(), dir, 1, p.Code)
			want := regexp.MustCompile("^" + filepath.Base(bad) + " was not deleted: .* To go on with the other scans, pin this one: diskmap pin " + filepath.Base(bad) + "$")
			if deleted != 0 || err == nil || !want.MatchString(err.Error()) || !exists(bad) || exists(summaryPath(bad)) {
				t.Fatalf("deleted %d, %v", deleted, err)
			}
			if _, err := SetPin(dir, bad, true); err != nil {
				t.Fatal(err)
			}
			if p, err = Preview(dir, 1); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Prune(t.Context(), dir, 1, p.Code); err != nil || !Pruned(next) || !exists(bad) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestPreview_UnknownCurrentScan(t *testing.T) {
	dir := t.TempDir()
	for i := range 3 {
		scanned(t, dir, int64(i+1), "/home/me")
	}
	link := filepath.Join(dir, "current.db")
	if err := errors.Join(os.Remove(link), os.Symlink("current.db", link)); err != nil {
		t.Fatal(err)
	}
	if p, err := Preview(dir, 1); err == nil || !strings.HasPrefix(err.Error(), "nothing can be deleted, because it isn't known which scan is the current one: stat "+link) || p.Code != "" {
		t.Errorf("code %q, %v", p.Code, err)
	}
	if _, err := Preview(dir, 1<<30); err != nil {
		t.Errorf("within the budget: %v", err)
	}
}

func TestPreview_KeepsTheNewestScansOfADestinationToo(t *testing.T) {
	dir := t.TempDir()
	const archive = "/mnt/archive"
	listed := func(end int64) string {
		t.Helper()
		time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
		w, err := index.Create(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.AddDir(index.Dir{ID: 1, Name: archive}); err != nil {
			t.Fatal(err)
		}
		res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{archive}, FinishedAt: end, Destination: "nas", VolumeUUID: "U-1"})
		if err != nil {
			t.Fatal(err)
		}
		return res.Path
	}
	current := scanned(t, dir, 5, "/home/me") // the oldest of its folders, and current until the next one
	oldest := listed(1)
	scanned(t, dir, 20, "/home/me")
	listed(100)
	scanned(t, dir, 30, "/home/me")
	listed(200) // the newest of all scans
	p, err := Preview(dir, 1)
	if err != nil || !slices.Equal(deletes(p), []string{oldest, current}) {
		t.Fatalf("%q, %v, want %q and %q", deletes(p), err, oldest, current)
	}
	if _, n, err := Prune(t.Context(), dir, 1, p.Code); err != nil || n != 2 {
		t.Fatalf("deleted %d, %v", n, err)
	}
	scans, err := All(dir)
	i := slices.IndexFunc(scans, func(s Scan) bool { return s.Path == oldest })
	if err != nil || i < 0 || !scans[i].Pruned || scans[i].Summary.Destination != "nas" || scans[i].Summary.VolumeUUID != "U-1" {
		t.Errorf("%+v, %v", scans, err)
	}
}

func TestPreview_KeepsDestinationsAtTheSamePathApart(t *testing.T) {
	dir := t.TempDir()
	add := func(name string, end int64) string {
		t.Helper()
		time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
		w, err := index.Create(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.AddDir(index.Dir{ID: 1, Name: "/mnt/backup"}); err != nil {
			t.Fatal(err)
		}
		res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/mnt/backup"}, FinishedAt: end, Destination: name})
		if err != nil {
			t.Fatal(err)
		}
		return res.Path
	}
	add("", 5)
	add("odd", 10)
	oldest := add("even", 20)
	add("even", 30)
	add("even", 40)
	scanned(t, dir, 50, "/home/me")
	if p, err := Preview(dir, 1); err != nil || !slices.Equal(deletes(p), []string{oldest}) {
		t.Errorf("%q, %v, want %q", deletes(p), err, oldest)
	}
}
