package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/present"
)

const presentConfig = `[destinations.external]
root = "/mnt/fast"
[destinations.nas]
root = "/mnt/archive"
[destinations.nas.mirror]
"/homes/me/docs" = "/mnt/archive/docs"
"/homes/me/docs/work" = "/mnt/archive/work"
"/homes/me/music" = "/mnt/archive/music"
`

// presentable writes a config for data_dir. Nothing else that it names exists, so a command that looked
// at a mirrored folder or a destination would fail or find nothing.
func presentable(t *testing.T) (data string) {
	t.Helper()
	inUTC(t)
	data = t.TempDir()
	budgeted(t, data, "budget = 0\n"+presentConfig)
	for _, folder := range []string{"/homes/me", "/mnt/fast", "/mnt/archive"} {
		if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
			t.Skip(folder, "exists on this system")
		}
	}
	return data
}

type listedFile struct {
	path  string // below the root
	size  int64
	mtime int64
	mode  uint32 // 0 for a regular file
}

// listing writes an index of root. The folders in unread could not be read.
func listing(t *testing.T, data, root string, scan index.Scan, unread []string, files ...listedFile) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	err = w.AddDir(index.Dir{ID: 1, Name: root})
	ids := map[string]int64{".": 1}
	var folder func(string) int64
	folder = func(at string) int64 {
		if ids[at] == 0 {
			parent := folder(path.Dir(at))
			ids[at] = int64(len(ids) + 1)
			err = errors.Join(err, w.AddDir(index.Dir{ID: ids[at], Parent: parent, Name: path.Base(at)}))
		}
		return ids[at]
	}
	for _, at := range unread {
		id := folder(at)
		err = errors.Join(err, w.AddSkip(id, index.Unreadable))
	}
	for _, f := range files {
		if f.mode == 0 {
			f.mode = unix.S_IFREG
		}
		dir := folder(path.Dir(f.path))
		err = errors.Join(err, w.AddFile(index.File{Dir: dir, Name: path.Base(f.path), Size: f.size, Allocated: 4096, Mtime: f.mtime, Mode: f.mode}))
	}
	if err != nil {
		t.Fatal(err)
	}
	scan.Source, scan.Roots, scan.Scope = "walk", []string{root}, &index.Scope{OneFilesystem: true}
	res, err := w.Finish(scan)
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

// everyPresent has every state, with another number of files in each.
func everyPresent(t *testing.T) (internal, nas string) {
	t.Helper()
	data := presentable(t)
	const at = scanEnd - 86400
	here := []listedFile{
		{"docs/twice", 512, at, 0},
		{"docs/a", 1024, at, 0}, {"docs/b", 2048, at, 0},
		{"docs/kind", 7000, at, 0}, {"docs/size", 5000, at, 0}, {"docs/time", 6000, at, 0},
		{"docs/undated", 300, 0, 0}, {"docs/closed0/f", 40, at, 0}, {"docs/closed0/g", 50, at, 0}, {"docs/way/f", 60, at, 0},
		{"docs/new", 30000, at, 0}, {"docs/work/f", 70, at, 0},
	}
	there := []listedFile{
		{"docs/twice", 512, at, 0}, {"docs/TWICE", 512, at, 0},
		{"docs/a", 1024, at + 1, 0}, {"docs/B", 2048, at, 0},
		{"docs/kind", 3, at, unix.S_IFLNK}, {"docs/size", 5001, at, 0}, {"docs/time", 6000, at + 3600, 0},
		{"docs/undated", 300, at, 0}, {"docs/way", 3, at, unix.S_IFLNK},
	}
	for i := range 5 {
		here = append(here, listedFile{fmt.Sprintf("docs/moved%d", i), int64(9000 + i), at, 0})
		there = append(there, listedFile{fmt.Sprintf("docs/by hand/Moved%d", i), int64(9000 + i), at + 60, 0})
	}
	there = append(there, listedFile{"docs/more/moved4", 9004, at + 60, 0})
	for i := range 7 {
		here = append(here, listedFile{fmt.Sprintf("docs/link%d", i), 3, at, unix.S_IFLNK})
	}
	var locked, closed []string
	for i := range 8 {
		locked = append(locked, fmt.Sprintf("docs/locked%d", i))
	}
	for i := range 9 {
		closed = append(closed, fmt.Sprintf("docs/closed%d", i))
	}
	internal = listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, locked, here...)
	nas = listing(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd - 3600, Destination: "nas", VolumeUUID: "U-1"}, closed, there...)
	return internal, nas
}

