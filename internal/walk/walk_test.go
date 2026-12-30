package walk

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/memstats"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// tempDir returns a temporary folder without symlinks in its path.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return dir
}

// tree creates files, and folders where a name ends in a slash.
func tree(t *testing.T, names ...string) string {
	t.Helper()
	root := tempDir(t)
	for _, name := range names {
		path := filepath.Join(root, name)
		if strings.HasSuffix(name, "/") {
			must(t, os.MkdirAll(path, 0o755))
			continue
		}
		must(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must(t, os.WriteFile(path, []byte(name), 0o600))
	}
	return root
}

func scan(t *testing.T, req Request) index.Built {
	t.Helper()
	if req.DataDir == "" {
		req.DataDir = t.TempDir()
	}
	res, err := Scan(t.Context(), req, nil)
	must(t, err)
	return res
}

func open(t *testing.T, path string) *index.Reader {
	t.Helper()
	r, err := index.Open(path)
	must(t, err)
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// entries returns everything in an index by its full path.
func entries(t *testing.T, path string) map[string]index.Entry {
	t.Helper()
	r := open(t, path)
	all := map[string]index.Entry{}
	var add func(dir int64, parent string)
	add = func(dir int64, parent string) {
		for offset := 0; ; offset += index.MaxPage {
			page, err := r.Children(t.Context(), dir, index.ByName, offset, index.MaxPage)
			must(t, err)
			for _, e := range page {
				full := e.Name
				if parent != "" {
					full = parent + "/" + e.Name
				}
				if _, twice := all[full]; twice {
					t.Errorf("%s is in the index twice", full)
				}
				all[full] = e
				if e.Dir != 0 {
					add(e.Dir, full)
				}
			}
			if len(page) < index.MaxPage {
				return
			}
		}
	}
	add(0, "")
	return all
}

// paths returns what the index has below root, sorted, with a slash after folders.
func paths(t *testing.T, res index.Built, root string) (names []string) {
	t.Helper()
	for path, e := range entries(t, res.Path) {
		name, below := strings.CutPrefix(path, root+"/")
		if !below {
			continue
		}
		if e.Dir != 0 {
			name += "/"
		}
		if e.Missing != "" {
			name += " " + string(e.Missing)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func asUser(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
}

// contents maps each name in a data folder to its data or link target.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	list, err := os.ReadDir(dir)
	must(t, err)
	found := map[string]string{}
	for _, e := range list {
		path := filepath.Join(dir, e.Name())
		if to, err := os.Readlink(path); err == nil {
			found[e.Name()] = to
			continue
		}
		data, err := os.ReadFile(path)
		must(t, err)
		found[e.Name()] = string(data)
	}
	return found
}

func TestScan_MatchesAnIndependentCount(t *testing.T) {
	root := tree(t, "a/b/c/deep", "a/x", "z/", "top")
	smallQueue(t)
	for i := range 300 {
		must(t, os.MkdirAll(filepath.Join(root, "wide", fmt.Sprint(i), "in"), 0o755))
	}
	for i := range 2*batch + 7 {
		must(t, os.WriteFile(filepath.Join(root, "z", fmt.Sprint("f", i)), make([]byte, i), 0o600))
	}
	must(t, os.Link(filepath.Join(root, "a/x"), filepath.Join(root, "z/hard")))
	must(t, os.Symlink("..", filepath.Join(root, "a/b/loop")))
	must(t, os.Symlink(root, filepath.Join(root, "self")))
	must(t, os.Symlink("nowhere", filepath.Join(root, "dangling")))
	must(t, unix.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	if err := os.WriteFile(filepath.Join(root, "raw\xff"), nil, 0o600); err != nil && runtime.GOOS == "linux" {
		t.Fatal(err)
	}

	res := scan(t, Request{Roots: []string{root}, OneFilesystem: true})
	got := entries(t, res.Path)
	var dirs, files, allocated int64
	inodes := map[uint64]bool{}
	must(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		must(t, err)
		e, ok := got[path]
		if !ok || (e.Dir != 0) != d.IsDir() {
			t.Errorf("%q: found %v, as %+v", path, ok, e)
		}
		delete(got, path)
		if d.IsDir() {
			dirs++
			return nil
		}
		files++
		var st unix.Stat_t
		must(t, unix.Lstat(path, &st))
		if e.Size != st.Size || e.Allocated != st.Blocks*512 || e.Mtime.Unix() != st.Mtim.Sec {
			t.Errorf("%q is %+v, want %+v", path, e, st)
		}
		if !inodes[st.Ino] {
			allocated += st.Blocks * 512
		}
		inodes[st.Ino] = true
		return nil
	}))
	for path := range got {
		t.Errorf("%q is only in the index", path)
	}
	if res.Dirs != dirs || res.Files != files || res.Allocated != allocated || res.Warnings != 0 {
		t.Errorf("result %+v, want %d folders, %d files, %d allocated", res, dirs, files, allocated)
	}
	s := open(t, res.Path).Summary()
	if s.Source != "walk" || s.StartedAt.IsZero() || s.FinishedAt.Before(s.StartedAt) || len(s.Missing) != 0 {
		t.Errorf("summary = %+v", s)
	}
}

func TestScan_MarksWhatCannotBeRead(t *testing.T) {
	asUser(t)
	root := tree(t, "ok/f", "closed/hidden", "names-only/hidden")
	must(t, os.Chmod(filepath.Join(root, "closed"), 0))
	must(t, os.Chmod(filepath.Join(root, "names-only"), 0o400)) // lists names, but not their details
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(root, "closed"), 0o700)
		_ = os.Chmod(filepath.Join(root, "names-only"), 0o700)
	})
	res := scan(t, Request{Roots: []string{root}})
	want := []string{"closed/ unreadable", "names-only/ unreadable", "ok/", "ok/f"}
	if got := paths(t, res, root); !slices.Equal(got, want) {
		t.Errorf("index has %q, want %q", got, want)
	}
	if res.Warnings != 2 || len(res.Unreadable) != 2 || !strings.Contains(res.Unreadable[0], `closed": permission denied`) {
		t.Errorf("result = %+v", res)
	}
	if n := open(t, res.Path).Summary().Missing[index.Unreadable]; n != 2 {
		t.Errorf("%d unreadable folders in the summary, want 2", n)
	}
}

