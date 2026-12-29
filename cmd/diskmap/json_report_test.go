package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
)

// inUTC makes the dates in text the same everywhere.
func inUTC(t *testing.T) {
	t.Helper()
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
}

func currentOf(t *testing.T, data string) string {
	t.Helper()
	path, err := currentIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

const npmProtected = "[protect]\npaths = [\"~/.npm\"]\n"

func everySection() []string {
	return []string{
		gduFolder("Projects",
			gduFolder("shop", gduFile("go.mod", 0, 412), gduFolder("node_modules", gduFile("x", 30, 1))),
			gduFolder("app", gduFile("go.mod", 0, 3), gduFolder("node_modules", gduFile("x", 7, 3)))),
		gduFolder("loose", gduFolder("node_modules", gduFile("x", 1, 1))),
		gduFolder(".npm", gduFile("x", 2, 1)),
		gduFolder("go", gduFolder("pkg", gduFolder("mod", gduFile("x", 4, 1)))),
		gduFolder("Documents", gduFile("new", 0, 1), gduFolder("old-videos", gduFile("x", 9, 700))),
		gduFolder("Library", gduFolder("Application Support", gduFile("x", 20, 900))),
	}
}

func TestReport_Text(t *testing.T) {
	inUTC(t)
	data := reportable(t, "/homes/me", npmProtected, everySection()...)
	const before = `
Scanned 2023-11-14 22:13. Ages are counted up to then.

Stale build output: 1 project, 30 GiB, idle for more than 90 days
  Removing all of it would free about 30 GiB.
  Clones, snapshots and later changes can make that less.
      30 GiB  412 days idle  ~/Projects/shop
              Holds node_modules. Last activity 2022-09-28.
  Active projects, not listed: 1 project, 7.0 GiB
  Unknown owner, so not called stale: 1 folder, 1.0 GiB. Reason: no project is
  known to own it.
`
	const unclear = `
Build output with unknown activity or owner
     1.0 GiB  ~/loose/node_modules
              Holds node_modules. Activity unknown: no project is known to own
              it.
`
	const after = `
Tool caches: 2 folders, 6.0 GiB total, 2.0 GiB protected, 4.0 GiB eligible for
cleanup
  Removing what is eligible would free about 4.0 GiB.
  Clones, snapshots and later changes can make that less.
     4.0 GiB  ~/go/pkg/mod
              In use, don't clear wholesale. Its cleanup command clears all of
              it.
              Command: go clean -modcache
     2.0 GiB  protected  ~/.npm
              The config protects ~/.npm.
  Each command cleans the cache that its tool is set to use, which may not be
  the listed folder.

User data that may be unused: 1 folder, 9.0 GiB
  Removing all of it would free about 9.0 GiB.
  Clones, snapshots and later changes can make that less.
  Folders of at least 1.0 GiB, not modified for more than 365 days. Check them
  before you act.
  Large files last used long ago: none. Last use unknown: 1 folder, 9.0 GiB.
     9.0 GiB  700 days old  ~/Documents/old-videos
              Newest file 2021-12-14. Last use unknown: this system has no
              Spotlight.

Review by hand: 1 folder, 20 GiB
      20 GiB  ~/Library/Application Support
              Programs keep their data here. Review it by hand.

Sizes are allocated space, not a promise of what would be freed. A file with
hard links in several rows is in the size of each, but only once in the total of
a section. This report changed nothing.
`
	head := "Index " + currentOf(t, data)
	if out, want := reported(t), head+before+after; out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
	if out, want := reported(t, "--all"), head+before+unclear+after; out != want {
		t.Errorf("--all printed\n%swant\n%s", out, want)
	}
}

func TestFiles_Text(t *testing.T) {
	inUTC(t)
	data := reportable(t, "/homes/me", mirrors, mixedHome()...)
	want := "Index " + currentOf(t, data) + `
Scanned 2023-11-14 22:13. Ages are counted up to then.

Large old files: 2 files, 12 GiB
  Single files of at least 1.0 GiB in your user data, not modified for more than
  365 days. Check them before you act.
  Not modified for more than 90 days: 3 files, 15 GiB
  Not modified for more than 180 days: 3 files, 15 GiB
  Not modified for more than 365 days: 2 files, 12 GiB
  These counts go by modification time only. They include files that are left
  out below for a recent use or change.
  Last used long ago: none. Last use unknown or not checked: 2 files, 12 GiB.
  With an archive route: 1 file, 10 GiB. Without one: 1 file, 2.0 GiB. This only
  tells whether a mirror in the config covers the folder of the file.
      10 GiB  500 days old  ~/Downloads/holiday.mov
              Modified 2022-07-02. Last use unknown: this system has no
              Spotlight. Archive route: nas.
     2.0 GiB  400 days old  ~/Movies/odd\x1b[2J\u202e` + "\ufffd" + `
              Modified 2022-10-10. Last use unknown: this system has no
              Spotlight. No archive route.
  Also old, but not listed because only 100 MB to 1.0 GiB are allocated: 1 file,
  512 MiB
  Not looked into, because "diskmap report" judges them as a whole: 1 folder,
  4.0 GiB. If it leaves one out for a recent use, the other old files in it are
  in neither list.

Sizes are allocated space, not a promise of what would be freed. A file with
several hard links is listed once. This report changed nothing.
`
	if out := filed(t); out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
}

const (
	scanTimes = `,"finished_at":"2023-11-14T22:13:20Z","ages_until":"2023-11-14T22:13:20Z",`
)

func TestJSON_Report(t *testing.T) {
	inUTC(t)
	data := reportable(t, "/homes/me", npmProtected, everySection()...)
	const loose = `{"path":"/homes/me/loose/node_modules","allocated_bytes":1073741824,"protected_by":null,"message":"Holds node_modules. Activity unknown: no project is known to own it.",` +
		`"files_only":false,"incomplete":false,"holds":["node_modules"],"last_activity_at":null,"idle_days":null,"activity_unknown":"no-owner"}`
	for _, tc := range []struct{ args, unclear string }{
		{"--json", `"truncated":true,"rows":[]`},
		{"--json --all", `"truncated":false,"rows":[` + loose + `]`},
	} {
		want := `{"schema":1,"command":"report","status":"ok","data":{"index":{"path":` + quoted(t, currentOf(t, data)) + `}` + scanTimes +
			`"rules":{"stale_days":90,"nas_after_days":365,"min_unused_bytes":1073741824},` +
			`"stale":{"total_count":1,"allocated_bytes":32212254720,"protected_bytes":0,"truncated":false,"rows":[` +
			`{"path":"/homes/me/Projects/shop","allocated_bytes":32212254720,"protected_by":null,"message":"Holds node_modules. Last activity 2022-09-28.",` +
			`"files_only":false,"incomplete":false,"holds":["node_modules"],"last_activity_at":"2022-09-28T22:13:20Z","idle_days":412,"activity_unknown":null}],` +
			`"estimate":{"reclaimable_bytes":32212254720,"kept_by_links_bytes":0,"unsure":[]}},` +
			`"active":{"total_count":1,"allocated_bytes":7516192768},` +
			`"unclear":{"total_count":1,"allocated_bytes":1073741824,"protected_bytes":0,` + tc.unclear + `,"reasons":[{"reason":"no-owner","total_count":1,"allocated_bytes":1073741824}]},` +
			`"caches":{"total_count":2,"allocated_bytes":6442450944,"protected_bytes":2147483648,"truncated":false,"rows":[` +
			`{"path":"/homes/me/go/pkg/mod","allocated_bytes":4294967296,"protected_by":null,"message":"In use, don't clear wholesale. Its cleanup command clears all of it.",` +
			`"files_only":false,"incomplete":false,"in_use":true,"command":"go clean -modcache"},` +
			`{"path":"/homes/me/.npm","allocated_bytes":2147483648,"protected_by":{"path":"/homes/me/.npm"},"message":"The config protects ~/.npm.",` +
			`"files_only":false,"incomplete":false,"in_use":false,"command":null}],` +
			`"estimate":{"reclaimable_bytes":4294967296,"kept_by_links_bytes":0,"unsure":[]}},` +
			`"unused":{"total_count":1,"allocated_bytes":9663676416,"protected_bytes":0,"truncated":false,"rows":[` +
			`{"path":"/homes/me/Documents/old-videos","allocated_bytes":9663676416,"protected_by":null,"message":"Newest file 2021-12-14. Last use unknown: this system has no Spotlight.",` +
			`"files_only":false,"incomplete":false,"newest_file_at":"2021-12-14T22:13:20Z","age_days":700,"last_used_at":null,"last_use_unknown":"not-supported","large_file_count":1,"dated_file_count":0}],` +
			`"estimate":{"reclaimable_bytes":9663676416,"kept_by_links_bytes":0,"unsure":[]},` +
			`"with_last_use":{"total_count":0,"allocated_bytes":0,"protected_bytes":0},"without_last_use":{"total_count":1,"allocated_bytes":9663676416,"protected_bytes":0},` +
			`"used_recently":{"total_count":0,"allocated_bytes":0},"changed_recently":{"total_count":0,"allocated_bytes":0},"undecided_count":0},` +
			`"review":{"total_count":1,"allocated_bytes":21474836480,"protected_bytes":0,"truncated":false,"rows":[` +
			`{"path":"/homes/me/Library/Application Support","allocated_bytes":21474836480,"protected_by":null,"message":"Programs keep their data here. Review it by hand.","files_only":false,"incomplete":false}]}},` +
			`"warnings":[],"error":null}` + "\n"
		out := reported(t, strings.Fields(tc.args)...)
		if out != want {
			t.Errorf("%s: printed\n%swant\n%s", tc.args, out, want)
		}
		decoded(t, out)
	}
}

func TestJSON_ReportWithoutRows(t *testing.T) {
	data := reportable(t, "/homes/me", "", gduFile("new", 0, 1))
	const total = `"total_count":0,"allocated_bytes":0`
	const section = total + `,"protected_bytes":0,"truncated":false,"rows":[]`
	const use = `"with_last_use":{` + total + `,"protected_bytes":0},"without_last_use":{` + total + `,"protected_bytes":0},"used_recently":{` + total + `},"changed_recently":{` + total + `}`
	head := `"status":"ok","data":{"index":{"path":` + quoted(t, currentOf(t, data)) + `}` + scanTimes
	want := `{"schema":1,"command":"report",` + head + `"rules":{"stale_days":90,"nas_after_days":365,"min_unused_bytes":1073741824},` +
		`"stale":{` + section + `,"estimate":null},"active":{` + total + `},"unclear":{` + section + `,"reasons":[]},"caches":{` + section + `,"estimate":null},` +
		`"unused":{` + section + `,"estimate":null,` + use + `,"undecided_count":0},"review":{` + section + `}},"warnings":[],"error":null}` + "\n"
	for _, args := range [][]string{{"report", "--json"}, {"report", "--json", "--all"}} {
		if out, stderr, code := diskmap(t, args...); out != want || stderr != "" || code != 0 {
			t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
		}
	}
	decoded(t, want)
	want = `{"schema":1,"command":"files",` + head + `"days":365,"min_unused_bytes":1073741824,"files":{` + section + `},` +
		`"not_modified":[{"days":90,` + total + `},{"days":180,` + total + `},{"days":365,` + total + `}],` + use +
		`,"with_route":{` + total + `,"protected_bytes":0},"without_route":{` + total + `,"protected_bytes":0},"undecided":{"reason":"undated",` + total + `},` +
		`"too_small":{` + total + `},"in_packages":{` + total + `},"in_old_folders":{` + total + `}},"warnings":[],"error":null}` + "\n"
	out, stderr, code := diskmap(t, "files", "--json")
	if out != want || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
	}
	decoded(t, out)
}

