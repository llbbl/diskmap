package present

import (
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

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

const day = 24 * 60 * 60

// scanEnd is when the internal scans ended. The files are a day older unless a test says otherwise.
const scanEnd = 1_700_000_000

// item is a file, or a folder if the path ends in "/". skip says why its contents are missing.
type item struct {
	path  string
	size  int64
	mtime int64 // seconds after the usual time
	mode  uint32
	skip  index.Reason
}

func file(path string, size int64) item          { return item{path: path, size: size} }
func at(path string, size, mtime int64) item     { return item{path: path, size: size, mtime: mtime} }
func link(path string) item                      { return item{path: path, mode: unix.S_IFLNK} }
func skipped(path string, why index.Reason) item { return item{path: path + "/", skip: why} }

const undated = -(scanEnd - day) // makes the time 0, which means unknown

func build(t testing.TB, data, root string, scan index.Scan, items ...item) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Roots == nil {
		scan.Roots = []string{root}
	}
	ids := map[string]int64{}
	var folder func(path string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			d := index.Dir{Name: path}
			if !slices.Contains(scan.Roots, path) {
				d.Parent, d.Name = folder(filepath.Dir(path)), filepath.Base(path)
			}
			d.ID = int64(len(ids) + 1)
			ids[path] = d.ID
			err = errors.Join(err, w.AddDir(d))
		}
		return ids[path]
	}
	for _, r := range scan.Roots {
		folder(r)
	}
	for _, r := range scan.Roots {
		// A scan lists a root on another filesystem in the root above it too, but without contents.
		if slices.ContainsFunc(scan.Roots, func(other string) bool { return other != r && config.Within(other, r) }) {
			parent, id := folder(filepath.Dir(r)), int64(len(ids)+1)
			ids["\x00"+r] = id
			err = errors.Join(err, w.AddDir(index.Dir{ID: id, Parent: parent, Name: filepath.Base(r)}), w.AddSkip(id, index.OtherFilesystem))
		}
	}
	for _, i := range items {
		if path, ok := strings.CutSuffix(i.path, "/"); ok {
			if id := folder(path); i.skip != "" {
				err = errors.Join(err, w.AddSkip(id, i.skip))
			}
			continue
		}
		if i.mode == 0 {
			i.mode = unix.S_IFREG
		}
		err = errors.Join(err, w.AddFile(index.File{Dir: folder(filepath.Dir(i.path)), Name: filepath.Base(i.path), Size: i.size,
			Allocated: i.size, Mtime: scanEnd - day + i.mtime, Mode: i.mode}))
	}
	if err != nil {
		t.Fatal(err)
	}
	if scan.Source == "" {
		scan.Source = "walk"
	}
	if scan.Scope == nil {
		scan.Scope = &index.Scope{OneFilesystem: true}
	}
	res, err := w.Finish(scan)
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func internal(t testing.TB, data string, items ...item) string {
	t.Helper()
	return build(t, data, "/home/me", index.Scan{FinishedAt: scanEnd}, items...)
}

func destination(t testing.TB, data string, items ...item) string {
	t.Helper()
	return build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd + 60, Destination: "nas", VolumeUUID: "U-1"}, items...)
}

func configured(data string) *config.Config {
	return &config.Config{DataDir: data, Destinations: map[string]config.Destination{
		"nas": {Root: "/mnt/archive", Mirror: map[string]string{"/home/me/docs": "/mnt/archive/old/docs"}}}}
}

func compared(t testing.TB, cfg *config.Config, path string, limit int) Destination {
	t.Helper()
	r, err := Compare(t.Context(), Request{Config: cfg, Index: path, Names: []string{"nas"}, Limit: limit})
	if err != nil {
		t.Fatal(err)
	}
	return r.Destinations[0]
}

