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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

const gib = int64(1) << 30

// scanned makes a current index of the home folder from the allocated size of each file, and creates the files, empty.
// Contents of the folders in unread are missing.
func (a *archive) scanned(files map[string]int64, unread ...string) string {
	a.t.Helper()
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(a.base + "/data")
	a.must(err, w.AddDir(index.Dir{ID: 1, Name: a.base + "/home"}))
	ids := map[string]int64{".": 1}
	var folder func(string) int64
	folder = func(at string) int64 {
		if ids[at] == 0 {
			parent := folder(path.Dir(at))
			ids[at] = int64(len(ids) + 1)
			a.must(w.AddDir(index.Dir{ID: ids[at], Parent: parent, Name: path.Base(at)}))
		}
		return ids[at]
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		a.write("home/"+name, "")
		a.must(w.AddFile(index.File{Dir: folder(path.Dir(name)), Name: path.Base(name), Size: files[name], Allocated: files[name], Mtime: scanEnd - 60}))
	}
	for _, at := range unread {
		a.must(w.AddSkip(folder(at), index.Unreadable))
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{a.base + "/home"}, FinishedAt: scanEnd, Scope: &index.Scope{}})
	a.must(err)
	return res.Path
}

// suggestHome has a config with only a data_dir and what is in more.
func suggestHome(t *testing.T, more string) *archive {
	t.Helper()
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
	a := backupHome(t)
	a.must(os.Remove(a.base + "/home/Projects/app/target"))
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n", a.base+"/data")+strings.ReplaceAll(more, "BASE", a.base))
	return a
}

// built scans the files and classifies the index.
func (a *archive) built(files map[string]int64, unread ...string) string {
	a.t.Helper()
	at := a.scanned(files, unread...)
	a.must(classifyIndex(a.t.Context(), nil, io.Discard))
	return at
}

const (
	appTarget = "Projects/app/target/CACHEDIR.TAG"
	appFile   = "Projects/app/Cargo.toml"
	webFile   = "Projects/web/package.json"
	webDeps   = "Projects/web/node_modules/x"
)