func TestJSON_Files(t *testing.T) {
	inUTC(t)
	data := reportable(t, "/homes/me", "[protect]\npaths = [\"~/Downloads/holiday.mov\"]\n"+mirrors, mixedHome()...)
	const known = `"with_last_use":{"total_count":0,"allocated_bytes":0,"protected_bytes":0},`
	want := `{"schema":1,"command":"files","status":"ok","data":{"index":{"path":` + quoted(t, currentOf(t, data)) + `}` + scanTimes + `"days":120,"min_unused_bytes":1073741824,` +
		`"files":{"total_count":3,"allocated_bytes":16106127360,"protected_bytes":10737418240,"truncated":false,"rows":[` +
		`{"path":"/homes/me/Downloads/holiday.mov","allocated_bytes":10737418240,"protected_by":{"path":"/homes/me/Downloads/holiday.mov"},"message":"Modified 2022-07-02. Last use unknown: this system has no Spotlight. The config protects ~/Downloads/holiday.mov.",` +
		`"modified_at":"2022-07-02T22:13:20Z","age_days":500,"last_used_at":null,"last_use_unknown":"not-supported","mirror_destinations":["nas"]},` +
		`{"path":"/homes/me/Downloads/talk.mp4","allocated_bytes":3221225472,"protected_by":null,"message":"Modified 2023-04-28. Last use unknown: this system has no Spotlight. Archive route: nas.",` +
		`"modified_at":"2023-04-28T22:13:20Z","age_days":200,"last_used_at":null,"last_use_unknown":"not-supported","mirror_destinations":["nas"]},` +
		`{"path":` + quoted(t, "/homes/me/Movies/odd\x1b[2J\u202e\ufffd") + `,"allocated_bytes":2147483648,"protected_by":null,"message":"Modified 2022-10-10. Last use unknown: this system has no Spotlight. No archive route.",` +
		`"modified_at":"2022-10-10T22:13:20Z","age_days":400,"last_used_at":null,"last_use_unknown":"not-supported","mirror_destinations":[]}]},` +
		`"not_modified":[{"days":90,"total_count":3,"allocated_bytes":16106127360},{"days":120,"total_count":3,"allocated_bytes":16106127360},` +
		`{"days":180,"total_count":3,"allocated_bytes":16106127360},{"days":365,"total_count":2,"allocated_bytes":12884901888}],` + known +
		`"without_last_use":{"total_count":3,"allocated_bytes":16106127360,"protected_bytes":10737418240},"used_recently":{"total_count":0,"allocated_bytes":0},"changed_recently":{"total_count":0,"allocated_bytes":0},` +
		`"with_route":{"total_count":2,"allocated_bytes":13958643712,"protected_bytes":10737418240},"without_route":{"total_count":1,"allocated_bytes":2147483648,"protected_bytes":0},` +
		`"undecided":{"reason":"undated","total_count":0,"allocated_bytes":0},"too_small":{"total_count":1,"allocated_bytes":536870912},` +
		`"in_packages":{"total_count":0,"allocated_bytes":0},"in_old_folders":{"total_count":1,"allocated_bytes":4294967296}},"warnings":[],"error":null}` + "\n"
	out := filed(t, "--days", "120", "--json")
	if out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
	decoded(t, out)
}