// states returns the state and reason of each file by its path below the mirrored folder, and checks the sums.
func states(t testing.TB, m Mirror) map[string]string {
	t.Helper()
	found := map[string]string{}
	for _, state := range States {
		s := m.Sections[state]
		var bytes int64
		for _, row := range s.Rows {
			rel, err := filepath.Rel(m.From, row.Original)
			if err != nil || row.State != state || found[rel] != "" {
				t.Errorf("row %+v in %s, %v", row, state, err)
			}
			found[rel] = strings.TrimSpace(string(state) + " " + string(row.Reason))
			bytes += row.Size
		}
		if s.Files != int64(len(s.Rows)) || s.Bytes != bytes {
			t.Errorf("%s says %d files with %d bytes and has %d with %d", state, s.Files, s.Bytes, len(s.Rows), bytes)
		}
	}
	return found
}

func codes(d Destination) (all []Code) {
	for _, w := range d.Warnings {
		all = append(all, w.Code)
	}
	return all
}

func TestCompare_States(t *testing.T) {
	const in, there = "/home/me/docs/", "/mnt/archive/old/docs/"
	for name, tc := range map[string]struct {
		in, there []item
		exclude   []string
		want      map[string]string
		warnings  []Code
	}{
		"same": {[]item{file(in+"a/b/f", 5)}, []item{file(there+"a/b/f", 5)}, nil, map[string]string{"a/b/f": "present"}, nil},
		"size and time": {
			[]item{file(in+"size", 5), file(in+"near", 5), file(in+"limit", 5), file(in+"over", 5), file(in+"hour", 5), file(in+"early", 5), file(in+"both", 5)},
			[]item{file(there+"size", 6), at(there+"near", 5, 1), at(there+"limit", 5, -2), at(there+"over", 5, 3), at(there+"hour", 5, 3600), at(there+"early", 5, -3600), at(there+"both", 6, 3600)}, nil,
			map[string]string{"size": "differing size", "near": "present", "limit": "present", "over": "differing time", "hour": "differing time", "early": "differing time", "both": "differing size-and-time"}, nil},
		"time not recorded": {
			[]item{file(in+"there", 5), at(in+"here", 5, undated), at(in+"both", 5, undated), at(in+"size", 5, undated)},
			[]item{at(there+"there", 5, undated), file(there+"here", 5), at(there+"both", 5, undated), file(there+"size", 6)}, nil,
			map[string]string{"there": "unknown undated", "here": "unknown undated", "both": "unknown undated", "size": "differing size"}, nil},
		"case and Unicode form": {
			[]item{file(in+"Read Me.TXT", 5), file(in+"caf\u00e9/\u00c4rger", 5)}, []item{file(there+"read me.txt", 5), file(there+"cafe\u0301/a\u0308rger", 5)}, nil,
			map[string]string{"Read Me.TXT": "present", "caf\u00e9/\u00c4rger": "present"}, nil},
		"not UTF-8": {
			[]item{file(in+"caf\xe9/f", 5), file(in+"b\xff", 5), file(in+"B\xfe", 5)}, []item{file(there+"caf\xe9/f", 5), file(there+"b\xff", 5), file(there+"b\xfe", 5)}, nil,
			map[string]string{"caf\xe9/f": "present", "b\xff": "present", "B\xfe": "only-internal"}, nil},
		"several with one key there": {
			[]item{file(in+"f", 5), file(in+"dir/f", 5), file(in+"mixed", 5), file(in+"ok", 5)},
			[]item{file(there+"f", 5), file(there+"F", 5), file(there+"dir/f", 5), file(there+"Dir/x", 5), file(there+"mixed", 5), file(there+"MIXED/x", 5), file(there+"ok", 5)}, nil,
			map[string]string{"f": "ambiguous", "dir/f": "ambiguous", "mixed": "ambiguous", "ok": "present"}, nil},
		"several with one key here": {
			[]item{file(in+"f", 5), file(in+"F", 5), file(in+"g", 5), file(in+"G", 5)}, []item{file(there+"f", 5)}, nil,
			map[string]string{"f": "ambiguous", "F": "ambiguous", "g": "only-internal", "G": "only-internal"}, nil},
		"not regular": {
			[]item{file(in+"link", 0), file(in+"pipe", 0), file(in+"folder", 0), file(in+"dir/f", 5), file(in+"way/f", 5), link(in + "own"), link(in + "gone")},
			[]item{link(there + "link"), {path: there + "pipe", mode: unix.S_IFIFO}, {path: there + "folder/"}, link(there + "dir"), file(there+"way", 5), link(there + "own")}, nil,
			map[string]string{"link": "differing other-kind", "pipe": "differing other-kind", "folder": "differing other-kind", "dir/f": "unknown behind-link", "way/f": "only-internal"}, nil},
		"unread there": {
			[]item{file(in+"closed/sub/f", 5), file(in+"partly/listed", 5), file(in+"partly/f", 5), file(in+"gone/f", 5)},
			[]item{skipped(there+"closed", index.Unreadable), skipped(there+"partly", index.Unreadable), file(there+"partly/listed", 5), skipped(there+"other", index.Placeholder)}, nil,
			map[string]string{"closed/sub/f": "unknown unreadable", "partly/listed": "present", "partly/f": "unknown unreadable", "gone/f": "only-internal"}, []Code{Incomplete}},
		"one file excluded there": {
			[]item{file(in+"Film", 5), file(in+"f", 5)}, []item{skipped(there+".", index.ExcludedFiles)}, []string{there + "film"},
			map[string]string{"Film": "unknown excluded-files", "f": "only-internal"}, []Code{Incomplete}},
		"target not there": {[]item{file(in+"f", 5)}, []item{file("/mnt/archive/f", 5)}, nil, map[string]string{"f": "only-internal"}, nil},
		"target unread":    {[]item{file(in+"f", 5)}, []item{skipped("/mnt/archive/old", index.Unreadable)}, nil, map[string]string{"f": "unknown unreadable"}, []Code{Incomplete}},
		"target twice":     {[]item{file(in+"f", 5)}, []item{file(there+"f", 5), file("/mnt/archive/OLD/f", 5)}, nil, map[string]string{"f": "ambiguous"}, nil},
		"unread here":      {[]item{skipped(in+"closed", index.Unreadable), file(in+"f", 5)}, []item{file(there+"f", 5)}, nil, map[string]string{"f": "present"}, []Code{InternalGaps}},
		"empty":            {[]item{{path: in}}, nil, nil, map[string]string{}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			for _, items := range [][]item{tc.in, tc.there} {
				for i := range items {
					items[i].path = strings.Replace(items[i].path, "/./", "/", 1)
				}
			}
			path := internal(t, data, tc.in...)
			build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd, Destination: "nas", Scope: &index.Scope{OneFilesystem: true, Exclude: tc.exclude}}, tc.there...)
			d := compared(t, configured(data), path, 0)
			if got := states(t, d.Mirrors[0]); !maps.Equal(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
			if got := codes(d); !slices.Equal(got, tc.warnings) {
				t.Errorf("warnings = %q, want %q", got, tc.warnings)
			}
			if want := map[string]int64{"not regular": 2}[name]; d.Mirrors[0].Others != want {
				t.Errorf("%d links and special files, want %d", d.Mirrors[0].Others, want)
			}
		})
	}
}