// notLookedUp fails the test, because only --check may look at a destination.
func notLookedUp(t *testing.T) volumeLookup {
	return func(root string) (mount.Volume, error) {
		t.Errorf("looked at %s", root)
		return mount.Volume{}, os.ErrNotExist
	}
}

func presented(t *testing.T, args ...string) string {
	t.Helper()
	var out, status strings.Builder
	if err := printPresent(t.Context(), args, notLookedUp(t), &out, &status); err != nil || status.Len() > 0 {
		t.Fatal(err, status.String())
	}
	return out.String()
}

func TestPresent_Text(t *testing.T) {
	internal, nas := everyPresent(t)
	equal(t, presented(t), "Internal index "+internal+`
  Scanned 2023-11-14 22:13
This is a listing, as old as the two scans, and not a verified copy.

Destination external at /mnt/fast
  Nothing is compared, because the config has no mirrored folders for it.

Destination nas at /mnt/archive
  Index `+nas+`
  Scanned 2023-11-14 21:13, volume UUID U-1
  Warning: The scan of destination nas is older than the internal scan, so it lacks what was copied there since.
  Warning: The internal scan lacks contents of 8 folders in /homes/me/docs, which it could not read or left out. They are not in these numbers.
  Warning: The scan of destination nas lacks contents of 9 folders in /mnt/archive/docs or on the way to it, which it could not read or left out. Files that belong there are unknown.
  Warning: The internal scan doesn't cover /homes/me/music, so nothing in it was compared.

  ~/docs -> /mnt/archive/docs
    Listed at the destination, same size and time: 2 files, 3.0 KiB
     1.0 KiB  ~/docs/a
     2.0 KiB  ~/docs/b
              Listed as B
    Listed differently at the destination: 3 files, 18 KiB
     6.8 KiB  ~/docs/kind
              What is there is not a regular file.
     4.9 KiB  ~/docs/size
              5,000 bytes here, 5,001 there.
     5.9 KiB  ~/docs/time
              Modified 2023-11-13 22:13:20 here, 2023-11-13 23:13:20 there.
    Nothing listed at that path: 6 files, 73 KiB
     8.8 KiB  ~/docs/moved0
     8.8 KiB  ~/docs/moved1
     8.8 KiB  ~/docs/moved2
     8.8 KiB  ~/docs/moved3
     8.8 KiB  ~/docs/moved4
      29 KiB  ~/docs/new
    Ambiguous, because several names there or here differ only in case or
    Unicode form: 1 file, 512 B
       512 B  ~/docs/twice
    Unknown: 4 files, 450 B
       300 B  ~/docs/undated
              The size is the same, but a time is not recorded.
        40 B  ~/docs/closed0/f
              A folder on the way there: could not be read in full.
        50 B  ~/docs/closed0/g
              A folder on the way there: could not be read in full.
        60 B  ~/docs/way/f
              A symlink is on the way there, and a scan doesn't follow it.
    Of those with nothing listed at that path, the same name and size is listed
    elsewhere, which is only a hint: 5 files, 44 KiB
     8.8 KiB  ~/docs/moved0
              Candidate: /mnt/archive/docs/by hand/Moved0
     8.8 KiB  ~/docs/moved1
              Candidate: /mnt/archive/docs/by hand/Moved1
     8.8 KiB  ~/docs/moved2
              Candidate: /mnt/archive/docs/by hand/Moved2
     8.8 KiB  ~/docs/moved3
              Candidate: /mnt/archive/docs/by hand/Moved3
     8.8 KiB  ~/docs/moved4
              Candidate: /mnt/archive/docs/by hand/Moved4 and 1 other place
    Symlinks and special files, not compared: 7
    Folders with a mirror of their own, not compared here: 1

  ~/docs/work -> /mnt/archive/work
    Listed at the destination, same size and time: none
    Listed differently at the destination: none
    Nothing listed at that path: 1 file, 70 B
        70 B  ~/docs/work/f
    Ambiguous, because several names there or here differ only in case or
    Unicode form: none
    Unknown: none

  ~/music -> /mnt/archive/music
    Not compared
`)
}

