package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
)

func developed(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := printDev(t.Context(), args, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

type devFile struct {
	path string
	mib  int64
	days int64
	ino  uint64 // of a hard link
}

// devTree makes a classified index of a home folder with these files. rules go into the config.
func devTree(t *testing.T, rules string, files ...devFile) (data string) {
	t.Helper()
	const root = "/homes/me"
	data = reportable(t, root, rules, gduFile("new", 0, 1))
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	var folder func(path string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			d := index.Dir{Name: path}
			if path != root {
				d.Parent, d.Name = folder(filepath.Dir(path)), filepath.Base(path)
			}
			d.ID = int64(len(ids) + 1)
			ids[path] = d.ID
			if err := w.AddDir(d); err != nil {
				t.Fatal(err)
			}
		}
		return ids[path]
	}
	for i, f := range files {
		file := index.File{Dir: folder(filepath.Dir(filepath.Join(root, f.path))), Name: filepath.Base(f.path), Size: f.mib << 20, Allocated: f.mib << 20,
			Mtime: scanEnd - f.days*24*60*60, Dev: 1, Ino: uint64(100 + i), Nlink: 1}
		if f.ino != 0 {
			file.Ino, file.Nlink = f.ino, 3
		}
		if err := w.AddFile(file); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Finish(index.Scan{Source: "walk", Roots: []string{root}, FinishedAt: scanEnd, Scope: &index.Scope{OneFilesystem: true}}); err != nil {
		t.Fatal(err)
	}
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	return data
}

// devIndex has a pnpm store and two projects with a hard link to one file.
func devIndex(t *testing.T) (data string) {
	t.Helper()
	return devTree(t, npmProtected, []devFile{
		{"work/shop/.git/HEAD", 0, 412, 0},
		{"work/shop/package.json", 0, 412, 0},
		{"work/shop/node_modules/react", 1024, 1, 1},
		{"work/shop/node_modules/own", 2048, 1, 0},
		{"work/shop/cart/package.json", 0, 412, 0},
		{"work/shop/cart/node_modules/x", 1024, 1, 0},
		{"work/shop/cart/dist/x", 512, 1, 0},
		{"work/api/package.json", 0, 3, 0},
		{"work/api/node_modules/react", 1024, 1, 1},
		{"loose/node_modules/x", 256, 1, 0},
		{"Library/pnpm/store/react", 1024, 1, 1},
		{"Library/pnpm/store/x", 5120, 5, 0},
		{"go/pkg/mod/x", 4096, 2, 0},
		{".npm/x", 2048, 9, 0},
	}...)
}

func TestDev_Text(t *testing.T) {
	inUTC(t)
	data := devIndex(t)
	before := tree(t, data)
	want := "Index " + currentOf(t, data) + `
Scanned 2023-11-14 22:13. Ages are counted up to then.

Developer tooling: 16 GiB, each file counted once
  Project dependencies   4.3 GiB  3 folders in 2 projects, 1 of unknown owner
  Build output           512 MiB  1 folder in 1 project
  Shared stores           10 GiB  2 folders
  Caches                 2.0 GiB  1 folder
  Installed toolchains      none
  1.0 GiB of the project dependencies are hard links to files in a shared store.
  They are in the size of both, but only once in the total.
  pnpm, uv and bun can clone files into projects, such as on APFS. A scan can't
  see clones, so those count in every place and the total can be too high.

Project dependencies
     4.0 GiB  project idle 412 days  ~/work/shop
              Holds node_modules. Last activity 2022-09-28.
     1.0 GiB  project idle 3 days  ~/work/api
              Holds node_modules. Last activity 2023-11-11.
     256 MiB  ~/loose/node_modules
              Holds node_modules. Owner unknown: no project file found above it.

Build output
     512 MiB  project idle 412 days  ~/work/shop
              Holds dist. Last activity 2022-09-28.

Shared stores
  Several projects can use these, so they have no owner.
     6.0 GiB  ~/Library/pnpm/store
              pnpm. Newest file 2023-11-13.
     4.0 GiB  ~/go/pkg/mod
              go-mod. Newest file 2023-11-12.
              To see which folder it uses: go env GOMODCACHE

Caches
  Every other folder in ~/Library/Caches and ~/.cache is here, also of programs
  that aren't developer tools.
     2.0 GiB  protected  ~/.npm
              npm. Newest file 2023-11-05. The config protects ~/.npm.

May be unused
  This is only evidence, and nothing here says that any of it can go. Only
  go.mod, package.json, Cargo.toml and pyproject.toml count as project files.
  Dependencies and build output of 1 project idle for over 90 days: 4.5 GiB
  1 folder with no project file found above it: 256 MiB
  3.8 GiB of this is held only by these folders.
  Clones, snapshots and later changes can make that less.

Stores, caches and toolchains are only looked for in their default places in
your home folder. A tool can be set to use another one. Sizes are allocated
space, not a promise of more free space. A file with hard links in several rows
is in the size of each, but only once in the total of a section. This report
changed nothing.
`
	out := developed(t)
	if out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
	if all := developed(t, "--all"); all != out {
		t.Errorf("--all printed\n%s", all)
	}
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestJSON_Dev(t *testing.T) {
	inUTC(t)
	data := devIndex(t)
	want := `{"schema":1,"command":"dev","status":"ok","data":{"index":{"path":` + quoted(t, currentOf(t, data)) + `}` + scanTimes + `"rules":{"stale_days":90},` +
		`"total":{"allocated_bytes":16911433728,"shared_with_stores_bytes":1073741824,"unsure":["clones-unknown"]},` +
		`"dependencies":{"total_count":3,"allocated_bytes":4563402752,"protected_bytes":0,"truncated":false,"rows":[` +
		`{"path":"/homes/me/work/shop","allocated_bytes":4294967296,"protected_by":null,"message":"Holds node_modules. Last activity 2022-09-28.","files_only":false,"incomplete":false,` +
		`"holds":["node_modules"],"tool":null,"owner":{"path":"/homes/me/work/shop"},"owner_unknown":null,"last_activity_at":"2022-09-28T22:13:20Z","idle_days":412,"activity_unknown":null,"newest_file_at":null,"inspect":null},` +
		`{"path":"/homes/me/work/api","allocated_bytes":1073741824,"protected_by":null,"message":"Holds node_modules. Last activity 2023-11-11.","files_only":false,"incomplete":false,` +
		`"holds":["node_modules"],"tool":null,"owner":{"path":"/homes/me/work/api"},"owner_unknown":null,"last_activity_at":"2023-11-11T22:13:20Z","idle_days":3,"activity_unknown":null,"newest_file_at":null,"inspect":null},` +
		`{"path":"/homes/me/loose/node_modules","allocated_bytes":268435456,"protected_by":null,"message":"Holds node_modules. Owner unknown: no project file found above it.","files_only":false,"incomplete":false,` +
		`"holds":["node_modules"],"tool":null,"owner":null,"owner_unknown":"no-project-file","last_activity_at":null,"idle_days":null,"activity_unknown":null,"newest_file_at":null,"inspect":null}]},` +
		`"build_output":{"total_count":1,"allocated_bytes":536870912,"protected_bytes":0,"truncated":false,"rows":[` +
		`{"path":"/homes/me/work/shop","allocated_bytes":536870912,"protected_by":null,"message":"Holds dist. Last activity 2022-09-28.","files_only":false,"incomplete":false,` +
		`"holds":["dist"],"tool":null,"owner":{"path":"/homes/me/work/shop"},"owner_unknown":null,"last_activity_at":"2022-09-28T22:13:20Z","idle_days":412,"activity_unknown":null,"newest_file_at":null,"inspect":null}]},` +
		`"stores":{"total_count":2,"allocated_bytes":10737418240,"protected_bytes":0,"truncated":false,"rows":[` +
		`{"path":"/homes/me/Library/pnpm/store","allocated_bytes":6442450944,"protected_by":null,"message":"pnpm. Newest file 2023-11-13.","files_only":false,"incomplete":false,` +
		`"holds":["pnpm"],"tool":"pnpm","owner":null,"owner_unknown":null,"last_activity_at":null,"idle_days":null,"activity_unknown":null,"newest_file_at":"2023-11-13T22:13:20Z","inspect":null},` +
		`{"path":"/homes/me/go/pkg/mod","allocated_bytes":4294967296,"protected_by":null,"message":"go-mod. Newest file 2023-11-12.","files_only":false,"incomplete":false,` +
		`"holds":["go-mod"],"tool":"go-mod","owner":null,"owner_unknown":null,"last_activity_at":null,"idle_days":null,"activity_unknown":null,"newest_file_at":"2023-11-12T22:13:20Z","inspect":"go env GOMODCACHE"}]},` +
		`"caches":{"total_count":1,"allocated_bytes":2147483648,"protected_bytes":2147483648,"truncated":false,"rows":[` +
		`{"path":"/homes/me/.npm","allocated_bytes":2147483648,"protected_by":{"path":"/homes/me/.npm"},"message":"npm. Newest file 2023-11-05. The config protects ~/.npm.","files_only":false,"incomplete":false,` +
		`"holds":["npm"],"tool":"npm","owner":null,"owner_unknown":null,"last_activity_at":null,"idle_days":null,"activity_unknown":null,"newest_file_at":"2023-11-05T22:13:20Z","inspect":null}]},` +
		`"toolchains":{"total_count":0,"allocated_bytes":0,"protected_bytes":0,"truncated":false,"rows":[]},"maybe_unused":{"stale_projects":{"total_count":1,"allocated_bytes":4831838208},` +
		`"no_owner":{"total_count":1,"allocated_bytes":268435456},"protected":{"total_count":0,"allocated_bytes":0},"held_only_here_bytes":4026531840,"unsure":[]}},"warnings":[],"error":null}` + "\n"
	out, stderr, code := diskmap(t, "dev", "--json")
	if out != want || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
	}
	decoded(t, out)
}

// The commands to look for are those that a report shows for the same index.
func TestDev_GivesNoAdvice(t *testing.T) {
	entries := []string{gduFolder("app", gduFile("package.json", 0, 412), gduFolder("node_modules", gduFile("x", 1, 1)))}
	known := slices.Concat(slices.Collect(maps.Keys(classify.CachePaths())), slices.Collect(maps.Keys(classify.ToolDataPaths())))
	for path := range classify.ToolchainPaths() {
		known = append(known, path+"/go1.22.1") // a name that all of them accept
	}
	for _, path := range known {
		names := strings.Split(path, "/")
		entry := gduFile("x", 1, 1)
		for _, name := range slices.Backward(names) {
			entry = gduFolder(name, entry)
		}
		entries = append(entries, entry)
	}
	reportable(t, "/homes/me", "", entries...)
	bad := []string{"clean", "prune", "uninstall", "safe", "delete", "remove", "clear", "freed", "orphan", "unused"}
	for _, row := range decoded(t, reported(t, "--all", "--json"))["data"].(map[string]any)["caches"].(map[string]any)["rows"].([]any) {
		if command, ok := row.(map[string]any)["command"].(string); ok && !slices.Contains(bad, command) {
			bad = append(bad, command)
		}
	}
	if len(bad) != 10+7 {
		t.Errorf("not every command is there: %q", bad)
	}
	for _, args := range [][]string{{"--all"}, {"--all", "--json"}} {
		out := notCalledUnused(developed(t, args...))
		if n := strings.Count(out, "/go1.22.1\"") + strings.Count(out, "/go1.22.1\n"); n != 6 {
			t.Errorf("%v: %d of 6 toolchains are in\n%s", args, n, out)
		}
		for _, word := range bad {
			if strings.Contains(out, word) {
				t.Errorf("%v: %q is in\n%s", args, word, out)
			}
		}
	}
}

func TestDev_RowLimit(t *testing.T) {
	var entries []string
	for i := range 12 {
		entries = append(entries, gduFolder(fmt.Sprintf("app-%02d", i), gduFile("package.json", 0, 100), gduFolder("node_modules", gduFile("x", 1, 1))))
	}
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/app-11\"]\n", entries...)
	out := developed(t)
	if strings.Count(out, "~/app-") != 10 || !strings.Contains(out, "\n  and 2 more, 2.0 GiB\n") {
		t.Errorf("printed\n%s", out)
	}
	if paths, total, cut := rowsOf(t, developed(t, "--json"), "dependencies"); len(paths) != 10 || total != 12 || !cut {
		t.Errorf("%d of %d rows, cut = %v", len(paths), total, cut)
	}
	all := developed(t, "--all")
	if strings.Count(all, "project idle 100 days") != 12 || strings.Contains(all, " more, ") || !strings.Contains(all, "\n     1.0 GiB  project idle 100 days  protected  ~/app-11\n") {
		t.Errorf("--all printed\n%s", all)
	}
	if paths, total, cut := rowsOf(t, developed(t, "--json", "--all"), "dependencies"); len(paths) != 12 || total != 12 || cut {
		t.Errorf("--all: %d of %d rows, cut = %v", len(paths), total, cut)
	}
}

func TestDev_NothingFound(t *testing.T) {
	data := reportable(t, "/homes/me/Documents", "", gduFile("new", 0, 1))
	out := developed(t)
	if !strings.Contains(out, "\nDeveloper tooling: none\n  Project dependencies      none\n") || !strings.Contains(out, "toolchains outside\n  the scanned folder show as none") {
		t.Errorf("printed\n%s", out)
	}
	const section = `{"total_count":0,"allocated_bytes":0,"protected_bytes":0,"truncated":false,"rows":[]}`
	has(t, developed(t, "--json", data+"/current.db"), `"total":{"allocated_bytes":0,"shared_with_stores_bytes":0,"unsure":[]},"dependencies":`+section+`,"build_output":`+section+
		`,"stores":`+section+`,"caches":`+section+`,"toolchains":`+section+`,"maybe_unused":{"stale_projects":{"total_count":0,"allocated_bytes":0},"no_owner":{"total_count":0,"allocated_bytes":0},`+
		`"protected":{"total_count":0,"allocated_bytes":0},"held_only_here_bytes":0,"unsure":[]}},"warnings":[{"code":"below-home","message":`+quoted(t, report.InventoryBelowHomeNote)+`}]`)
}

func TestDev_UnknownEvidence(t *testing.T) {
	reportable(t, "/homes/me", "", gduFolder("half", gduFile("package.json", 0, 412), gduFolder("node_modules", gduFile("x", 1, 1)), `[{"name":"src","read_error":true}]`),
		gduFolder(".npm", `{"name":"x","asize":1,"dsize":4096}`))
	has(t, developed(t, "--json"), `"owner":{"path":"/homes/me/half"},"owner_unknown":null,"last_activity_at":null,"idle_days":null,"activity_unknown":"incomplete"`,
		`"message":"npm. Newest file unknown: no file has a usable time."`, `"newest_file_at":null,"inspect":null}]},"toolchains"`)
	out := developed(t)
	if !strings.Contains(out, "\n              npm. Newest file unknown: no file has a usable time.\n") || !strings.Contains(out, "\n     1.0 GiB  ~/half\n") || strings.Contains(out, "0001-") {
		t.Errorf("printed\n%s", out)
	}
}

func TestDev_StoredRules(t *testing.T) {
	data := reportable(t, "/homes/me", "[rules]\nstale_days = 1000\n", gduFile("new", 0, 1))
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "")
	has(t, developed(t, "--json"), `"rules":{"stale_days":1000}`)
	if out := developed(t); !strings.Contains(out, "[rules]") {
		t.Errorf("printed\n%s", out)
	}
}