func TestCompare_Elsewhere(t *testing.T) {
	const in, there = "/home/me/docs/", "/mnt/archive/old/docs/"
	data := t.TempDir()
	path := internal(t, data, file(in+"moved", 5), file(in+"new/twice", 6), file(in+"size", 7), file(in+"outside", 8), file(in+"link", 9), file(in+"differs", 10), file(in+"empty", 0))
	destination(t, data, at(there+"by hand/Moved", 5, 3600), file(there+"a/twice", 6), file(there+"b/twice", 6), file(there+"b/size", 70),
		file("/mnt/archive/outside", 8), item{path: there + "b/link", size: 9, mode: unix.S_IFLNK}, file(there+"differs", 11), file(there+"b/differs", 10), file(there+"b/empty", 0))
	m := compared(t, configured(data), path, 0).Mirrors[0]
	if s := m.Elsewhere; s.Files != 2 || s.Bytes != 11 || m.Sections[OnlyInternal].Files != 6 {
		t.Errorf("%+v of %+v", s, m.Sections[OnlyInternal])
	}
	var got []string
	for _, row := range m.Elsewhere.Rows {
		got = append(got, fmt.Sprintf("%s %s %d %s", row.Original, row.Copy, row.Candidates, row.CopyModified.Sub(row.Modified)))
	}
	if want := []string{in + "moved " + there + "by hand/Moved 1 1h0m0s", in + "new/twice " + there + "a/twice 2 0s"}; !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestCompare_LimitsRowsButNotSums(t *testing.T) {
	data := t.TempDir()
	var in, there []item
	for i := range 23 {
		in = append(in, file(fmt.Sprintf("/home/me/docs/new/%02d", i), int64(i+1)), file(fmt.Sprintf("/home/me/docs/old/%02d", i), int64(i+1)))
		there = append(there, file(fmt.Sprintf("/mnt/archive/old/docs/old/%02d", i), int64(i+1)))
	}
	path := internal(t, data, in...)
	destination(t, data, there...)
	for limit, want := range map[int]int{0: 23, 10: 10} {
		m := compared(t, configured(data), path, limit).Mirrors[0]
		for name, s := range map[string]*Section{"old": m.Sections[Present], "new": m.Sections[OnlyInternal], "new ": &m.Elsewhere} {
			if s.Files != 23 || s.Bytes != 276 || len(s.Rows) != want || s.Rows[9].Original != "/home/me/docs/"+strings.TrimSpace(name)+"/09" {
				t.Errorf("limit %d: %s has %+v", limit, name, s)
			}
		}
	}
}

func TestCompare_WhichScan(t *testing.T) {
	const in, there = "/home/me/docs/f", "/mnt/archive/old/docs/f"
	data := t.TempDir()
	path := internal(t, data, file(in, 5))
	d := compared(t, configured(data), path, 0)
	if !slices.Equal(codes(d), []Code{NoScan}) || d.Index != "" || d.Mirrors[0].Problem != NoScan || d.Mirrors[0].Sections != nil || !strings.HasSuffix(d.Warnings[0].Message, ": diskmap scan --destination nas") {
		t.Errorf("without a scan: %+v", d)
	}

	build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd + 90, Destination: "external"}, file(there, 5))
	build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd - 2, Destination: "nas"}, file(there, 7))
	latest := build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd - 1, Destination: "nas"}, file(there, 5))
	build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd - 3, Destination: "nas"}, file(there, 8))
	d = compared(t, configured(data), path, 0)
	if d.Index != latest || !slices.Equal(codes(d), []Code{Older}) || d.Mirrors[0].Sections[Present].Files != 1 {
		t.Errorf("took %+v", d)
	}

}