func TestWorse(t *testing.T) {
	for _, tc := range []struct{ first, next, want error }{
		{nil, unix.EACCES, unix.EACCES},
		{unix.EACCES, unix.EIO, unix.EIO},
		{unix.EIO, unix.EACCES, unix.EIO},
		{unix.EIO, unix.ENOTDIR, unix.EIO},
		{unix.EACCES, unix.EPERM, unix.EACCES},
		{unix.EACCES, unix.ENOTDIR, unix.EACCES}, // else a warning would turn into a folder that disappeared
	} {
		if got := worse(tc.first, tc.next); got != tc.want {
			t.Errorf("worse(%v, %v) = %v", tc.first, tc.next, got)
		}
	}
}

func TestScan_UnusableRootIsAnError(t *testing.T) {
	root := tree(t, "file", "closed/f", "names-only/f")
	data := t.TempDir()
	roots := []string{"file", "missing", "file/below"}
	if os.Geteuid() != 0 {
		for name, mode := range map[string]fs.FileMode{"closed": 0, "names-only": 0o400} {
			must(t, os.Chmod(filepath.Join(root, name), mode))
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, name), 0o700) })
			roots = append(roots, name)
		}
	}
	for _, name := range roots {
		if _, err := Scan(t.Context(), Request{Roots: []string{filepath.Join(root, name)}, DataDir: data}, nil); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := Scan(t.Context(), Request{DataDir: data}, nil); err == nil {
		t.Error("a scan of nothing was accepted")
	}
	if left := contents(t, data); len(left) != 0 {
		t.Errorf("left behind: %v", slices.Collect(maps.Keys(left)))
	}
}

func TestScan_Exclusions(t *testing.T) {
	root := tree(t, "a/b/f", "a/bc/f", "a/file", "a/file2", "real/f")
	link := filepath.Join(tempDir(t), "link")
	must(t, os.Symlink(root, link))
	must(t, os.Symlink("real", filepath.Join(root, "alias")))
	all := []string{"a/", "a/b/", "a/b/f", "a/bc/", "a/bc/f", "a/file", "a/file2", "alias", "real/", "real/f"}
	without := func(remove []string, add ...string) []string {
		left := slices.DeleteFunc(slices.Clone(all), func(s string) bool { return slices.Contains(remove, s) })
		return slices.Sorted(slices.Values(append(left, add...)))
	}
	b := without([]string{"a/b/", "a/b/f"}, "a/b/ excluded")
	for name, tc := range map[string]struct {
		root, exclude string
		want          []string
	}{
		"whole names only":       {root, root + "/a/b", b},
		"through a link":         {root, link + "/a/b", b},
		"root through a link":    {link, root + "/a/b", b},
		"untidy path":            {root, root + "/real/../a//b/", b},
		"a link to a folder":     {root, root + "/alias", without([]string{"real/", "real/f"}, "real/ excluded")},
		"a file":                 {root, root + "/a/file", without([]string{"a/", "a/file"}, "a/ excluded-files")},
		"missing":                {root, root + "/a/none/deeper", all},
		"a name below a file":    {root, root + "/a/file/x", all},
		"other folder, same end": {root, "/a/b", all},
	} {
		t.Run(name, func(t *testing.T) {
			res := scan(t, Request{Roots: []string{tc.root}, Exclude: []string{tc.exclude}, OneFilesystem: true})
			if got := paths(t, res, root); !slices.Equal(got, tc.want) {
				t.Errorf("index has %q, want %q", got, tc.want)
			}
			s := open(t, res.Path).Summary()
			if s.Scope == nil || len(s.Scope.Exclude) != 1 || !s.Scope.OneFilesystem || !slices.Equal(s.Roots, []string{root}) {
				t.Errorf("summary = %+v, scope %+v", s, s.Scope)
			}
		})
	}
}