// rowsOf returns the paths in a section, its total and whether it is cut.
func rowsOf(t *testing.T, out, name string) (paths []string, total int, cut bool) {
	t.Helper()
	section := decoded(t, out)["data"].(map[string]any)[name].(map[string]any)
	for _, row := range section["rows"].([]any) {
		paths = append(paths, row.(map[string]any)["path"].(string))
	}
	return paths, int(section["total_count"].(float64)), section["truncated"].(bool)
}

func TestJSON_ReportAndFilesAreCutLikeTheText(t *testing.T) {
	entries := append(sampleHome(), gduFile("new", 0, 1))
	for i := range 12 {
		entries = append(entries, gduFile("video-"+string(rune('a'+i)), float64(i+1), 500))
	}
	reportable(t, "/homes/me", "", entries...)
	for name, print := range map[string]func(*testing.T, ...string) string{"stale": reported, "files": filed} {
		for _, flags := range [][]string{nil, {"--all"}} {
			paths, total, cut := rowsOf(t, print(t, append(flags, "--json")...), name)
			if all := flags != nil; total != 12 || cut == all || all && len(paths) != 12 || !all && len(paths) != 10 {
				t.Errorf("%s %v: %d of %d rows, cut = %v", name, flags, len(paths), total, cut)
			}
			text, from := print(t, flags...), 0
			for _, path := range paths {
				place := "  ~" + strings.NewReplacer("/homes/me", "", "\x1b", `\x1b`, "\u202e", `\u202e`).Replace(path) + "\n"
				at := strings.Index(text[from:], place)
				if at < 0 {
					t.Errorf("%s %v: %q is not in this place in the text", name, flags, path)
					continue
				}
				from += at
			}
		}
	}
}