func TestCompare_OnlyAScanOfTheSamePlaceCounts(t *testing.T) {
	const there = "/mnt/archive/old/docs/f"
	for name, tc := range map[string]struct {
		root, uuid string // in the config
		scanned    string // the UUID that the scan recorded
		message    string // a part of the warning, or "" if the scan counts
	}{
		"same root":                   {"/mnt/archive", "", "U-1", ""},
		"same root and UUID":          {"/mnt/archive", "u-1", "U-1", ""},
		"moved, same UUID":            {"/mnt/moved", "U-1", "U-1", ""},
		"moved, no UUID":              {"/mnt/moved", "", "U-1", "is of /mnt/archive, and its root in the config is /mnt/moved, so nothing was compared. If that path goes through a link, write the real path"},
		"subfolder":                   {"/mnt/archive/old", "", "U-1", "its root in the config is /mnt/archive/old,"},
		"same root in another case":   {"/MNT/Archive", "", "U-1", ""},
		"moved beside, same UUID":     {"/mnt/archive 1/usb", "U-1", "U-1", ""},
		"subfolder, same UUID":        {"/mnt/archive/old", "U-1", "U-1", "its root in the config is /mnt/archive/old,"},
		"folder above, same UUID":     {"/mnt", "U-1", "U-1", "its root in the config is /mnt,"},
		"other UUID":                  {"/mnt/archive", "U-2", "U-1", "the UUID U-1, and the config has U-2, so nothing was compared"},
		"UUID that the scan lacks":    {"/mnt/archive", "U-2", "", "the UUID unknown, and the config has U-2, so nothing was compared"},
		"other UUID and another root": {"/mnt/moved", "U-2", "U-1", "the UUID U-1, and the config has U-2"},
	} {
		data := t.TempDir()
		path := internal(t, data, file("/home/me/docs/f", 5), file("/home/me/music/f", 5))
		listed := build(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd, Destination: "nas", VolumeUUID: tc.scanned}, file(there, 5))
		cfg := configured(data)
		cfg.Destinations["nas"] = config.Destination{Root: tc.root, VolumeUUID: tc.uuid,
			Mirror: map[string]string{"/home/me/docs": tc.root + "/old/docs", "/home/me/music": tc.root + "/music"}}
		d := compared(t, cfg, path, 0)
		if tc.message == "" {
			if rows := d.Mirrors[0].Sections[Present].Rows; len(d.Warnings) != 0 || len(rows) != 1 || rows[0].Copy != there {
				t.Errorf("%s: %+v", name, d)
			}
			continue
		}
		if !slices.Equal(codes(d), []Code{Changed}) || !strings.Contains(d.Warnings[0].Message, tc.message) || d.Index != listed {
			t.Errorf("%s: %+v", name, d)
		}
		for _, m := range d.Mirrors {
			if m.Problem != Changed || m.Sections != nil {
				t.Errorf("%s: %+v", name, m)
			}
		}
	}
}