func TestPresent_JSON(t *testing.T) {
	internal, nas := everyPresent(t)
	const usual = "2023-11-13T22:13:20Z"
	original := func(name string, size int, modified string) string {
		return fmt.Sprintf(`{"original":{"path":"/homes/me/docs/%s"},"size_bytes":%d,"modified_at":%s`, name, size, modified)
	}
	row := func(name string, size int, state, reason, copied string) string {
		return original(name, size, `"`+usual+`"`) + `,"state":"` + state + `","reason":` + reason + `,"copy":` + copied + `}`
	}
	copied := func(name, size, modified string) string {
		return `{"path":"/mnt/archive/docs/` + name + `"},"copy_size_bytes":` + size + `,"copy_modified_at":"2023-11-13T` + modified + `Z"`
	}
	const none = `null,"copy_size_bytes":null,"copy_modified_at":null`
	section := func(name string, count, bytes int, rows ...string) string {
		return fmt.Sprintf(`"%s":{"total_count":%d,"size_bytes":%d,"truncated":false,"rows":[%s]},`, name, count, bytes, strings.Join(rows, ","))
	}
	var moved, candidates []string
	for i := range 5 {
		name := fmt.Sprintf("moved%d", i)
		moved = append(moved, row(name, 9000+i, "only-internal", "null", none))
		candidates = append(candidates, original(name, 9000+i, `"`+usual+`"`)+
			fmt.Sprintf(`,"candidate":{"path":"/mnt/archive/docs/by hand/Moved%d"},"candidate_modified_at":"2023-11-13T22:14:20Z","candidate_count":%d}`, i, 1+i/4))
	}
	want := `{"schema":1,"command":"present","status":"ok","data":{"index":{"path":` + quoted(t, internal) + `},"finished_at":"2023-11-14T22:13:20Z",` +
		`"compared_by":"size-and-time","message":"This is a listing, as old as the two scans, and not a verified copy.","destinations":[` +
		`{"name":"external","path":"/mnt/fast","index":null,"finished_at":null,"volume_uuid":null,"mirrors":[]},` +
		`{"name":"nas","path":"/mnt/archive","index":{"path":` + quoted(t, nas) + `},"finished_at":"2023-11-14T21:13:20Z","volume_uuid":"U-1","mirrors":[` +
		`{"original":{"path":"/homes/me/docs"},"copy":{"path":"/mnt/archive/docs"},"problem":null,` +
		section("present", 2, 3072, row("a", 1024, "present", "null", copied("a", "1024", "22:13:21")), row("b", 2048, "present", "null", copied("B", "2048", "22:13:20"))) +
		section("differing", 3, 18000, row("kind", 7000, "differing", `"other-kind"`, copied("kind", "null", "22:13:20")),
			row("size", 5000, "differing", `"size"`, copied("size", "5001", "22:13:20")), row("time", 6000, "differing", `"time"`, copied("time", "6000", "23:13:20"))) +
		section("only_internal", 6, 75010, append(moved, row("new", 30000, "only-internal", "null", none))...) +
		section("ambiguous", 1, 512, row("twice", 512, "ambiguous", "null", none)) +
		section("unknown", 4, 450, original("undated", 300, "null")+`,"state":"unknown","reason":"undated","copy":`+copied("undated", "300", "22:13:20")+`}`,
			row("closed0/f", 40, "unknown", `"unreadable"`, none), row("closed0/g", 50, "unknown", `"unreadable"`, none), row("way/f", 60, "unknown", `"behind-link"`, none)) +
		section("elsewhere", 5, 45010, candidates...) +
		`"not_regular_count":7,"nested_mirror_count":1,"original_incomplete_folder_count":8,"copy_incomplete_folder_count":9,"checked":null},` +
		`{"original":{"path":"/homes/me/docs/work"},"copy":{"path":"/mnt/archive/work"},"problem":null,` + section("present", 0, 0) + section("differing", 0, 0) +
		section("only_internal", 1, 70, row("work/f", 70, "only-internal", "null", none)) + section("ambiguous", 0, 0) + section("unknown", 0, 0) + section("elsewhere", 0, 0) +
		`"not_regular_count":0,"nested_mirror_count":0,"original_incomplete_folder_count":0,"copy_incomplete_folder_count":0,"checked":null},` +
		`{"original":{"path":"/homes/me/music"},"copy":{"path":"/mnt/archive/music"},"problem":"mirror-not-scanned","present":null,"differing":null,"only_internal":null,` +
		`"ambiguous":null,"unknown":null,"elsewhere":null,"not_regular_count":null,"nested_mirror_count":null,"original_incomplete_folder_count":null,"copy_incomplete_folder_count":null,"checked":null}]}]},"warnings":[` +
		`{"code":"destination-scan-older","message":"The scan of destination nas is older than the internal scan, so it lacks what was copied there since."},` +
		`{"code":"internal-incomplete","message":"The internal scan lacks contents of 8 folders in /homes/me/docs, which it could not read or left out. They are not in these numbers."},` +
		`{"code":"destination-incomplete","message":"The scan of destination nas lacks contents of 9 folders in /mnt/archive/docs or on the way to it, which it could not read or left out. Files that belong there are unknown."},` +
		`{"code":"mirror-not-scanned","message":"The internal scan doesn't cover /homes/me/music, so nothing in it was compared."}],"error":null}` + "\n"
	equal(t, presented(t, "--json"), want)
	out, stderr, code := diskmap(t, "present", "--json")
	if out != want || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
	}
	decoded(t, out)
}