// Neither an index without a classification nor one of a destination has anything to show, as in a report.
func TestDev_RefusesWhatReportRefuses(t *testing.T) {
	data, err := filepath.EvalSymlinks(t.TempDir()) // a path in the arguments is resolved
	if err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "")
	path := indexed(t, data, scanEnd, nil)
	w, err := index.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddDir(index.Dir{ID: 1, Name: "/mnt/nas"}); err != nil {
		t.Fatal(err)
	}
	nas, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/mnt/nas"}, FinishedAt: scanEnd, Scope: &index.Scope{OneFilesystem: true}, Destination: "nas"})
	if err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{path: `"code":"unclassified"`, nas.Path: `scan of the destination`, "a b": `"code":"usage","message":"usage: ` + usageDev, "--wrong": `"code":"usage"`} {
		out, stderr, code := diskmap(t, append([]string{"dev", "--json"}, strings.Fields(args)...)...)
		if code != 1 || !strings.Contains(out, `"command":"dev","status":"error","data":null`) || !strings.Contains(out, want) {
			t.Errorf("%s: exit code %d, printed\n%s", args, code, out)
		}
		report, text, _ := diskmap(t, append([]string{"report", "--json"}, strings.Fields(args)...)...)
		if !strings.HasPrefix(args, "-") && args != "a b" && (stderr != text || strings.Replace(report, `"report"`, `"dev"`, 1) != out) {
			t.Errorf("%s: printed\n%s%s, and report\n%s%s", args, out, stderr, report, text)
		}
	}
}