func TestSuggest_Example(t *testing.T) {
	a := suggestHome(t, "[protect]\npaths = [\"BASE/home/Projects/old\"]\n[destinations.external]\nroot = \"BASE/home/external\"\n")
	at := a.built(map[string]int64{
		appFile: 1, appTarget: 12 * gib, webFile: 1, webDeps: 3 * gib, "Projects/web/dist/x": 9 * gib,
		"Projects/py/pyproject.toml": 1, "Projects/py/.venv/pyvenv.cfg": 2 * gib, "Projects/small/package.json": 1, "Projects/small/node_modules/x": gib - 1,
		"Projects/old/Cargo.toml": 1, "Projects/old/target/CACHEDIR.TAG": 4 * gib, "stray/node_modules/x": 5 * gib,
	})
	ask, asked := excluding(a.base + "/home/Projects/py/.venv")
	named := strings.NewReplacer(filepath.Base(at), "index-1.db")
	equal(t, named.Replace(a.backups(ask, "--suggest")), `Index /data/index-1.db
  Scanned 2023-11-14 22:13
Folders of 1.0 GiB or more that you could review for exclusion. Each was a
target, virtual environment or node_modules folder of a known project in the
scan and still has its marker file, so its contents can usually be built again.
Other build folders, such as dist, are never listed. None is protected in the
config, and Time Machine does not report them as excluded now. diskmap changes
no Time Machine setting.

      12 GiB  ~/Projects/app/target          rust project ~/Projects/app, has CACHEDIR.TAG
     3.0 GiB  ~/Projects/web/node_modules    node project ~/Projects/web, package.json beside it

Sizes are what the folders took up on disk at the scan, not what a backup would
shrink by. The scan can be old, so look at a folder before you decide.
Already excluded: 1 folder, 2.0 GiB
Not checked: 0 folders
Not suggested: 1 folder protected in the config, 1 folder without a known
project
Whether to exclude a folder is your choice, in the Time Machine settings. An
exclusion affects future backups only.
diskmap can't tell whether Time Machine is turned on.
`)
	want := []string{a.base + "/home/Projects/app/target", a.base + "/home/Projects/py/.venv", a.base + "/home/Projects/web/node_modules"}
	if !slices.Equal(*asked, want) {
		t.Errorf("asked about %q, want %q", *asked, want)
	}

	out := a.backups(ask, "--suggest", "--json")
	row := func(path, status string) string {
		return `{"path":"` + path + `","resolved":{"path":"` + path + `"},"status":"` + status + `","reason":null,"detail":"","expected":null,"why":null}`
	}
	equal(t, named.Replace(out), `{"schema":1,"command":"timemachine","status":"ok","data":{"mode":"suggest","message":"`+suggestNote+" "+suggestSizes+" "+suggestChoice+" "+backupSwitch+
		`","counts":{"included":2,"excluded":1,"unknown":0},"paths":[`+
		row("/home/Projects/app/target", "included")+","+row("/home/Projects/web/node_modules", "included")+","+row("/home/Projects/py/.venv", "excluded")+
		`],"projects":null,"suggestions":{"index":{"path":"/data/index-1.db"},"finished_at":"2023-11-14T22:13:20Z","min_size_bytes":1073741824,`+
		`"total_count":2,"allocated_bytes":16106127360,"truncated":false,"rows":[`+
		`{"path":"/home/Projects/app/target","rule":"target","project":{"path":"/home/Projects/app"},"allocated_bytes":12884901888},`+
		`{"path":"/home/Projects/web/node_modules","rule":"node_modules","project":{"path":"/home/Projects/web"},"allocated_bytes":3221225472}],`+
		`"already_excluded":{"total_count":1,"allocated_bytes":2147483648},`+
		`"not_checked":{"total_count":0,"rows":[]},`+
		`"withheld":{"total_count":2,"rows":[{"path":"/home/stray/node_modules","reason":"no-project"},{"path":"/home/Projects/old/target","reason":"protected"}]}}},"warnings":[],"error":null}`+"\n")
	decoded(t, out)
}