func TestJSON_ReportWarnings(t *testing.T) {
	data := reportable(t, "/homes/me/Documents", "[rules]\nstale_days = 1000\n", gduFile("new", 0, 1))
	got := decoded(t, reported(t, "--json"))["warnings"].([]any)
	var codes []string
	for _, w := range got {
		codes = append(codes, w.(map[string]any)["code"].(string))
	}
	if !slices.Equal(codes, []string{"rules-changed", "below-home"}) || !strings.HasSuffix(got[0].(map[string]any)["message"].(string), "run: diskmap classify '"+currentOf(t, data)+"'") {
		t.Errorf("got %v", got)
	}

	budgeted(t, data, "")
	indexed(t, data, 0, nil)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	envelope := decoded(t, reported(t, "--json"))
	first := envelope["warnings"].([]any)[0].(map[string]any)
	if result := envelope["data"].(map[string]any); first["code"] != "scan-end-unknown" || result["finished_at"] != nil || result["ages_until"] == nil {
		t.Errorf("got %v", envelope)
	}
	files := decoded(t, filed(t, "--json"))["data"].(map[string]any)
	if reason := files["undecided"].(map[string]any)["reason"]; reason != "not-recorded" {
		t.Errorf("reason = %v", reason)
	}
}

func TestJSON_LastUse(t *testing.T) {
	used := time.Date(2020, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		row          report.Row
		folder, file string
	}{
		{report.Row{LastUse: report.LastUse{Files: 2, Dated: 2, Latest: used}},
			`"last_used_at":"2020-05-01T12:00:00Z","last_use_unknown":null,"large_file_count":2,"dated_file_count":2`,
			`"last_used_at":"2020-05-01T12:00:00Z","last_use_unknown":null`},
		{report.Row{LastUse: report.LastUse{Files: 2, Dated: 1, Latest: used}, Unknown: report.NoDate},
			`"last_used_at":"2020-05-01T12:00:00Z","last_use_unknown":"no-date","large_file_count":2,"dated_file_count":1`,
			`"last_used_at":null,"last_use_unknown":"no-date"`},
	} {
		for want, row := range map[string]any{tc.folder: unusedJSON(tc.row), tc.file: fileJSON(tc.row)} {
			var out strings.Builder
			if err := writeJSON(&out, envelope{Data: row}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), want) {
				t.Errorf("printed\n%swithout\n%s", &out, want)
			}
			decoded(t, out.String())
		}
	}
}

