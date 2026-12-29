package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/duplicates"
	"github.com/llbbl/diskmap/internal/index"
)

const mib = 1 << 20

// repeated writes an index of a folder that doesn't exist, and a newer one of a destination.
func repeated(t *testing.T) (data, path string) {
	t.Helper()
	data = presentable(t)
	path = listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil,
		listedFile{"docs/a", 3 * mib, scanEnd, 0}, listedFile{"docs/b", 3 * mib, scanEnd, 0}, listedFile{"music/c", 3 * mib, scanEnd, 0},
		listedFile{"docs/d", mib, scanEnd, 0}, listedFile{"music/e", mib, scanEnd, 0},
		listedFile{"docs/f", mib - 1, scanEnd, 0}, listedFile{"docs/g", mib - 1, scanEnd, 0},
		listedFile{"docs/single", 5 * mib, scanEnd, 0}, listedFile{"docs/link", 5 * mib, scanEnd, unix.S_IFLNK},
		listedFile{"docs/empty", 0, scanEnd, 0}, listedFile{"music/empty", 0, scanEnd, 0})
	listing(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd + 60, Destination: "nas"}, nil,
		listedFile{"x", 5 * mib, scanEnd, 0}, listedFile{"y", 5 * mib, scanEnd, 0})
	return data, path
}

// unwritten is standard error for a command that must not write there.
type unwritten struct{ t *testing.T }

func (u unwritten) Write(b []byte) (int, error) {
	u.t.Errorf("standard error got %q", b)
	return len(b), nil
}