// One folder and why it is not suggested. The scan has it as the build output of a project unless files say otherwise.
func TestSuggest_NotSuggested(t *testing.T) {
	const target = "Projects/app/target"
	for name, tc := range map[string]struct {
		config string
		files  map[string]int64 // besides those of the project
		unread []string
		setup  func(a *archive)
		path   string // target if empty
		reason string
	}{
		"protected":                {config: "[protect]\npaths = [\"BASE/home/Projects/app/target\"]\n", reason: heldProtected},
		"holds a protected folder": {config: "[protect]\npaths = [\"BASE/home/Projects/app/target/keep/this\"]\n", reason: heldProtected},
		"holds what a protected link leads to": {config: "[protect]\npaths = [\"BASE/home/link\"]\n", reason: heldProtected,
			setup: func(a *archive) { a.must(os.Symlink(a.base+"/home/"+target+"/CACHEDIR.TAG", a.base+"/home/link")) }},
		"in a mirrored folder": {config: "[destinations.nas]\nroot = \"BASE/archive\"\n[destinations.nas.mirror]\n\"BASE/home/Projects\" = \"BASE/archive/p\"\n", reason: heldKept},
		"holds the archive":    {config: "[destinations.nas]\nroot = \"BASE/home/Projects/app/target/nas\"\n", reason: heldKept},
		"holds a scanned folder": {config: "[scan]\nroots = [\"BASE/home/Projects/app/target/sub\"]\n",
			reason: heldKept},
		"holds the copy of a move": {reason: heldKept, setup: func(a *archive) { a.moved(a.base + "/home/" + target + "/photos") }},
		"no project":               {files: map[string]int64{"stray/node_modules/x": 2 * gib}, path: "stray/node_modules", reason: heldNoProject},
		"contents are missing":     {unread: []string{target + "/closed"}, reason: heldIncomplete},
		"holds a repository":       {files: map[string]int64{target + "/src/lib/.git/HEAD": 1}, reason: heldRepository},
		"holds a linked worktree":  {files: map[string]int64{target + "/src/lib/.git": 1}, reason: heldRepository},
		"unreadable record":        {setup: func(a *archive) { a.write("data/moves.db", "garbage") }, reason: heldKept},
		"now leads elsewhere": {reason: heldChanged, setup: func(a *archive) {
			a.must(os.RemoveAll(a.base+"/home/"+target), os.Symlink(a.base+"/archive/rust/app-1a2b", a.base+"/home/"+target))
			a.write("archive/rust/app-1a2b/CACHEDIR.TAG", "")
		}, config: "[destinations.nas]\nrust_targets = \"BASE/archive/rust\"\n"},
		"replaced by a folder without the tag": {reason: heldChanged, setup: func(a *archive) {
			a.must(os.RemoveAll(a.base + "/home/" + target))
			a.write("home/"+target+"/notes", "x")
		}},
		"replaced by a file": {reason: heldChanged, setup: func(a *archive) {
			a.must(os.RemoveAll(a.base + "/home/" + target))
			a.write("home/"+target, "x")
		}},
		"now has a repository":                  {reason: heldChanged, setup: func(a *archive) { a.write("home/"+target+"/.git/HEAD", "x") }},
		"now has a repository in other letters": {reason: heldChanged, setup: func(a *archive) { a.write("home/"+target+"/.GIT/HEAD", "x") }},
		"had a repository in other letters":     {files: map[string]int64{target + "/src/.GIT/HEAD": 1}, reason: heldRepository},
		"no package.json beside it":             {files: map[string]int64{"Projects/app/node_modules/x": 2 * gib}, path: "Projects/app/node_modules", reason: heldChanged},
		"now leads to a protected folder": {config: "[protect]\npaths = [\"BASE/home/Documents\"]\n", reason: heldProtected, setup: func(a *archive) {
			a.write("home/Documents/x", "x")
			a.must(os.RemoveAll(a.base+"/home/"+target), os.Symlink(a.base+"/home/Documents", a.base+"/home/"+target))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			a := suggestHome(t, tc.config)
			files := map[string]int64{appFile: 1, appTarget: 2 * gib}
			if tc.path != "" {
				delete(files, appTarget)
			}
			maps.Copy(files, tc.files)
			a.built(files, tc.unread...)
			if tc.setup != nil {
				tc.setup(a)
			}
			ask, _ := excluding()
			at := "/home/" + target
			if tc.path != "" {
				at = "/home/" + tc.path
			}
			has(t, a.backups(ask, "--suggest", "--json"), `"rows":[],"already_excluded"`, `"withheld":{"total_count":1,"rows":[{"path":"`+at+`","reason":"`+tc.reason+`"}]}`)
			out := a.backups(ask, "--suggest", "--all")
			holds(t, out, "\n  none\n", "\nNot suggested: 1 folder ", "\n  ~"+strings.TrimPrefix(at, "/home")+"    ")
		})
	}
}

// moved records a finished move to destination.
func (a *archive) moved(destination string) {
	a.t.Helper()
	record, err := moves.Open(a.base+"/data", a.base+"/conf/config.toml")
	a.must(err)
	id, err := record.Begin(moves.Move{Plan: "p", Entry: "e", Source: a.base + "/home/photos", DestinationName: "nas", Root: a.base,
		Destination: destination, Kind: plan.Folder, Files: 1, Bytes: 1})
	a.must(err, record.Verify(id, []moves.File{{Path: "a", Kind: moves.Regular, Size: 1, SHA256: [32]byte{1}}}))
	a.must(record.Change(id, moves.Removing), record.Change(id, moves.Done), record.Close())
}

