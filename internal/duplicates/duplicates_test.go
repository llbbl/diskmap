package duplicates

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
)

// item is a file, or a folder whose contents are missing if skip is set.
type item struct {
	path string
	size int64
	dev  uint64 // 1 if not set
	ino  uint64
	mode uint32
	skip index.Reason
}

func file(path string, size int64) item { return item{path: path, size: size} }

// build writes an index. The first file of each folder adds the folder.
func build(t *testing.T, scan index.Scan, items ...item) string {
	t.Helper()
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	var last int64
	add := func(d index.Dir) int64 {
		last++
		d.ID = last
		err = errors.Join(err, w.AddDir(d))
		return d.ID
	}
	for _, root := range scan.Roots {
		ids[root] = add(index.Dir{Name: root})
	}
	var folder func(string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			parent := folder(filepath.Dir(path))
			ids[path] = add(index.Dir{Parent: parent, Name: filepath.Base(path)})
		}
		return ids[path]
	}
	for _, i := range items {
		if i.skip != "" {
			// A scanned root in another one is listed there too, without contents.
			id := add(index.Dir{Parent: folder(filepath.Dir(i.path)), Name: filepath.Base(i.path)})
			if ids[i.path] == 0 {
				ids[i.path] = id
			}
			err = errors.Join(err, w.AddSkip(id, i.skip))
			continue
		}
		if i.mode == 0 {
			i.mode = unix.S_IFREG
		}
		err = errors.Join(err, w.AddFile(index.File{Dir: folder(filepath.Dir(i.path)), Name: filepath.Base(i.path), Size: i.size, Mtime: 7, Dev: cmp.Or(i.dev, 1), Ino: i.ino, Mode: i.mode}))
	}
	if err != nil {
		t.Fatal(err)
	}
	if scan.Source == "" {
		scan.Source = "walk"
	}
	scan.Scope = &index.Scope{}
	res, err := w.Finish(scan)
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func home() index.Scan { return index.Scan{Roots: []string{"/home/me"}} }