func TestCompare_LeavesNestedMirrorsToTheirOwn(t *testing.T) {
	data := t.TempDir()
	path := internal(t, data, file("/home/me/docs/f", 5), file("/home/me/docs/work/g", 6), file("/home/me/docs/deep/tape/h", 7), skipped("/home/me/docs/closed", index.Excluded))
	destination(t, data, file("/mnt/archive/docs/f", 5), file("/mnt/archive/work/g", 6), file("/mnt/archive/docs/work/g", 6))
	cfg := configured(data)
	cfg.Destinations = map[string]config.Destination{
		"nas":      {Root: "/mnt/archive", Mirror: map[string]string{"/home/me/docs": "/mnt/archive/docs", "/home/me/docs/work": "/mnt/archive/work"}},
		"external": {Root: "/mnt/fast", Mirror: map[string]string{"/home/me/docs": "/mnt/fast/docs", "/home/me/docs/deep/tape": "/mnt/fast/tape", "/home/me/docs/closed": "/mnt/fast/closed"}}}
	d := compared(t, cfg, path, 0)
	outer, inner := d.Mirrors[0], d.Mirrors[1]
	if got := states(t, outer); !maps.Equal(got, map[string]string{"f": "present"}) || outer.Nested != 3 || outer.Gaps != 0 {
		t.Errorf("outer: %q, %+v", got, outer)
	}
	if got := states(t, inner); !maps.Equal(got, map[string]string{"g": "present"}) || inner.Nested != 0 || inner.Sections[Present].Rows[0].Copy != "/mnt/archive/work/g" {
		t.Errorf("inner: %q, %+v", got, inner)
	}
}

func TestCompare_UnreadableScans(t *testing.T) {
	data := t.TempDir()
	path := internal(t, data, file("/home/me/docs/f", 5))
	breakIt := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := destination(t, data)
	breakIt(first)
	d := compared(t, configured(data), path, 0)
	if !slices.Equal(codes(d), []Code{Unreadable}) || d.Mirrors[0].Problem != Unreadable || d.Mirrors[0].Sections != nil ||
		!strings.HasPrefix(d.Warnings[0].Message, "No scan of destination nas can be read") || !strings.Contains(d.Warnings[0].Message, first) {
		t.Errorf("only an unreadable one: %+v", d)
	}
	used := destination(t, data)
	if d = compared(t, configured(data), path, 0); len(d.Warnings) != 0 || d.Index != used {
		t.Errorf("an older one can't be read: %+v", d)
	}
	last := destination(t, data)
	breakIt(last)
	d = compared(t, configured(data), path, 0)
	if !slices.Equal(codes(d), []Code{Unreadable}) || !strings.HasSuffix(d.Warnings[0].Message, last) || d.Index != used || d.Mirrors[0].Problem != "" {
		t.Errorf("a newer one can't be read: %+v", d)
	}
}