func TestSuggest_Unknown(t *testing.T) {
	a := suggestHome(t, "")
	a.built(map[string]int64{appFile: 1, appTarget: 2 * gib, webFile: 1, webDeps: 3 * gib})
	a.must(os.RemoveAll(a.base + "/home/Projects/web/node_modules"))
	broken := func(context.Context, []string) ([]byte, error) { return nil, errors.New("tmutil: exit status 64") }
	holds(t, a.backups(broken, "--suggest", "--all"), "\n  none\n",
		"\nNot checked: 1 folder no longer there, 1 folder that Time Machine could not be\nasked about\n  ~/Projects/web/node_modules    no longer there\n  ~/Projects/app/target    that Time Machine")
	has(t, a.backups(broken, "--suggest", "--json"), `"status":"ok"`, `"total_count":0,"allocated_bytes":0,"truncated":false,"rows":[]`,
		`"not_checked":{"total_count":2,"rows":[{"path":"/home/Projects/web/node_modules","reason":"missing"},{"path":"/home/Projects/app/target","reason":"tool-failed"}]}`)
}

func TestSuggest_SizesAndLimit(t *testing.T) {
	a := suggestHome(t, "")
	files := map[string]int64{}
	for i := range topRows + 2 {
		files[fmt.Sprintf("Projects/p%02d/package.json", i)] = 1
		files[fmt.Sprintf("Projects/p%02d/node_modules/x", i)] = gib + int64(i)*gib/2
	}
	a.built(files)
	ask, _ := excluding()
	out := a.backups(ask, "--suggest")
	holds(t, out, "\n  and 2 more folders; `diskmap timemachine --suggest --all` lists all\n")
	if strings.Count(out, "package.json beside it") != topRows || strings.Contains(out, "/p01/") || strings.Index(out, "/p11/") > strings.Index(out, "/p10/") {
		t.Errorf("printed\n%s", out)
	}
	has(t, a.backups(ask, "--suggest", "--json"), `"total_count":12,`, `"truncated":true`)
	if out := a.backups(ask, "--suggest", "--all"); strings.Count(out, "package.json beside it") != topRows+2 || strings.Contains(out, "more folder") {
		t.Errorf("printed\n%s", out)
	}
	has(t, a.backups(ask, "--suggest", "--all", "--json"), `"total_count":12,`, `"truncated":false`)
	has(t, a.backups(ask, "--suggest", "--min-size", "6 GiB", "--json"), `"min_size_bytes":6442450944,"total_count":2,`)
}

func TestSuggest_WrongFlags(t *testing.T) {
	a := suggestHome(t, "")
	ask, asked := excluding()
	for _, args := range [][]string{{"--all"}, {"--min-size", "1 GiB"}, {"--all", a.base}, {"--suggest", a.base}, {"--suggest", "--min-size", "0"}, {"--suggest", "--min-size", "500"}} {
		if err := printBackups(t.Context(), args, ask, io.Discard); err == nil || errorJSON(err).Code != "usage" {
			t.Errorf("%q: err = %v", args, err)
		}
	}
	if len(*asked) != 0 {
		t.Errorf("asked about %q", *asked)
	}
}

func TestSuggest_WithoutBuildOutput(t *testing.T) {
	a := suggestHome(t, "[destinations.nas]\nrust_targets = \"BASE/archive/rust\"\n")
	ask, asked := excluding()
	holds(t, a.backups(ask, "--suggest"), "Note: Build output is not covered: there is no current index\n", "\n  none\n")
	has(t, a.backups(ask, "--suggest", "--json"), `"status":"ok"`, `"suggestions":{"index":null,"finished_at":null,`, `"rows":[]`, `"warnings":[{"code":"note","message":"Build output`)

	at := a.scanned(map[string]int64{appFile: 1, appTarget: 2 * gib})
	command := "Build output is not covered: the index is not classified yet. To classify it, run: diskmap classify '/data/" + filepath.Base(at) + "'"
	holds(t, a.backups(ask, "--suggest"), "Note: "+command+"\n", "\n  none\n")
	has(t, a.backups(ask, "--suggest", "--json"), `"status":"ok"`, `"finished_at":"2023-11-14T22:13:20Z"`, `"rows":[]`, command)
	if len(*asked) != 0 {
		t.Errorf("asked about %q", *asked)
	}
}