func TestFind_Counts(t *testing.T) {
	for name, tc := range map[string]struct {
		items []item
		want  Result
	}{
		"nothing": {},
		"single sizes, a link and a special file": {[]item{file("/home/me/a", 10), file("/home/me/b", 11),
			{path: "/home/me/link", size: 10, mode: unix.S_IFLNK}, {path: "/home/me/pipe", size: 11, mode: unix.S_IFIFO}}, Result{}},
		"hard links of one inode":         {[]item{{path: "/home/me/a", size: 10, ino: 4}, {path: "/home/me/x/b", size: 10, ino: 4}}, Result{}},
		"hard links and another file":     {[]item{{path: "/home/me/a", size: 10, ino: 4}, {path: "/home/me/b", size: 10, ino: 5}, {path: "/home/me/x/c", size: 10, ino: 4}}, Result{Files: 2, Sizes: 1, Bytes: 20}},
		"below the limit and at it":       {[]item{file("/home/me/a", 9), file("/home/me/b", 9), file("/home/me/c", 10), file("/home/me/d", 10)}, Result{Files: 2, Sizes: 1, Bytes: 20}},
		"several sizes, the last single":  {[]item{file("/home/me/a", 30), file("/home/me/b", 30), file("/home/me/c", 20), file("/home/me/d", 20), file("/home/me/e", 20), file("/home/me/f", 10)}, Result{Files: 5, Sizes: 2, Bytes: 120}},
		"one inode number on two devices": {[]item{{path: "/home/me/a", size: 10, dev: 1, ino: 4}, {path: "/home/me/b", size: 10, dev: 2, ino: 4}, {path: "/home/me/c", size: 10, dev: 1, ino: 4}}, Result{Files: 2, Sizes: 1, Bytes: 20}},
		"empty files on two devices":      {[]item{{path: "/home/me/a", dev: 1, ino: 8}, {path: "/home/me/b", dev: 2, ino: 8}, {path: "/home/me/c", dev: 1, ino: 8}}, Result{Empty: 2}},
		"empty files":                     {[]item{file("/home/me/a", 0), file("/home/me/b", 0), {path: "/home/me/link", mode: unix.S_IFLNK}}, Result{Empty: 2}},
	} {
		got, err := Find(t.Context(), Request{Index: build(t, home(), tc.items...), Least: 10})
		if err != nil {
			t.Fatal(err)
		}
		if got.Files != tc.want.Files || got.Sizes != tc.want.Sizes || got.Bytes != tc.want.Bytes || got.Empty != tc.want.Empty {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestFind_InFolders(t *testing.T) {
	path := build(t, index.Scan{Roots: []string{"/home/me", "/home/me/drive", "/srv"}},
		file("/home/me/docs/a", 10), file("/home/me/docs/deep/b", 10), file("/home/me/docs2/c", 10), file("/home/me/docs2/d", 7), file("/home/me/docs/e", 7),
		item{path: "/home/me/drive", skip: index.OtherFilesystem}, file("/home/me/drive/f", 10), file("/srv/g", 10),
		item{path: "/home/me/closed", skip: index.Unreadable}, item{path: "/home/me/partly", skip: index.Unreadable}, file("/home/me/partly/h", 10))
	for _, tc := range []struct {
		folders string
		files   int64
		err     string
	}{
		{"", 8, ""},
		{"/home/me/docs", 2, ""},
		{"/home/me/DOCS", 2, ""},
		{"/home/me/docs /home/me/docs/deep", 2, ""},
		{"/home/me/docs/deep", 0, ""},
		{"/home/me/docs2 /home/me/docs", 5, ""},
		{"/home/me", 7, ""},
		{"/home/me/drive /srv", 2, ""},
		{"/home/me/partly /srv", 2, ""},
		{"/srv /mnt/archive", 0, "/mnt/archive is outside the scanned folders, which are: /home/me, /home/me/drive, /srv"},
		{"/home", 0, "/home is outside the scanned folders"},
		{"/home/me2", 0, "/home/me2 is outside the scanned folders"},
		{"/home/me/typo", 0, "the scan lists no folder /home/me/typo"},
		{"/home/me/closed", 0, "the scan lists no folder /home/me/closed"},
	} {
		got, err := Find(t.Context(), Request{Index: path, Least: 1, Folders: strings.Fields(tc.folders)})
		if tc.err != "" {
			if err == nil || !strings.HasPrefix(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %s", tc.folders, err, tc.err)
			}
			continue
		}
		if err != nil || got.Files != tc.files {
			t.Errorf("%s: %+v, %v, want %d files", tc.folders, got, err, tc.files)
		}
	}
}

func TestFind_InTheDataVolume(t *testing.T) {
	const root = index.DataVolume
	path := build(t, index.Scan{Roots: []string{root}}, file(root+"/home/me/a", 10), file(root+"/home/me/b", 10), file(root+"/srv/c", 10))
	for folder, files := range map[string]int64{root: 3, strings.ToLower(root): 3, "/": 3, root + "/home": 2, "/home/me": 2} {
		if got, err := Find(t.Context(), Request{Index: path, Least: 1, Folders: []string{folder}}); err != nil || got.Files != files {
			t.Errorf("%s: %+v, %v, want %d files", folder, got, err, files)
		}
	}
	if _, err := Find(t.Context(), Request{Index: build(t, home()), Least: 1, Folders: []string{root}}); err == nil || !strings.HasPrefix(err.Error(), root+" is outside") {
		t.Errorf("err = %v", err)
	}
}

func TestFind_NeedsAnInternalScanWithFileTypes(t *testing.T) {
	old := build(t, home(), file("/home/me/a", 5))
	db, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`ALTER TABLE scans DROP COLUMN destination; ALTER TABLE scans DROP COLUMN volume_uuid;
		ALTER TABLE files DROP COLUMN mode; PRAGMA user_version=4`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	imported, listed := home(), home()
	imported.Source, listed.Destination = "gdu", "nas"
	for path, want := range map[string]string{old: `Make a new one with "diskmap scan"`, build(t, imported): `Make a new one with "diskmap scan"`,
		build(t, listed): "a scan of the destination"} {
		if _, err := Find(t.Context(), Request{Index: path, Least: 1}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %s", err, want)
		}
	}
}

func TestFind_Stops(t *testing.T) {
	path := build(t, home(), file("/home/me/a", 5))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, folders := range [][]string{nil, {"/home/me"}} {
		if _, err := Find(ctx, Request{Index: path, Least: 1, Folders: folders}); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	}
}

func TestMemory_LimitStopsASearch(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	req := Request{Index: build(t, home(), file("/home/me/a", 5), file("/home/me/b", 5)), Least: 1}
	if r, err := Find(memlimit.With(t.Context(), 1), req); !errors.Is(err, memlimit.ErrReached) || r != nil {
		t.Errorf("%+v, %v", r, err)
	}
	if r, err := Find(memlimit.With(t.Context(), 1<<40), req); err != nil || r.Files != 2 {
		t.Errorf("with a generous limit: %+v, %v", r, err)
	}
}