func TestPresent_CutsRowsUnlessAll(t *testing.T) {
	data := presentable(t)
	var files []listedFile
	for i := range 13 {
		files = append(files, listedFile{fmt.Sprintf("docs/%02d", i), 100, scanEnd, 0})
	}
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil, files...)
	listing(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd, Destination: "nas"}, nil, files...)
	before := contents(t, data)
	for _, tc := range []struct {
		args []string
		rows int
		more string
	}{{nil, 10, "\n    and 3 more\n"}, {[]string{"--all"}, 13, ""}} {
		out := presented(t, append(tc.args, "nas")...)
		if strings.Count(out, " 100 B  ~/docs/") != tc.rows || !strings.Contains(out, "same size and time: 13 files, 1.3 KiB\n") || !strings.Contains(out, tc.more) || strings.Contains(out, "more\n") != (tc.more != "") ||
			!strings.Contains(out, "Scanned 2023-11-14 22:13, volume UUID unknown\n") || strings.Contains(out, "external") {
			t.Errorf("%v: printed\n%s", tc.args, out)
		}
		out = presented(t, append(tc.args, "--json", "nas")...)
		has(t, out, fmt.Sprintf(`"present":{"total_count":13,"size_bytes":1300,"truncated":%v,"rows":[`, tc.more != ""), `"volume_uuid":null`)
		if n := strings.Count(out, `"state":"present"`); n != tc.rows {
			t.Errorf("%v: %d rows in\n%s", tc.args, n, out)
		}
	}
	if after := contents(t, data); fmt.Sprint(before) != fmt.Sprint(after) {
		t.Error("data_dir changed")
	}
}

func TestPresent_WithoutAScanOfTheDestination(t *testing.T) {
	data := presentable(t)
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil, listedFile{"docs/f", 5, scanEnd, 0})
	const message = "There is no scan of destination nas yet, so nothing was compared. Make one with: diskmap scan --destination nas"
	out := presented(t, "nas")
	if !strings.Contains(out, "\n  Not scanned yet, volume UUID unknown\n  Warning: "+message+"\n") || strings.Count(out, "    Not compared\n") != 3 || strings.Contains(out, "0 files") {
		t.Errorf("printed\n%s", out)
	}
	has(t, presented(t, "--json", "nas"), `"index":null,"finished_at":null,"volume_uuid":null`, `"problem":"no-destination-scan","present":null`,
		`"warnings":[{"code":"no-destination-scan","message":"`+message+`"}]`)
}

func TestPresent_NamesThatAreNotUTF8(t *testing.T) {
	data := presentable(t)
	name := "docs/caf\xe9"
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil, listedFile{name, 5, scanEnd, 0})
	listing(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd, Destination: "nas"}, nil, listedFile{name, 5, scanEnd, 0})
	has(t, presented(t, "--json", "nas"), `"original":{"path":"/homes/me/docs/caf`+"\ufffd"+`","path_base64":"L2hvbWVzL21lL2RvY3MvY2Fm6Q=="}`,
		`"copy":{"path":"/mnt/archive/docs/caf`+"\ufffd"+`","path_base64":"L21udC9hcmNoaXZlL2RvY3MvY2Fm6Q=="}`)
	if out := presented(t, "nas"); !strings.Contains(out, `  ~/docs/caf\xe9`+"\n") {
		t.Errorf("printed\n%s", out)
	}
}

func TestPresent_Errors(t *testing.T) {
	data := presentable(t)
	for want, args := range map[string][]string{
		usagePresent: {"nas", "external"},
		`no destination "tape". It has: external, nas`: {"tape"},
		"nothing to compare":                           {"external"},
		"there is no current index":                    nil,
	} {
		err := printPresent(t.Context(), args, notLookedUp(t), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v", args, err)
		}
		if _, usage := errors.AsType[usageError](err); usage != (len(args) == 2 || len(args) == 1 && args[0] == "tape") {
			t.Errorf("%q: usage error: %v", args, usage)
		}
	}
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	if err := printPresent(ctx, nil, notLookedUp(t), &out, io.Discard); !errors.Is(err, context.Canceled) || out.Len() > 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}