func TestCheck_Roots(t *testing.T) {
	root := tree(t, "a/b/", "a2/")
	link := filepath.Join(tempDir(t), "link")
	must(t, os.Symlink(root+"/a", link))
	a, b, a2 := root+"/a", root+"/a/b", root+"/a2"
	for name, tc := range map[string]struct {
		roots, exclude, want []string
	}{
		"separate":            {[]string{a, a2}, nil, []string{a, a2}},
		"repeated":            {[]string{a, a + "/", link, a2}, nil, []string{a, a2}},
		"inner after outer":   {[]string{a, b}, nil, nil},
		"outer after inner":   {[]string{b, a}, nil, nil},
		"inner through link":  {[]string{a, link + "/b"}, nil, nil},
		"excluded":            {[]string{a}, []string{link}, nil},
		"in an excluded one":  {[]string{b}, []string{a}, nil},
		"next to an excluded": {[]string{a2}, []string{a}, []string{a2}},
	} {
		for _, one := range []bool{true, false} {
			req, err := Check(Request{Roots: tc.roots, Exclude: tc.exclude, OneFilesystem: one})
			if (err != nil) != (tc.want == nil) || err == nil && !slices.Equal(req.Roots, tc.want) {
				t.Errorf("%s: roots %q, %v, want %q", name, req.Roots, err, tc.want)
			}
		}
	}
}

func TestSkip_FoldersOnOtherFilesystems(t *testing.T) {
	d := folder{path: "/none", root: "/none", id: fileID{1, 2}}
	same, other := folder{path: "sub", id: fileID{1, 3}}, folder{path: "sub", id: fileID{9, 3}}
	for _, tc := range []struct {
		sub  folder
		one  bool
		want index.Reason
	}{{same, true, ""}, {same, false, ""}, {other, false, ""}, {other, true, index.OtherFilesystem}} {
		k := &walker{plan: &plan{Request: Request{OneFilesystem: tc.one}}}
		if got := k.skip(d, tc.sub, &unix.Stat_t{}, false); got != tc.want {
			t.Errorf("device %d, one filesystem %v: %q, want %q", tc.sub.id.dev, tc.one, got, tc.want)
		}
	}
}

func TestScan_LeavesOutOnlyItsOwnUnfinishedIndex(t *testing.T) {
	root := tree(t, "data/", "f")
	req := Request{Roots: []string{root}, DataDir: root + "/data"}
	const abandoned = "data/index-20200101-000000.000.db.partial"
	must(t, os.WriteFile(filepath.Join(root, abandoned), nil, 0o600))
	first := scan(t, req)
	if got, want := paths(t, first, root), []string{"data/", abandoned, "f"}; !slices.Equal(got, want) {
		t.Errorf("index has %q, want %q", got, want)
	}
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	second := scan(t, req)
	want := []string{"data/", "data/current.db", abandoned, "data/" + filepath.Base(first.Path), "f"}
	slices.Sort(want)
	if got := paths(t, second, root); !slices.Equal(got, want) {
		t.Errorf("index has %q, want %q", got, want)
	}
}

func TestScan_PathLongerThanTheSystemAllows(t *testing.T) {
	root := tempDir(t)
	r, err := os.OpenRoot(root)
	must(t, err)
	defer func() { _ = r.Close() }()
	name := strings.Repeat("d", 200)
	levels := unix.PathMax/len(name) + 3
	deep := strings.TrimSuffix(strings.Repeat(name+"/", levels), "/")
	must(t, r.MkdirAll(deep, 0o755))
	must(t, r.WriteFile(deep+"/f", []byte("x"), 0o600))
	res := scan(t, Request{Roots: []string{root}})
	if _, found := entries(t, res.Path)[root+"/"+deep+"/f"]; !found || res.Warnings != 0 || res.Dirs != int64(levels)+1 {
		t.Errorf("found the file: %v, result %+v", found, res)
	}
}

// hooked calls a function before each row.
type hooked struct {
	*index.Writer
	dir  func(index.Dir) error
	file func(index.File) error
}

func (h hooked) AddDir(d index.Dir) error {
	if h.dir != nil {
		if err := h.dir(d); err != nil {
			return err
		}
	}
	return h.Writer.AddDir(d)
}