func TestJSON_ReportErrors(t *testing.T) {
	data, err := filepath.EvalSymlinks(t.TempDir()) // a path in the arguments is resolved
	if err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "")
	path := indexed(t, data, scanEnd, nil)
	missing := filepath.Join(data, "missing.db")
	const days = `invalid value "0" for flag -days: must be a whole number of days from 1 to 36500`
	for _, tc := range []struct{ args, code, message string }{
		{"report --json", "unclassified", "the index is not classified yet. To classify it, run: diskmap classify '" + path + "'"},
		{"files --json", "unclassified", "the index is not classified yet. To classify it, run: diskmap classify '" + path + "'"},
		{"report --json " + missing, "failed", "lstat " + missing + ": no such file or directory"},
		{"files --json " + missing, "failed", "lstat " + missing + ": no such file or directory"},
		{"report --json a b", "usage", "usage: " + usageReport},
		{"files --json a b", "usage", "usage: " + usageFiles},
		{"files --days 0 --json", "usage", days},
		{"diff --json", "failed", "a comparison needs two indexes, and data_dir has 1. Make one with \"diskmap scan [folder...]\""},
		{"diff --json a", "usage", "usage: " + usageDiff},
		{"diff --wrong --json", "usage", "flag provided but not defined: -wrong"},
	} {
		args := strings.Fields(tc.args)
		want := `{"schema":1,"command":"` + args[0] + `","status":"error","data":null,"warnings":[],"error":{"code":"` + tc.code + `","message":` + quoted(t, tc.message) + "}}\n"
		out, stderr, code := diskmap(t, args...)
		if out != want || code != 1 || !strings.HasSuffix(stderr, "diskmap: "+tc.message+"\n") {
			t.Errorf("%s: exit code %d, stderr %q, printed\n%swant\n%s", tc.args, code, stderr, out, want)
		}
		decoded(t, out)
		args = strings.Fields(strings.ReplaceAll(tc.args, "--json", ""))
		if out, text, code := diskmap(t, args...); out != "" || code != 1 || text != stderr {
			t.Errorf("%v: exit code %d, printed %q, stderr %q, and with --json %q", args, code, out, text, stderr)
		}
	}
}