func TestCompare_SeveralRoots(t *testing.T) {
	inner, outer := "/home/me/docs", "/home/me"
	for _, tc := range []struct {
		roots []string
		items []item
		want  string
	}{
		{[]string{outer, inner}, []item{file("/home/me/docs/f", 5)}, "/home/me/docs/f"},
		{[]string{inner, outer}, []item{file("/home/me/docs/f", 5)}, "/home/me/docs/f"},
		{[]string{"/", index.DataVolume}, []item{skipped("/home", index.OtherFilesystem), file(index.DataVolume+"/home/me/docs/f", 5)}, index.DataVolume + "/home/me/docs/f"},
		{[]string{index.DataVolume, "/"}, []item{skipped("/home", index.OtherFilesystem), file(index.DataVolume+"/home/me/docs/f", 5)}, index.DataVolume + "/home/me/docs/f"},
	} {
		data := t.TempDir()
		path := build(t, data, "", index.Scan{FinishedAt: scanEnd, Roots: tc.roots}, tc.items...)
		destination(t, data, file("/mnt/archive/old/docs/f", 5))
		d := compared(t, configured(data), path, 0)
		if m := d.Mirrors[0]; m.Problem != "" || len(d.Warnings) != 0 || len(m.Sections[Present].Rows) != 1 || m.Sections[Present].Rows[0].Original != tc.want {
			t.Errorf("%q: %+v", tc.roots, d)
		}
	}
}

func TestCompare_CountsAnIncompleteMirroredFolder(t *testing.T) {
	data := t.TempDir()
	path := internal(t, data, skipped("/home/me/docs", index.Unreadable), file("/home/me/docs/f", 5), skipped("/home/me/docs/a", index.Unreadable), skipped("/home/me/b", index.Unreadable))
	destination(t, data, skipped("/mnt/archive/old/docs", index.Unreadable), file("/mnt/archive/old/docs/f", 5),
		skipped("/mnt/archive/old/docs/x", index.Unreadable), skipped("/mnt/archive/old/docs/x/y", index.Unreadable), skipped("/mnt/archive/z", index.Unreadable))
	d := compared(t, configured(data), path, 0)
	if m := d.Mirrors[0]; m.Gaps != 2 || m.CopyGaps != 3 || m.Sections[Present].Files != 1 || !slices.Equal(codes(d), []Code{InternalGaps, Incomplete}) {
		t.Errorf("%+v", d)
	}
}

func TestCompare_TargetIsTheRoot(t *testing.T) {
	data := t.TempDir()
	path := internal(t, data, file("/home/me/docs/a/f", 5), file("/home/me/docs/g", 6))
	destination(t, data, file("/mnt/archive/a/f", 5), file("/mnt/archive/b/g", 6))
	cfg := configured(data)
	cfg.Destinations["nas"] = config.Destination{Root: "/mnt/archive", Mirror: map[string]string{"/home/me/docs": "/mnt/archive"}}
	m := compared(t, cfg, path, 0).Mirrors[0]
	if got := states(t, m); !maps.Equal(got, map[string]string{"a/f": "present", "g": "only-internal"}) || m.Elsewhere.Files != 1 || m.Sections[Present].Rows[0].Copy != "/mnt/archive/a/f" {
		t.Errorf("%q, %+v", got, m)
	}
}