func duplicated(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := printDuplicates(t.Context(), args, &out, unwritten{t}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestDuplicates_Text(t *testing.T) {
	data, path := repeated(t)
	before := tree(t, data)
	head := "Index " + path + "\n  Scanned 2023-11-14 22:13\n"
	const note = `Files with the same size, from the scan alone. No file was read, so none of them
is known to be a duplicate.
`
	equal(t, duplicated(t), head+note+
		`  Regular files of 1.0 MiB or more, hard links counted once: 5 files in 2 sizes,
  11 MiB
  Empty files, not counted above: 2
To read and compare them, run: diskmap duplicates --check
`)
	equal(t, duplicated(t, "--min-size", "1 B", "/homes/me/docs", "/homes/me/music/"), head+"  Only below ~/docs\n  Only below ~/music\n"+note+
		`  Regular files of 1 B or more, hard links counted once: 7 files in 3 sizes, 13
  MiB
  Empty files, not counted above: 2
To read and compare them, add --check to this command.
`)
	equal(t, duplicated(t, "--min-size=4MiB", "/homes/me/music"), head+"  Only below ~/music\n"+note+
		`  Regular files of 4.0 MiB or more, hard links counted once: none
  Empty files, not counted above: 1
`)
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestDuplicates_JSON(t *testing.T) {
	data, path := repeated(t)
	before := tree(t, data)
	want := func(least, folders, candidates, empty string) string {
		return `{"schema":1,"command":"duplicates","status":"ok","data":{"index":{"path":` + quoted(t, path) + `},"finished_at":"2023-11-14T22:13:20Z","compared_by":"size",` +
			`"message":"Files with the same size, from the scan alone. No file was read, so none of them is known to be a duplicate.",` +
			`"min_size_bytes":` + least + `,"folders":[` + folders + `],"candidates":{` + candidates + `},"empty_file_count":` + empty + `,` +
			`"complete":null,"not_read":null,"read_bytes":null,"unmatched":null,"groups":null,"not_compared":null,"space":null},"warnings":[],"error":null}` + "\n"
	}
	all := want("1048576", "", `"file_count":5,"size_count":2,"size_bytes":11534336`, "2")
	out, stderr, code := diskmap(t, "duplicates", "--json")
	if out != all || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, all)
	}
	decoded(t, out)
	equal(t, duplicated(t, "--json", "--min-size", "2 MiB", "/homes/me/docs"),
		want("2097152", `{"path":"/homes/me/docs"}`, `"file_count":2,"size_count":1,"size_bytes":6291456`, "1"))
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

// The index has the real path of a scanned folder, and the argument can lead there in another way.
func TestDuplicates_ResolvesAFolder(t *testing.T) {
	data := presentable(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(base, "real", "docs"), 0o700), os.Symlink("real", filepath.Join(base, "link"))); err != nil {
		t.Fatal(err)
	}
	listing(t, data, filepath.Join(base, "real"), index.Scan{FinishedAt: scanEnd}, nil, listedFile{"docs/a", mib, scanEnd, 0}, listedFile{"docs/b", mib, scanEnd, 0})
	t.Chdir(base)
	for _, folder := range []string{"link/docs", "./real", filepath.Join(base, "link")} {
		has(t, duplicated(t, "--json", folder), `"file_count":2`, `"folders":[{"path":`+strings.TrimSuffix(quoted(t, filepath.Join(base, "real")), `"`))
	}
}

func TestDuplicates_Errors(t *testing.T) {
	data := presentable(t)
	if err := printDuplicates(t.Context(), nil, io.Discard, unwritten{t}); err == nil || !strings.Contains(err.Error(), "there is no current index") {
		t.Errorf("err = %v", err)
	}
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil, listedFile{"docs/a", mib, scanEnd, 0})
	for _, tc := range []struct {
		want  string
		usage bool
		args  []string
	}{
		{"must be at least 1 byte", true, []string{"--min-size", "0"}},
		{"must be at least 1 byte", true, []string{"--min-size", "0.5 B"}},
		{"needs a unit", true, []string{"--min-size", "500"}},
		{"is not a size", true, []string{"--min-size", "-1 MB"}},
		{"is not a size", true, []string{"--min-size", "1,5 GiB"}},
		{"is not a size", true, []string{"--min-size", "big"}},
		{"is not a size", true, []string{"--min-size="}},
		{"flag needs an argument", true, []string{"--min-size"}},
		{"must be at least 1 byte", true, []string{"--check", "--max-read", "0"}},
		{"--all and --max-read need --check", true, []string{"--max-read", "1 GiB"}},
		{"--all and --max-read need --check", true, []string{"--all"}},
		{"the name of a folder is empty", true, []string{""}},
		{"/mnt/archive is outside the scanned folders, which are: /homes/me", false, []string{"/homes/me", "/mnt/archive"}},
		{"the scan lists no folder /homes/me/typo", false, []string{"/homes/me/typo"}},
	} {
		var out strings.Builder
		err := printDuplicates(t.Context(), tc.args, &out, unwritten{t})
		if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() > 0 {
			t.Errorf("%q: err = %v, printed %q", tc.args, err, out.String())
		}
		if _, usage := errors.AsType[usageError](err); usage != tc.usage {
			t.Errorf("%q: usage error: %v", tc.args, usage)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := printDuplicates(ctx, nil, io.Discard, unwritten{t}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// The output must never read as if a file could go.
func TestDuplicates_SuggestsNoRemoval(t *testing.T) {
	repeated(t)
	outputs := []string{duplicated(t), duplicated(t, "--json"), duplicated(t, "/homes/me/docs"), duplicates.Note, duplicates.CheckNote}
	base, _, _ := readable(t)
	for _, args := range [][]string{nil, {"--json"}, {"--max-read", "10 B"}, {"--all"}} {
		out, status := checkedDuplicates(t, args...)
		outputs = append(outputs, strings.ReplaceAll(out+status, base, ""))
	}
	for _, out := range outputs {
		for _, word := range []string{"safe", "delete", "remove", "backed up", "backup", "keep this", "duplicate of", "up to"} {
			if strings.Contains(strings.ToLower(out), word) {
				t.Errorf("%q is in\n%s", word, out)
			}
		}
	}
}

// readable has files with every outcome of --check but one. The index has no inodes, so the check finds the hard links.
// The config, home folder and data_dir are all below base.
func readable(t *testing.T) (base, data, path string) {
	t.Helper()
	inUTC(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data = base + "/data"
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "budget = 0\n[protect]\npaths = ["+strconv.Quote(base+"/home/archive")+"]")
	t.Setenv("HOME", base+"/home")
	var files []listedFile
	put := func(name, content string) {
		t.Helper()
		at, when := filepath.Join(base, "home", name), time.Unix(scanEnd-86400, 0)
		if err := errors.Join(os.MkdirAll(filepath.Dir(at), 0o755), os.WriteFile(at, []byte(content), 0o600), os.Chtimes(at, when, when)); err != nil {
			t.Fatal(err)
		}
		files = append(files, listedFile{name, int64(len(content)), when.Unix(), 0})
	}
	put("docs/a", "1234567")
	put("music/a copy", "1234567")
	put("docs/gone", "1234567")
	put("archive/b", "12345")
	put("docs/b", "12345")
	put("docs/other", "54321")
	put("docs/single", "123")
	home := base + "/home/"
	if err := errors.Join(os.Link(home+"archive/b", home+"archive/link"), os.Link(home+"docs/other", home+"docs/other too"), os.Remove(home+"docs/gone")); err != nil {
		t.Fatal(err)
	}
	files = append(files, listedFile{"archive/link", 5, scanEnd - 86400, 0}, listedFile{"docs/other too", 5, scanEnd - 86400, 0})
	return base, data, listing(t, data, base+"/home", index.Scan{FinishedAt: scanEnd}, nil, files...)
}

func checkedDuplicates(t *testing.T, args ...string) (out, status string) {
	t.Helper()
	var stdout, stderr strings.Builder
	if err := printDuplicates(t.Context(), append([]string{"--check", "--min-size", "1 B"}, args...), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	return stdout.String(), stderr.String()
}

func TestDuplicatesCheck_Text(t *testing.T) {
	base, data, path := readable(t)
	indexes, files := contents(t, data), tree(t, base)
	out, status := checkedDuplicates(t)
	equal(t, status, "Reading 8 files, 46 B in all.\n")
	head := "Index " + path + `
  Scanned 2023-11-14 22:13
The files in a group had the same content when they were read just now. That is
not a verified copy. Nothing here says which file to keep, or that any of them
can go. A hard link is another name of the same file, so it was not read again.
  Regular files of 1 B or more, hard links counted once: 8 files in 2 sizes, 46
  B
  Empty files, not counted above: 0
`
	equal(t, out, head+`
Same content: 4 files in 2 groups. The extra copies are 12 B long.
  7 B each, 2 copies
      ~/docs/a
      ~/music/a copy
  5 B each, 2 copies under 3 names
      ~/archive/b
        protected by ~/archive
        hard link: ~/archive/link
        protected by ~/archive
      ~/docs/b

Not compared
  Changed since the scan or while read: 1 file, 7 B
         7 B  ~/docs/gone
              "gone" is no longer there.
  In the cloud, not downloaded: none
  Not readable: none

Read without a match: 1 file, 5 B
         5 B  ~/docs/other
              hard link: ~/docs/other too
`)
	out, status = checkedDuplicates(t, "--max-read", "20 B")
	equal(t, status, "Reading 0 files, 0 B in all.\n")
	equal(t, out, head+`  Partial, because of --max-read: files of 7 bytes or less were not read. That
  is 8 files in 2 sizes, 46 B

Same content: none

Not compared
  Changed since the scan or while read: none
  In the cloud, not downloaded: none
  Not readable: none

Read without a match: none
`)
	if !maps.Equal(indexes, contents(t, data)) || !maps.Equal(files, tree(t, base)) {
		t.Error("the check changed something")
	}
}

func TestDuplicatesCheck_JSON(t *testing.T) {
	base, data, path := readable(t)
	indexes, files := contents(t, data), tree(t, base)
	at := func(name string) string { return `"path":` + quoted(t, base+"/home/"+name) }
	const modified, kept = `"modified_at":"2023-11-13T22:13:20Z"`, `"protected_by":`
	protected := kept + `{` + at("archive") + `}`
	copied := func(name, protected, links string) string {
		return fmt.Sprintf(`{%s,%s,%s,"link_count":%d,"truncated":false,"links":[%s]}`, at(name), protected, modified, strings.Count(links, kept), links)
	}
	want := func(complete, read, unmatched, groups, changed string) string {
		return `{"schema":1,"command":"duplicates","status":"ok","data":{"index":{"path":` + quoted(t, path) + `},"finished_at":"2023-11-14T22:13:20Z","compared_by":"contents",` +
			`"message":"` + duplicates.CheckNote + `","min_size_bytes":1,"folders":[],"candidates":{"file_count":8,"size_count":2,"size_bytes":46},"empty_file_count":0,` +
			`"complete":` + complete + `,"read_bytes":` + read + `,"unmatched":` + unmatched + `,"groups":` + groups + `,"not_compared":{"changed_since_scan":` + changed +
			`,"in_cloud":` + none + `,"unreadable":` + none + `},"space":null},"warnings":[],"error":null}` + "\n"
	}
	out, _ := checkedDuplicates(t, "--json")
	equal(t, out, want(`true,"not_read":null`, "29",
		`{"total_count":1,"size_bytes":5,"truncated":false,"rows":[{"size_bytes":5,`+strings.TrimPrefix(copied("docs/other", kept+"null", `{`+at("docs/other too")+`,`+kept+`null}`), "{")+`]}`,
		`{"total_count":2,"file_count":4,"extra_bytes":12,"truncated":false,"rows":[`+
			`{"size_bytes":7,"sha256":"8bb0cf6eb9b17d0f7d22b456f121257dc1254e1f01665370476383ea776df414","copy_count":2,"truncated":false,"copies":[`+
			copied("docs/a", kept+"null", "")+","+copied("music/a copy", kept+"null", "")+`]},`+
			`{"size_bytes":5,"sha256":"5994471abb01112afcc18159f6cc74b4f511b99806da59b3caf5a9c173cacfc5","copy_count":2,"truncated":false,"copies":[`+
			copied("archive/b", protected, `{`+at("archive/link")+`,`+protected+`}`)+","+copied("docs/b", kept+"null", "")+`]}]}`,
		`{"total_count":1,"size_bytes":7,"truncated":false,"rows":[{`+at("docs/gone")+`,"size_bytes":7,`+modified+`,"reason":"changed-since-scan","message":"\"gone\" is no longer there"}]}`))
	decoded(t, out)
	out, _ = checkedDuplicates(t, "--json", "--max-read", "20 B")
	equal(t, out, want(`false,"not_read":{"file_count":8,"size_count":2,"size_bytes":46,"largest_bytes":7}`, "0", none,
		`{"total_count":0,"file_count":0,"extra_bytes":0,"truncated":false,"rows":[]}`, none))
	if !maps.Equal(indexes, contents(t, data)) || !maps.Equal(files, tree(t, base)) {
		t.Error("the check changed something")
	}
}

const none = `{"total_count":0,"size_bytes":0,"truncated":false,"rows":[]}`

func TestDuplicatesCheck_ShowsTheFirstRows(t *testing.T) {
	data := presentable(t)
	var files []listedFile
	for i := range topRows + 2 {
		files = append(files, listedFile{fmt.Sprintf("docs/%02d", i), mib, scanEnd, 0})
	}
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil, files...)
	for all, want := range map[bool]int{false: topRows, true: topRows + 2} {
		args := []string{"--min-size", "1 MiB"}
		if all {
			args = append(args, "--all")
		}
		out, _ := checkedDuplicates(t, args...)
		if got := strings.Count(out, "  1.0 MiB  ~/docs/"); got != want || strings.Contains(out, "and 2 more files\n") == all || !strings.Contains(out, "Changed since the scan or while read: 12 files, 12 MiB\n") {
			t.Errorf("--all %v: %d rows in\n%s", all, got, out)
		}
	}
}

// Real files can't be put in the cloud here, and groups with more rows than are shown take many files.
func TestDuplicatesCheck_TextOfLongLists(t *testing.T) {
	name := func(path string) duplicates.Name { return duplicates.Name{Path: path} }
	p := printer{home: "/homes/me"}
	p.checkedDuplicates(&duplicates.Checked{
		Groups: duplicates.Groups{Count: 3, Files: 12, Extra: 9, Rows: []duplicates.Group{{Size: 1, Files: 4, Names: 9, Copies: []duplicates.Copy{
			{Count: 6, Names: []duplicates.Name{name("/homes/me/a"), name("/srv/a\x1b")}}, {Count: 1, Names: []duplicates.Name{name("/srv/b")}}}}}},
		Failed: map[duplicates.Outcome]*duplicates.Section{duplicates.Stale: {}, duplicates.Unread: {},
			duplicates.InCloud: {Files: 2, Bytes: 10, Rows: []duplicates.Row{{Path: "/homes/me/c", Size: 5, Why: `"c" is in the cloud, and reading it would download it`}}}},
	}, []string{"/mnt/lost can't be checked."})
	equal(t, p.String(), `  /mnt/lost can't be checked.

Same content: 12 files in 3 groups. The extra copies are 9 B long.
  1 B each, 4 copies under 9 names
      ~/a
        hard link: /srv/a\x1b
        and 4 more hard links
      /srv/b
      and 2 more files
  and 2 more groups

Not compared
  Changed since the scan or while read: none
  In the cloud, not downloaded: 2 files, 10 B
         5 B  ~/c
              "c" is in the cloud, and reading it would download it.
    and 1 more file
  Not readable: none

Read without a match: none
`)
}

func TestDuplicatesCheck_Stops(t *testing.T) {
	readable(t)
	ctx, cancel := context.WithCancel(t.Context())
	var out strings.Builder
	status := after{text: "Reading", cancel: cancel}
	if err := printDuplicates(ctx, []string{"--check", "--min-size", "1 B"}, &out, &status); !errors.Is(err, context.Canceled) || out.Len() > 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}