func (h hooked) AddFile(f index.File) error {
	if h.file != nil {
		if err := h.file(f); err != nil {
			return err
		}
	}
	return h.Writer.AddFile(f)
}

// scanHooked is Scan with a hooked writer. It fails the test instead of hanging.
func scanHooked(t *testing.T, ctx context.Context, req Request, h hooked, progress func(index.Progress)) (index.Built, error) {
	t.Helper()
	p, err := check(req)
	must(t, err)
	type result struct {
		res index.Built
		err error
	}
	done := make(chan result, 1)
	go func() {
		var c index.Counts
		res, err := index.Build(ctx, req.DataDir, &c, progress, func(w *index.Writer) (index.Scan, error) {
			h.Writer = w
			s, _, err := p.run(ctx, h, &c)
			return s, err
		})
		done <- result{res, err}
	}()
	select {
	case r := <-done:
		return r.res, r.err
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock: the scan never returned")
		panic("unreachable")
	}
}

// smallQueue makes workers walk most folders themselves instead of queueing them.
func smallQueue(t *testing.T) {
	t.Helper()
	before := queued
	queued = 1
	t.Cleanup(func() { queued = before })
}

// many creates enough folders to keep every worker queueing more, with 3000 files in all.
func many(t *testing.T) string {
	t.Helper()
	smallQueue(t)
	root := tempDir(t)
	for i := range 1000 {
		dir := filepath.Join(root, fmt.Sprint(i%100), fmt.Sprint(i))
		must(t, os.MkdirAll(dir, 0o755))
		for j := range 3 {
			must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(j)), nil, 0o600))
		}
	}
	return root
}

func TestScan_FailureKeepsTheEarlierIndex(t *testing.T) {
	root, broken := many(t), errors.New("disk full")
	for name, tc := range map[string]struct {
		file func(cancel func(), n int64) error
		want error
	}{
		"the writer fails": {func(_ func(), n int64) error {
			if n > 500 {
				return broken
			}
			return nil
		}, broken},
		"cancelled while the writer is stuck": {func() func(cancel func(), n int64) error {
			stuck := make(chan struct{})
			return func(cancel func(), n int64) error {
				if n == 500 {
					cancel()
					time.Sleep(20 * time.Millisecond) // the others wait at their next row
					close(stuck)
				} else if n > 500 {
					<-stuck
				}
				return nil
			}
		}(), context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			scan(t, Request{Roots: []string{tree(t, "f")}, DataDir: data})
			before := contents(t, data)
			time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var n atomic.Int64
			_, err := scanHooked(t, ctx, Request{Roots: []string{root}, DataDir: data}, hooked{
				file: func(index.File) error { return tc.file(cancel, n.Add(1)) },
			}, func(p index.Progress) {
				if p.Phase != index.Reading {
					t.Errorf("reported %s", p.Phase)
				}
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			// Each worker may send the row it is at, but not go on.
			if sent := n.Load(); sent > 500+int64(4*runtime.GOMAXPROCS(0)+8) {
				t.Errorf("%d files sent after the end", sent-500)
			}
			if !maps.Equal(contents(t, data), before) {
				t.Error("data_dir changed")
			}
		})
	}
}

func TestScan_CancelStopsInTheMiddleOfAFolder(t *testing.T) {
	root := tempDir(t)
	for i := range batch / 2 {
		must(t, os.WriteFile(filepath.Join(root, fmt.Sprint(i)), nil, 0o600))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sent := 0
	_, err := scanHooked(t, ctx, Request{Roots: []string{root}, DataDir: t.TempDir()}, hooked{file: func(index.File) error {
		if sent++; sent == 10 {
			cancel()
		}
		return nil
	}}, nil)
	if !errors.Is(err, context.Canceled) || sent != 10 {
		t.Errorf("err = %v after %d files, want 10", err, sent)
	}
}

func TestScan_CancelOnceFinalizingIsTooLate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := Scan(ctx, Request{Roots: []string{tree(t, "f")}, DataDir: t.TempDir()}, func(p index.Progress) {
		if p.Phase == index.Finalizing {
			cancel()
		}
	})
	if err != nil || ctx.Err() == nil || res.Files != 1 {
		t.Errorf("result %+v, %v", res, err)
	}
}

func TestScan_WalksOnDuringASlowCallback(t *testing.T) {
	root := many(t)
	called, walked := make(chan struct{}), make(chan struct{})
	var files atomic.Int64
	calls := 0
	_, err := scanHooked(t, t.Context(), Request{Roots: []string{root}, DataDir: t.TempDir()}, hooked{file: func(index.File) error {
		switch files.Add(1) {
		case 1:
			select {
			case <-called:
			case <-time.After(10 * time.Second):
				t.Error("the callback waited for the walk")
			}
		case 3000:
			close(walked)
		}
		return nil
	}}, func(index.Progress) {
		if calls++; calls == 1 {
			close(called)
			select {
			case <-walked:
			case <-time.After(10 * time.Second):
				t.Error("the walk waited for the callback")
			}
		}
	})
	must(t, err)
}

func TestScan_ChangesDuringTheWalk(t *testing.T) {
	root := tree(t, "gone/f", "swapped/f", "stays/f")
	elsewhere := tree(t, "secret")
	res, err := scanHooked(t, t.Context(), Request{Roots: []string{root}, DataDir: t.TempDir()}, hooked{dir: func(d index.Dir) error {
		path := filepath.Join(root, d.Name)
		switch d.Name {
		case "gone":
			return os.RemoveAll(path)
		case "swapped":
			return errors.Join(os.RemoveAll(path), os.Symlink(elsewhere, path))
		}
		return nil
	}}, nil)
	must(t, err)
	want := []string{"gone/ vanished", "stays/", "stays/f", "swapped/ vanished"}
	if got := paths(t, res, root); !slices.Equal(got, want) || res.Warnings != 0 {
		t.Errorf("index has %q with %d warnings, want %q", got, res.Warnings, want)
	}
}

func TestScan_FilesThatVanishAreLeftOut(t *testing.T) {
	root := tree(t, "a", "b", "c")
	var once sync.Once
	var kept string
	res, err := scanHooked(t, t.Context(), Request{Roots: []string{root}, DataDir: t.TempDir()}, hooked{file: func(f index.File) error {
		var err error
		once.Do(func() {
			kept = f.Name
			for _, name := range []string{"a", "b", "c"} {
				if name != kept {
					err = errors.Join(err, os.Remove(filepath.Join(root, name)))
				}
			}
		})
		return err
	}}, nil)
	must(t, err)
	if got := paths(t, res, root); !slices.Equal(got, []string{kept}) || res.Warnings != 0 {
		t.Errorf("index has %q with %d warnings, want %q", got, res.Warnings, kept)
	}
}

// A disconnected drive must not look like a drive on which everything was deleted.
func TestScan_RootThatDisappearsIsAnError(t *testing.T) {
	root := filepath.Join(tree(t, "drive/a/f"), "drive")
	data := t.TempDir()
	_, err := scanHooked(t, t.Context(), Request{Roots: []string{root}, DataDir: data}, hooked{dir: func(d index.Dir) error {
		if d.Name == "a" {
			return os.Rename(root, root+"-away")
		}
		return nil
	}}, nil)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v", err)
	}
	if left := contents(t, data); len(left) != 0 {
		t.Errorf("left behind: %v", slices.Collect(maps.Keys(left)))
	}
}