func TestCompare_FindsTheMirroredFolder(t *testing.T) {
	for _, tc := range []struct {
		root, from string
		items      []item
		want       string // the scanned path of the file, or "" if the folder isn't covered
	}{
		{index.DataVolume, "/home/me/docs", []item{file(index.DataVolume+"/home/me/docs/f", 5)}, index.DataVolume + "/home/me/docs/f"},
		{"/", "/home/me/docs", []item{file("/home/me/docs/f", 5)}, "/home/me/docs/f"},
		{"/home/me/docs", "/home/me/docs", []item{file("/home/me/docs/f", 5)}, "/home/me/docs/f"},
		{"/home/me", "/home/me/Docs", []item{file("/home/me/docs/f", 5)}, "/home/me/docs/f"},
		{"/home/me", "/home/me/Docs", []item{file("/home/me/docs/x", 5), file("/home/me/Docs/f", 5)}, "/home/me/Docs/f"},
		{"/home/me", "/home/me/DOCS", []item{file("/home/me/docs/f", 5), file("/home/me/Docs/f", 5)}, ""},
		{"/home/me", "/home/me/docs", []item{link("/home/me/docs")}, ""},
		{"/home/me", "/home/me/docs", []item{skipped("/home/me/docs", index.Excluded)}, ""},
		{"/home/me", "/home/me/docs/a", []item{skipped("/home/me/docs", index.Unreadable)}, ""},
		{"/home/me/docs/a", "/home/me/docs", []item{file("/home/me/docs/a/f", 5)}, ""},
		{"/home/me2", "/home/me", []item{file("/home/me2/f", 5)}, ""},
	} {
		data := t.TempDir()
		path := build(t, data, tc.root, index.Scan{FinishedAt: scanEnd}, tc.items...)
		destination(t, data, file("/mnt/archive/old/f", 5))
		cfg := configured(data)
		cfg.Destinations["nas"] = config.Destination{Root: "/mnt/archive", Mirror: map[string]string{tc.from: "/mnt/archive/old"}}
		d := compared(t, cfg, path, 0)
		if tc.want == "" {
			if d.Mirrors[0].Problem != NotScanned || d.Mirrors[0].Sections != nil || !slices.Equal(codes(d), []Code{NotScanned}) {
				t.Errorf("%s in %s: %+v", tc.from, tc.root, d)
			}
			continue
		}
		if rows := d.Mirrors[0].Sections[Present].Rows; len(rows) != 1 || rows[0].Original != tc.want || rows[0].Copy != "/mnt/archive/old/f" || len(d.Warnings) != 0 {
			t.Errorf("%s in %s: %+v", tc.from, tc.root, d)
		}
	}
}

func TestCompare_NeedsFileTypes(t *testing.T) {
	data := t.TempDir()
	path := internal(t, data, file("/home/me/docs/f", 5))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`ALTER TABLE scans DROP COLUMN destination; ALTER TABLE scans DROP COLUMN volume_uuid;
		ALTER TABLE files DROP COLUMN mode; PRAGMA user_version=4`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	listed := destination(t, data)
	imported := build(t, data, "/home/me", index.Scan{Source: "gdu"}, file("/home/me/docs/f", 5))
	for path, want := range map[string]string{path: `Make a new one with "diskmap scan"`, imported: `Make a new one with "diskmap scan"`, listed: "a scan of the destination"} {
		if _, err := Compare(t.Context(), Request{Config: configured(data), Index: path, Names: []string{"nas"}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %s", err, want)
		}
	}
}

func TestCompare_Stops(t *testing.T) {
	data := t.TempDir()
	path := internal(t, data, file("/home/me/docs/f", 5))
	destination(t, data)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Compare(ctx, Request{Config: configured(data), Index: path, Names: []string{"nas"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestScanCommand_Quotes(t *testing.T) {
	for name, want := range map[string]string{"my-nas_2": "my-nas_2", "my nas": "'my nas'", "a'b": `'a'\''b'`} {
		if got := ScanCommand(name); got != "diskmap scan --destination "+want {
			t.Errorf("%s: %s", name, got)
		}
	}
}