// The output must never read as if a file could go.
func TestPresent_SuggestsNoRemoval(t *testing.T) {
	everyPresent(t)
	outputs := []string{presented(t), presented(t, "--json"), present.Note, present.CheckNote}
	base, _, _, _ := checkable(t)
	for _, args := range [][]string{{"--check"}, {"--check", "--json"}} {
		var out, status strings.Builder
		if err := printPresent(t.Context(), args, onBase(base), &out, &status); err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, strings.ReplaceAll(out.String()+status.String(), base, ""))
	}
	for _, out := range outputs {
		for _, word := range []string{"safe", "delete", "remove", "backed up", "backup"} {
			if strings.Contains(strings.ToLower(out), word) {
				t.Errorf("%q is in\n%s", word, out)
			}
		}
	}
}

// checkable has files with most outcomes of --check. The one that is listed as present doesn't exist. The config, home folder
// and destination are all below base.
func checkable(t *testing.T) (base, data, internal, nas string) {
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
	budgeted(t, data, "budget = 0\n"+strings.NewReplacer("/homes/me", base+"/home", "/mnt/", base+"/").Replace(presentConfig))
	t.Setenv("HOME", base+"/home")
	const at = scanEnd - 86400
	write := func(path, content string) {
		t.Helper()
		path = filepath.Join(base, path)
		when := time.Unix(at, 0)
		if strings.HasPrefix(path, base+"/archive/") {
			when = when.Add(time.Hour)
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o600), os.Chtimes(path, when, when)); err != nil {
			t.Fatal(err)
		}
	}
	var files, copied []listedFile
	for _, name := range []string{"altered", "gone", "moved"} {
		write("home/docs/"+name, "12345")
		write("archive/docs/"+name, "12345")
		files = append(files, listedFile{"docs/" + name, 5, at, 0})
		copied = append(copied, listedFile{"docs/" + name, 5, at + 3600, 0})
	}
	write("archive/docs/altered", "12x45")
	write("home/docs/larger", "12345")
	write("archive/docs/larger", "123456")
	internal = listing(t, data, base+"/home", index.Scan{FinishedAt: scanEnd}, nil, append(files, listedFile{"docs/larger", 5, at, 0}, listedFile{"docs/listed", 7, at, 0})...)
	nas = listing(t, data, base+"/archive", index.Scan{FinishedAt: scanEnd, Destination: "nas", VolumeUUID: "U-1"}, nil, append(copied, listedFile{"docs/larger", 6, at, 0}, listedFile{"docs/listed", 7, at, 0})...)
	if err := os.Remove(base + "/archive/docs/gone"); err != nil {
		t.Fatal(err)
	}
	return base, data, internal, nas
}

func onBase(base string) volumeLookup {
	return func(string) (mount.Volume, error) {
		var st unix.Stat_t
		err := unix.Stat(base, &st)
		return mount.Volume{Mounted: true, UUID: "U-1", Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}, err
	}
}