// A queued folder is opened by its path, which can lead somewhere else by then.
func TestScan_FolderReplacedWhileQueued(t *testing.T) {
	elsewhere := tree(t, "b/secret")
	for name, tc := range map[string]struct {
		at      string // replaced when this folder is sent
		replace func(root string) error
		want    []string
	}{
		"a folder above it becomes a link": {"b", func(root string) error {
			return errors.Join(os.Rename(root+"/a", root+"/../moved"), os.Symlink(elsewhere, root+"/a"))
		}, []string{"a/", "a/b/ vanished"}},
		"its drive is unmounted": {"a", func(root string) error {
			return errors.Join(os.Rename(root+"/a", root+"/../moved"), os.Mkdir(root+"/a", 0o755))
		}, []string{"a/ vanished"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(tree(t, "root/a/b/f"), "root")
			res, err := scanHooked(t, t.Context(), Request{Roots: []string{root}, DataDir: t.TempDir()}, hooked{dir: func(d index.Dir) error {
				if d.Name == tc.at {
					return tc.replace(root)
				}
				return nil
			}}, nil)
			must(t, err)
			if got := paths(t, res, root); !slices.Equal(got, tc.want) {
				t.Errorf("index has %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScan_HardLinkInTwoRootsCountsOnce(t *testing.T) {
	root := tree(t, "x/", "y/")
	must(t, os.WriteFile(root+"/x/f", make([]byte, 1<<20), 0o600))
	must(t, os.Link(root+"/x/f", root+"/y/f"))
	whole := scan(t, Request{Roots: []string{root}})
	split := scan(t, Request{Roots: []string{root + "/x", root + "/y"}})
	if split.Allocated != whole.Allocated || open(t, split.Path).Summary().Allocated != whole.Allocated {
		t.Errorf("two roots have %d allocated, want %d", split.Allocated, whole.Allocated)
	}
}

func TestCheck_RefusesEmptyPaths(t *testing.T) {
	for _, req := range []Request{{Roots: []string{""}}, {Roots: []string{t.TempDir()}, Exclude: []string{""}}} {
		if _, err := Check(req); err == nil {
			t.Errorf("%+v was accepted", req)
		}
	}
}

// replacements are ways in which another folder can take the place of the one at path.
var replacements = map[string]func(path, other string) error{
	"a link":         func(path, other string) error { return os.Symlink(other, path) },
	"another folder": func(path, other string) error { return os.Rename(other, path) },
}

func TestScan_RefusesWhatWasReplacedAfterTheCheck(t *testing.T) {
	for _, target := range []string{"root", "data", "skip", ""} {
		for name, replace := range replacements {
			t.Run(target+" by "+name, func(t *testing.T) {
				dir := tree(t, "root/f", "data/", "skip/f", "other/secret")
				req, err := Check(Request{Roots: []string{dir + "/root"}, Exclude: []string{dir + "/skip"}, DataDir: dir + "/data"})
				must(t, err)
				if target == "" {
					_, err = Scan(t.Context(), req, nil)
					must(t, err)
					return
				}
				must(t, os.Rename(dir+"/"+target, dir+"/aside"))
				must(t, replace(dir+"/"+target, dir+"/other"))
				_, err = Scan(t.Context(), req, nil)
				// Another folder at the same excluded path is still what the user excluded.
				if allowed := target == "skip" && name == "another folder"; (err == nil) != allowed {
					t.Fatalf("err = %v", err)
				} else if allowed {
					return
				}
				if !strings.Contains(err.Error(), "replaced after the check") {
					t.Errorf("err = %v", err)
				}
				data := dir + "/data"
				if got := contents(t, data); target != "data" && len(got) != 0 || target == "data" && len(got) != 1 {
					t.Errorf("data folder has %q", got)
				}
			})
		}
	}
}

func TestScan_DataDirReplacedWhileStarting(t *testing.T) {
	dir := tree(t, "root/f", "data/")
	p, err := check(Request{Roots: []string{dir + "/root"}, DataDir: dir + "/data"})
	must(t, err)
	must(t, os.Rename(dir+"/data", dir+"/aside"))
	must(t, os.Mkdir(dir+"/data", 0o700))
	var c index.Counts
	_, err = index.Build(t.Context(), p.DataDir, &c, nil, func(w *index.Writer) (index.Scan, error) {
		s, _, err := p.run(t.Context(), w, &c)
		return s, err
	})
	if got := contents(t, dir+"/data"); err == nil || len(got) != 0 {
		t.Errorf("err = %v, data folder has %q", err, got)
	}
}

func TestScan_ExcludesAFileByAnyNameTheFilesystemAccepts(t *testing.T) {
	for _, spelled := range []string{"Private/KeepOut.txt", "Private/keepout.txt", "private/KeepOut.txt", "PRIVATE/KEEPOUT.TXT"} {
		t.Run(spelled, func(t *testing.T) {
			root := tree(t, "Private/KeepOut.txt", "Private/other")
			must(t, os.Link(root+"/Private/KeepOut.txt", root+"/Private/linked"))
			want := []string{"Private/ excluded-files", "Private/linked", "Private/other"}
			var st unix.Stat_t
			if lstat(filepath.Join(root, spelled), &st) != nil { // case-sensitive: this is another file
				want = []string{"Private/", "Private/KeepOut.txt", "Private/linked", "Private/other"}
			}
			req, err := Check(Request{Roots: []string{root}, Exclude: []string{filepath.Join(root, spelled)}, DataDir: t.TempDir()})
			must(t, err)
			res := scan(t, req)
			if got := paths(t, res, root); !slices.Equal(got, want) {
				t.Errorf("index has %q, want %q", got, want)
			}
		})
	}
}

func TestScan_ExcludeKeepsAFileThatDiffersOnlyInCase(t *testing.T) {
	root := tree(t, "a/file", "a/FILE")
	if entries, err := os.ReadDir(root + "/a"); err != nil || len(entries) != 2 {
		t.Skip("this filesystem is case-insensitive")
	}
	res := scan(t, Request{Roots: []string{root}, Exclude: []string{root + "/a/file"}})
	if got := paths(t, res, root); !slices.Equal(got, []string{"a/ excluded-files", "a/FILE"}) {
		t.Errorf("index has %q", got)
	}
}

func TestScan_ExcludedFolderRenamedAfterTheCheckStaysExcluded(t *testing.T) {
	root := tree(t, "skip/secret", "f")
	req, err := Check(Request{Roots: []string{root}, Exclude: []string{root + "/skip"}, DataDir: t.TempDir()})
	must(t, err)
	must(t, os.Rename(root+"/skip", root+"/moved"))
	res := scan(t, req)
	if got := paths(t, res, root); !slices.Equal(got, []string{"f", "moved/ excluded"}) {
		t.Errorf("index has %q", got)
	}
}

// The same accented letter can be one character or a letter with a combining accent.
func TestScan_ExcludesAFileByAnotherUnicodeSpelling(t *testing.T) {
	const listed, typed = "cafe\u0301", "caf\u00e9"
	root := tree(t, listed+"/"+listed, listed+"/other")
	var st unix.Stat_t
	if lstat(filepath.Join(root, typed, typed), &st) != nil {
		t.Skip("this filesystem tells the spellings apart")
	}
	for _, name := range []string{typed, "later"} { // the second one doesn't exist until the scan
		req := Request{Roots: []string{root}, Exclude: []string{filepath.Join(root, typed, name)}, DataDir: t.TempDir()}
		p, err := check(req)
		must(t, err)
		if name == "later" {
			must(t, os.WriteFile(filepath.Join(root, listed, name), nil, 0o600))
		}
		var c index.Counts
		res, err := index.Build(t.Context(), p.DataDir, &c, nil, func(w *index.Writer) (index.Scan, error) {
			s, _, err := p.run(t.Context(), w, &c)
			return s, err
		})
		must(t, err)
		want := []string{listed + "/ excluded-files", listed + "/" + listed, listed + "/other"}
		if name == typed {
			want = []string{listed + "/ excluded-files", listed + "/other"}
		}
		if got := paths(t, res, root); !slices.Equal(got, want) {
			t.Errorf("without %q, index has %+q, want %+q", name, got, want)
		}
	}

	must(t, os.Link(filepath.Join(root, listed, listed), filepath.Join(root, listed, "linked")))
	_, err := Check(Request{Roots: []string{root}, Exclude: []string{filepath.Join(root, typed, typed)}})
	if err == nil || !strings.Contains(err.Error(), `"cafe\u0301"`) {
		t.Errorf("err = %v, want the possible names", err)
	}
}

func TestReclaim_MatchesTheFilesystem(t *testing.T) {
	root := tree(t, "in/one", "in/sub/two", "out/kept", "out/target")
	must(t, os.WriteFile(root+"/out/target", make([]byte, 1<<20), 0o600))
	must(t, os.Link(root+"/in/one", root+"/in/sub/one"))
	must(t, os.Link(root+"/out/kept", root+"/in/kept"))
	must(t, os.Symlink(root+"/out/target", root+"/in/symlink"))
	must(t, os.WriteFile(root+"/in/sparse", nil, 0o600))
	must(t, os.Truncate(root+"/in/sparse", 1<<20))

	res := scan(t, Request{Roots: []string{root}})
	got, err := open(t, res.Path).Reclaim(t.Context(), []int64{entries(t, res.Path)[root+"/in"].Dir}, nil)
	must(t, err)

	var want index.Reclaim
	links := map[uint64]uint64{}
	thin := false
	must(t, filepath.WalkDir(root+"/in", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		var st unix.Stat_t
		must(t, unix.Lstat(path, &st))
		want.Files++
		links[st.Ino]++
		if links[st.Ino] == 1 {
			want.Apparent += st.Size
			want.Allocated += st.Blocks * 512
		}
		if links[st.Ino] == uint64(st.Nlink) {
			want.Reclaimable += st.Blocks * 512
		}
		thin = thin || st.Size > 4096 && st.Blocks*512 < st.Size
		return nil
	}))
	if thin {
		want.Causes = []index.Cause{index.CauseThin}
	}
	if want.Files != 6 || !reflect.DeepEqual(got, want) {
		t.Errorf("Reclaim = %+v, want %+v with 6 files", got, want)
	}
}

// query returns the rows of a query with one text column.
func query(t *testing.T, path, q string) (got []string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer func() { _ = db.Close() }()
	rows, err := db.Query(q)
	must(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		must(t, rows.Scan(&s))
		got = append(got, s)
	}
	must(t, rows.Err())
	return got
}

func TestScan_RecordsTheKindOfAFile(t *testing.T) {
	root := tree(t, "dir/", "file")
	must(t, os.Chmod(root+"/file", 0o640))
	must(t, os.Symlink("dir", root+"/link"))
	must(t, unix.Mkfifo(root+"/pipe", 0o600))
	res := scan(t, Request{Roots: []string{root}})
	want := []string{fmt.Sprint("file ", unix.S_IFREG), fmt.Sprint("link ", unix.S_IFLNK), fmt.Sprint("pipe ", unix.S_IFIFO)}
	if got := query(t, res.Path, "SELECT name || ' ' || mode FROM files ORDER BY name"); !slices.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
	if got := query(t, res.Path, "SELECT name FROM dirs WHERE parent_id = 1"); !slices.Equal(got, []string{"dir"}) {
		t.Errorf("folders = %q", got)
	}
}

func TestScan_DestinationIsRecordedButNotCurrent(t *testing.T) {
	data := t.TempDir()
	scan(t, Request{Roots: []string{tree(t, "f")}, DataDir: data})
	before, err := os.Readlink(data + "/current.db")
	must(t, err)
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	const staging = ".diskmap-staging"
	for name, tc := range map[string]struct{ files, want []string }{
		"without a staging folder": {[]string{"a/f"}, []string{"a/", "a/f"}},
		"with one":                 {[]string{"a/f", staging + "/ID/data/x"}, []string{staging + "/ excluded", "a/", "a/f"}},
	} {
		root, checked := tree(t, tc.files...), 0
		res := scan(t, Request{Roots: []string{root}, Exclude: []string{root + "/" + staging}, OneFilesystem: true, DataDir: data,
			Destination: &Destination{Name: "nas", VolumeUUID: "U-1", Recheck: func() error { checked++; return nil }}})
		if got := paths(t, res, root); !slices.Equal(got, tc.want) || checked != 1 {
			t.Errorf("%s: index has %q, want %q, checked %d times", name, got, tc.want, checked)
		}
		if s := open(t, res.Path).Summary(); s.Destination != "nas" || s.VolumeUUID != "U-1" {
			t.Errorf("%s: summary = %+v", name, s)
		}
		if after, err := os.Readlink(data + "/current.db"); err != nil || after != before {
			t.Errorf("%s: current.db leads to %q, %v, not to %q", name, after, err, before)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestScan_DestinationThatGoesAwayIsAnError(t *testing.T) {
	swapped := errors.New("another volume")
	for name, tc := range map[string]struct {
		unmount bool
		recheck error
		want    error
	}{
		"during the walk":           {true, nil, fs.ErrNotExist},
		"another volume by the end": {false, swapped, swapped},
	} {
		t.Run(name, func(t *testing.T) {
			root, data, checked := filepath.Join(tree(t, "drive/a/f"), "drive"), t.TempDir(), false
			_, err := scanHooked(t, t.Context(), Request{Roots: []string{root}, DataDir: data, Destination: &Destination{Name: "nas",
				Recheck: func() error { checked = true; return tc.recheck }}}, hooked{dir: func(d index.Dir) error {
				if tc.unmount && d.Name == "a" {
					return os.Rename(root, root+"-away")
				}
				return nil
			}}, nil)
			if !errors.Is(err, tc.want) || checked == tc.unmount {
				t.Errorf("err = %v, want %v, checked %v", err, tc.want, checked)
			}
			if left := contents(t, data); len(left) != 0 {
				t.Errorf("left behind: %v", slices.Collect(maps.Keys(left)))
			}
		})
	}
}

func TestWorkers_FewerOnAShare(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(16))
	for want, d := range map[int]*Destination{maxWorkers: nil, shareWorkers: {Name: "nas"}} {
		if n := (&plan{Request: Request{Destination: d}}).workers(); n != want {
			t.Errorf("%d workers, want %d", n, want)
		}
	}
	if n := (&plan{Request: Request{Destination: &Destination{Name: "external", Local: true}}}).workers(); n != maxWorkers {
		t.Errorf("%d workers on a local drive", n)
	}
}

func TestMemory_LimitStopsLikeACancel(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	names := []string{"top"}
	for i := range 300 {
		names = append(names, fmt.Sprintf("wide/%d/in/f", i))
	}
	req := Request{Roots: []string{tree(t, names...)}, DataDir: t.TempDir()}
	res, err := Scan(memlimit.With(t.Context(), 1<<40), req, nil)
	must(t, err)
	if res.Files != 301 {
		t.Errorf("%d files with a generous limit", res.Files)
	}
	before := contents(t, req.DataDir)
	if _, err := Scan(memlimit.With(t.Context(), 1), req, nil); !errors.Is(err, memlimit.ErrReached) {
		t.Errorf("err = %v", err)
	}
	if after := contents(t, req.DataDir); !maps.Equal(before, after) {
		t.Errorf("data_dir has %q, had %q", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}

	// Late, so that folders are queued and rows written.
	debug.FreeOSMemory()
	var ballast []byte
	ctx := memlimit.With(t.Context(), config.Size(memstats.Held()+256<<20))
	real := fstatat
	defer func() { fstatat = real }()
	var once sync.Once
	fstatat = func(dir int, name string, st *unix.Stat_t, flags int) error {
		if name == "in" {
			once.Do(func() { ballast = make([]byte, 1<<30) })
		}
		return real(dir, name, st, flags)
	}
	_, err = Scan(ctx, req, nil)
	runtime.KeepAlive(ballast)
	if !errors.Is(err, memlimit.ErrReached) {
		t.Errorf("late: err = %v", err)
	}
	if after := contents(t, req.DataDir); !maps.Equal(before, after) {
		t.Errorf("late: data_dir has %q, had %q", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}
}