func TestJSON_StoppedReportAndDiff(t *testing.T) {
	data := reportable(t, "/homes/me", "", sampleHome()...)
	indexed(t, data, scanEnd, nil)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	args := []string{"--json"}
	for command, run := range map[string]func(io.Writer) error{
		"report": func(out io.Writer) error { return printReport(ctx, args, nil, out) },
		"files":  func(out io.Writer) error { return printFiles(ctx, args, nil, out) },
		"diff":   func(out io.Writer) error { return printDiff(ctx, args, out) },
	} {
		var out strings.Builder
		what := "report"
		if command == "diff" {
			what = "comparison"
		}
		err := withJSONError(&out, command, args, run(&out))
		want := `{"schema":1,"command":"` + command + `","status":"error","data":null,"warnings":[],"error":{"code":"interrupted","message":"` + what + ` stopped: context canceled"}}` + "\n"
		if !errors.Is(err, context.Canceled) || out.String() != want {
			t.Errorf("err = %v, printed\n%swant\n%s", err, &out, want)
		}
		decoded(t, out.String())
	}
}

// exact returns the bytes of the only path in a section.
func exact(t *testing.T, out, name string) string {
	t.Helper()
	rows := decoded(t, out)["data"].(map[string]any)[name].(map[string]any)["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("%s has %d rows in\n%s", name, len(rows), out)
	}
	raw, err := base64.StdEncoding.DecodeString(rows[0].(map[string]any)["path_base64"].(string))
	if err != nil || rows[0].(map[string]any)["path"] != strings.ToValidUTF8(string(raw), "\ufffd") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	return string(raw)
}

func TestJSON_IndexedNamesThatAreNotUTF8(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	indexed(t, data, scanEnd, nil)
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	old, size := int64(scanEnd-800*24*60*60), int64(2<<30)
	if err := errors.Join(
		w.AddDir(index.Dir{ID: 1, Name: "/homes/me"}),
		w.AddFile(index.File{Dir: 1, Name: "new", Mtime: scanEnd}),
		w.AddFile(index.File{Dir: 1, Name: "film\xe9.mov", Size: size, Allocated: size, Mtime: old}),
		w.AddDir(index.Dir{ID: 2, Parent: 1, Name: "caf\xe9"}),
		w.AddFile(index.File{Dir: 2, Name: "x", Size: 2 * size, Allocated: 2 * size, Mtime: old}),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/homes/me"}, FinishedAt: scanEnd, Scope: &index.Scope{OneFilesystem: true}}); err != nil {
		t.Fatal(err)
	}
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if path := exact(t, reported(t, "--json"), "unused"); path != "/homes/me/caf\xe9" {
		t.Errorf("report: %q", path)
	}
	if path := exact(t, filed(t, "--json"), "files"); path != "/homes/me/film\xe9.mov" {
		t.Errorf("files: %q", path)
	}
	rows := decoded(t, compared(t, "--json"))["data"].(map[string]any)["increases"].(map[string]any)["rows"].([]any)
	if row := rows[0].(map[string]any); row["path"] != "/homes/me/caf\ufffd" || row["path_base64"] != base64.StdEncoding.EncodeToString([]byte("/homes/me/caf\xe9")) {
		t.Errorf("diff: %v", row)
	}
}