func TestPresentCheck_Text(t *testing.T) {
	base, data, internal, nas := checkable(t)
	indexes, files := contents(t, data), tree(t, base)
	var out, status strings.Builder
	if err := printPresent(t.Context(), []string{"--check", "nas"}, onBase(base), &out, &status); err != nil {
		t.Fatal(err)
	}
	equal(t, status.String(), "Reading 3 files at both places, 30 B in all.\n")
	equal(t, out.String(), "Internal index "+internal+`
  Scanned 2023-11-14 22:13
This is a listing, as old as the two scans, and not a verified copy.
Only files listed with the same size and another time were read, at both places.
Those listed with the same size and time were not read. The same content now is
not a verified copy.

Destination nas at `+base+`/archive
  Index `+nas+`
  Scanned 2023-11-14 22:13, volume UUID U-1
  Warning: The internal scan doesn't cover `+base+`/home/docs/work, so nothing in it was compared.
  Warning: The internal scan doesn't cover `+base+`/home/music, so nothing in it was compared.

  ~/docs -> `+base+`/archive/docs
    Listed at the destination, same size and time: 1 file, 7 B
         7 B  ~/docs/listed
    Listed differently at the destination: 4 files, 20 B
         5 B  ~/docs/altered
              Modified 2023-11-13 22:13:20 here, 2023-11-13 23:13:20 there.
         5 B  ~/docs/gone
              Modified 2023-11-13 22:13:20 here, 2023-11-13 23:13:20 there.
         5 B  ~/docs/larger
              5 bytes here, 6 there.
         5 B  ~/docs/moved
              Modified 2023-11-13 22:13:20 here, 2023-11-13 23:13:20 there.
    Of those, checked because only the time differs: 3 files, 15 B
    Read now, same content with another time: 1 file, 5 B
         5 B  ~/docs/moved
              Modified 2023-11-13 22:13:20 here, 2023-11-13 23:13:20 there.
    Read now, other content: 1 file, 5 B
         5 B  ~/docs/altered
              Modified 2023-11-13 22:13:20 here, 2023-11-13 23:13:20 there.
    Changed since the scans or just now, so not compared: 1 file, 5 B
         5 B  ~/docs/gone
              There: "gone" is no longer there.
    Not readable now, so not compared: none
    Nothing listed at that path: none
    Ambiguous, because several names there or here differ only in case or
    Unicode form: none
    Unknown: none

  ~/docs/work -> `+base+`/archive/work
    Not compared

  ~/music -> `+base+`/archive/music
    Not compared
`)
	if !maps.Equal(indexes, contents(t, data)) || !maps.Equal(files, tree(t, base)) {
		t.Error("the check changed something")
	}
}

func TestPresentCheck_JSON(t *testing.T) {
	base, _, _, _ := checkable(t)
	var out, status strings.Builder
	if err := printPresent(t.Context(), []string{"--check", "--json", "nas"}, onBase(base), &out, &status); err != nil {
		t.Fatal(err)
	}
	section := func(name, rows string) string {
		count := strings.Count(rows, `"original"`)
		return fmt.Sprintf(`"%s":{"total_count":%d,"size_bytes":%d,"truncated":false,"rows":[%s]}`, name, count, 5*count, rows)
	}
	row := func(name, outcome, side, message string) string {
		return fmt.Sprintf(`{"original":{"path":%s},"size_bytes":5,"modified_at":"2023-11-13T22:13:20Z","copy":{"path":%s},"copy_modified_at":"2023-11-13T23:13:20Z","outcome":%q,"side":%s,"message":%q}`,
			quoted(t, base+"/home/docs/"+name), quoted(t, base+"/archive/docs/"+name), outcome, side, message)
	}
	has(t, out.String(), `"compared_by":"size-and-time","message":"`+present.Note+" "+present.CheckNote+`"`,
		`"present":{"total_count":1,"size_bytes":7,"truncated":false,"rows":[{`,
		`"copy_incomplete_folder_count":0,"checked":{"compared_by":"contents",`+strings.Join([]string{
			section("same_content", row("moved", "same-content", "null", "")),
			section("other_content", row("altered", "other-content", "null", "")),
			section("changed_since_scan", row("gone", "changed-since-scan", `"copy"`, `"gone" is no longer there`)),
			section("unreadable", "")}, ",")+`}}`,
		`"copy_incomplete_folder_count":null,"checked":null}`)
	equal(t, status.String(), "Reading 3 files at both places, 30 B in all.\n")
}

// A check without the destination must not fall back to what the indexes say.
func TestPresentCheck_NotConnected(t *testing.T) {
	base, _, _, _ := checkable(t)
	var out, status strings.Builder
	want := "destination nas at " + base + "/archive can't be checked: " + plan.ProblemNotConnected
	if err := printPresent(t.Context(), []string{"--check"}, missing, &out, &status); err == nil || err.Error() != want || out.Len()+status.Len() > 0 {
		t.Errorf("err = %v, printed %q and %q", err, out.String(), status.String())
	}
	// The real lookup finds a plain folder there.
	stdout, stderr, code := diskmap(t, "present", "--check", "--json", "nas")
	if has(t, stdout, `"status":"error","data":null`, "can't be checked: "); code != 1 || strings.Contains(stderr, "Reading") {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
}

func TestPresentCheck_Stops(t *testing.T) {
	base, _, _, _ := checkable(t)
	ctx, cancel := context.WithCancel(t.Context())
	var out strings.Builder
	status := after{text: "Reading", cancel: cancel}
	if err := printPresent(ctx, []string{"--check"}, onBase(base), &out, &status); !errors.Is(err, context.Canceled) || out.Len() > 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}