func TestSuggest_OtherBuildFolders(t *testing.T) {
	a := suggestHome(t, "")
	a.built(map[string]int64{webFile: 1, "Projects/web/dist/x": 9 * gib, "Projects/web/build/x": 8 * gib, "Projects/web/.next/x": 7 * gib, "Projects/web/__pycache__/x": 6 * gib})
	ask, asked := excluding()
	has(t, a.backups(ask, "--suggest", "--min-size", "1 B", "--json"), `"paths":[]`, `"rows":[],"already_excluded"`, `"withheld":{"total_count":0,"rows":[]}`)
	if len(*asked) != 0 {
		t.Errorf("asked about %q", *asked)
	}
}

// A link to itself can't be followed, so nobody knows what is protected or kept.
func TestSuggest_UncheckedPlace(t *testing.T) {
	for conf, warning := range map[string]string{
		"[protect]\npaths = [\"BASE/home/loop\"]\n": codeUnprotected,
		"[destinations.nas]\nroot = \"BASE/archive\"\n[destinations.nas.mirror]\n\"BASE/home/loop\" = \"BASE/archive/loop\"\n": codeNote,
	} {
		a := suggestHome(t, conf)
		a.must(os.Symlink("loop", a.base+"/home/loop"))
		a.built(map[string]int64{appFile: 1, appTarget: 2 * gib, webFile: 1, webDeps: 3 * gib})
		ask, asked := excluding()
		has(t, a.backups(ask, "--suggest", "--json"), `"withheld":{"total_count":2,"rows":[{"path":"/home/Projects/web/node_modules","reason":"kept"},{"path":"/home/Projects/app/target","reason":"kept"}]}`,
			`"warnings":[{"code":"`+warning+`"`)
		if len(*asked) != 0 {
			t.Errorf("asked about %q", *asked)
		}
	}
}

func TestSuggest_HoldsMore(t *testing.T) {
	a := suggestHome(t, "")
	app, home := a.base+"/home/Projects/app", a.base+"/home"
	held := (&known{all: []index.Project{{Path: app}}}).holder(t.Context(), &config.Config{}, nil)
	for path, want := range map[string]string{app: heldKept, home + "/Projects": heldKept, app + "/target": "", app + "2": ""} {
		if got := held(path); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
	if !isVolume(t.Context(), "/dev") || isVolume(t.Context(), home) {
		t.Error("a folder is taken for a volume, or the other way round")
	}

	a.built(map[string]int64{appFile: 1, appTarget: 2 * gib})
	t.Setenv("HOME", app+"/target/me")
	ask, _ := excluding()
	has(t, a.backups(ask, "--suggest", "--json"), `"rows":[],"already_excluded"`, `"rows":[{"path":"/home/Projects/app/target","reason":"kept"}]`)
}

func TestSuggest_Stopped(t *testing.T) {
	a := suggestHome(t, "")
	a.built(map[string]int64{appFile: 1, appTarget: 2 * gib})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ask, asked := excluding()
	var out strings.Builder
	if err := printBackups(ctx, []string{"--suggest"}, ask, &out); err == nil || errorJSON(err).Code != "interrupted" || out.Len() != 0 || len(*asked) != 0 {
		t.Errorf("err = %v, printed %q, asked about %q", err, out.String(), *asked)
	}
}