func TestJSON_ScannedNamesThatAreNotUTF8(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, folder := t.TempDir(), filepath.Join(home, "caf\xe9")
	if err := os.Mkdir(folder, 0o700); errors.Is(err, syscall.EILSEQ) {
		t.Skip("this file system only takes names that are valid UTF-8")
	} else if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := errors.Join(os.WriteFile(filepath.Join(home, "new"), nil, 0o600),
		os.WriteFile(config, fmt.Appendf(nil, "data_dir = %q\n[scan]\nroots = [%q]\n[rules]\nmin_unused_size = '1 KiB'\n", data, home), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", config)
	t.Setenv("HOME", home)
	old := time.Now().AddDate(-3, 0, 0)
	for range 2 { // the file is only in the second scan
		if _, stderr, code := diskmap(t, "scan"); code != 0 {
			t.Fatalf("exit code %d, stderr %q", code, stderr)
		}
		file := filepath.Join(folder, "x")
		if err := errors.Join(os.WriteFile(file, make([]byte, 64<<10), 0o600), os.Chtimes(file, old, old)); err != nil {
			t.Fatal(err)
		}
	}
	for command, section := range map[string]string{"report": "unused", "diff": "increases"} {
		out, stderr, code := diskmap(t, command, "--json")
		if path := exact(t, out, section); path != folder || stderr != "" || code != 0 {
			t.Errorf("%s: %q, exit code %d, stderr %q", command, path, code, stderr)
		}
	}
}

func TestJSON_Estimate(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(
		w.AddDir(index.Dir{ID: 1, Name: "/homes/me"}),
		w.AddDir(index.Dir{ID: 2, Parent: 1, Name: ".npm"}),
		w.AddFile(index.File{Dir: 2, Name: "linked", Size: 4096, Allocated: 4096, Mtime: scanEnd, Dev: 1, Ino: 1, Nlink: 2}),
		w.AddFile(index.File{Dir: 2, Name: "sparse", Size: 1 << 20, Allocated: 8192, Mtime: scanEnd, Dev: 1, Ino: 2, Nlink: 1}),
		w.AddSkip(2, index.Unreadable),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/homes/me"}, FinishedAt: scanEnd, Scope: &index.Scope{OneFilesystem: true}}); err != nil {
		t.Fatal(err)
	}
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	out := reported(t, "--json")
	for _, want := range []string{`"estimate":{"reclaimable_bytes":8192,"kept_by_links_bytes":4096,"unsure":["incomplete","thin-files"]}`, `"files_only":false,"incomplete":true,"in_use":false`} {
		if !strings.Contains(out, want) {
			t.Errorf("printed\n%swithout\n%s", out, want)
		}
	}
	decoded(t, out)
}

// has checks that out has each of these pieces of JSON.
func has(t *testing.T, out string, wants ...string) {
	t.Helper()
	decoded(t, out)
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("printed\n%swithout\n%s", out, want)
		}
	}
}

func TestJSON_WhatIsLeftOut(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := time.Unix(scanEnd-800*24*60*60, 0)
	real := func(name string, gib int64, at time.Time) {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600), os.Truncate(path, gib<<30), os.Chtimes(path, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	real("used/x", 3, old)
	real("edited/x", 2, time.Now())
	real("used.mov", 6, old)
	real("edited.mov", 7, time.Now())
	reportable(t, root, "", gduFile("new", 0, 1), gduFile("used.mov", 6, 800), gduFile("edited.mov", 7, 800),
		gduFolder("used", gduFile("x", 3, 800)), gduFolder("edited", gduFile("x", 2, 800)),
		gduFolder("lib.photoslibrary", gduFile("x", 5, 800), gduFile("new", 0, 1)),
		`[{"name":"locked","read_error":true},`+gduFile("x", 4, 800)+`]`)
	t.Setenv("HOME", root)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	usedNow := func(_ context.Context, paths []string) ([]time.Time, error) {
		return slices.Repeat([]time.Time{time.Unix(scanEnd, 0)}, len(paths)), nil
	}
	var folders, files strings.Builder
	if err := errors.Join(printReport(t.Context(), []string{"--json"}, usedNow, &folders), printFiles(t.Context(), []string{"--json"}, usedNow, &files)); err != nil {
		t.Fatal(err)
	}
	has(t, folders.String(), `"used_recently":{"total_count":1,"allocated_bytes":3221225472},"changed_recently":{"total_count":1,"allocated_bytes":2147483648},"undecided_count":1}`)
	has(t, files.String(), `"used_recently":{"total_count":1,"allocated_bytes":6442450944},"changed_recently":{"total_count":1,"allocated_bytes":7516192768}`,
		`"in_packages":{"total_count":2,"allocated_bytes":9663676416}`, `"in_old_folders":{"total_count":2,"allocated_bytes":5368709120}`)
}

func TestJSON_ProtectionUnchecked(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(root, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	reportable(t, "/homes/me", fmt.Sprintf("[protect]\npaths = [%q]\n", loop+"/a"), gduFile("new", 0, 1))
	want := `"warnings":[{"code":"protection-unchecked","message":` +
		quoted(t, loop+"/a, which the config protects, can't be checked (too many levels of symbolic links). Rows are marked by its name only.") + `}]`
	has(t, reported(t, "--json"), want)
	has(t, filed(t, "--json"), want)
}