// notCalledUnused returns the text in lower case without the phrases that may say "unused".
func notCalledUnused(s string) string {
	return strings.NewReplacer("may be unused", "", "maybe_unused", "").Replace(strings.ToLower(s))
}

func TestDev_MaybeUnused(t *testing.T) {
	const gone = `[{"name":"gone","read_error":true}]`
	modules := func(gib float64, more ...string) string {
		return gduFolder("node_modules", append(more, gduFile("x", gib, 1))...)
	}
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/kept\", \"~/app/node_modules\"]\n",
		gduFolder("shop", gduFile("package.json", 0, 412), modules(4, gone), gduFolder("dist", gduFile("x", 1, 1))),
		gduFolder("app", gduFile("package.json", 0, 412), modules(8), gduFolder("dist", gduFile("x", 1, 1))),
		gduFolder("api", gduFile("package.json", 0, 3), modules(16)),
		gduFolder("loose", modules(1)), gduFolder("older", modules(1)), gduFolder("kept", modules(2)),
		`[{"name":"closed","read_error":true},`+gduFolder("a", modules(64))+`]`)
	want := `
May be unused
  This is only evidence, and nothing here says that any of it can go. Only
  go.mod, package.json, Cargo.toml and pyproject.toml count as project files.
  Dependencies and build output of 1 project idle for over 90 days: 5.0 GiB
  2 folders with no project file found above them: 2.0 GiB
  7.0 GiB of this is held only by these folders.
  Unsure: some contents are missing from the scan.
  Clones, snapshots and later changes can make that less.
  Left out, because the config protects them or others of the same project: 3
  folders, 11 GiB

Stores, `
	out := developed(t)
	if !strings.Contains(out, want) {
		t.Errorf("printed\n%swithout\n%s", out, want)
	}
	if hidden := "\n      64 GiB  ~/closed/a/node_modules\n              Holds node_modules. Owner unknown: a project file could be in\n              contents that the scan left out.\n"; !strings.Contains(out, hidden) {
		t.Errorf("printed\n%swithout\n%s", out, hidden)
	}
	has(t, developed(t, "--json"), `"owner":null,"owner_unknown":"owner-not-seen","last_activity_at":null,"idle_days":null,"activity_unknown":null,`,
		`"maybe_unused":{"stale_projects":{"total_count":1,"allocated_bytes":5368709120},"no_owner":{"total_count":2,"allocated_bytes":2147483648},`+
			`"protected":{"total_count":3,"allocated_bytes":11811160064},"held_only_here_bytes":7516192768,"unsure":["incomplete"]}`)
}

func TestDev_DocsGiveNoAdvice(t *testing.T) {
	for file, titles := range map[string][2]string{"../../docs/reports.md": {"\n## Developer tooling\n", "\n## "}, "../../docs/json.md": {"\n## dev\n", "\n## "}} {
		docs, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		_, section, found := strings.Cut(string(docs), titles[0])
		section, _, _ = strings.Cut(section, titles[1])
		if !found {
			t.Errorf("%s has no section on it", file)
		}
		for _, word := range []string{"unused", "orphan", "safe", "removed", "freed", "clean", "prune", "uninstall"} {
			if strings.Contains(notCalledUnused(section), word) {
				t.Errorf("%s: %q is in\n%s", file, word, section)
			}
		}
	}
}
