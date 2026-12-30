package main

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// backupHome has a home folder with a linked target, and a config with a drive that is not connected.
func backupHome(t *testing.T) *archive {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &archive{t: t, base: base}
	t.Setenv("HOME", base+"/home")
	t.Setenv("DISKMAP_CONFIG", base+"/conf/config.toml")
	a.write("data/index", "x")
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[destinations.external]\nroot = %q\n", base+"/data", base+"/home/external"))
	a.write("home/Projects/app/main.rs", "x")
	a.write("archive/rust/app-1a2b/f", "x")
	a.must(os.Symlink(base+"/archive/rust/app-1a2b", base+"/home/Projects/app/target"))
	return a
}

// excluding answers with a made-up property list that excludes only the given paths, and keeps what it was asked.
func excluding(excluded ...string) (ask doctor.AskExcluded, asked *[]string) {
	asked = new([]string)
	return func(_ context.Context, paths []string) ([]byte, error) {
		*asked = append(*asked, paths...)
		var list strings.Builder
		for _, path := range paths {
			value := 0
			if slices.Contains(excluded, path) {
				value = 1
			}
			list.WriteString("<dict><key>IsExcluded</key><integer>" + fmt.Sprint(value) + "</integer><key>Path</key><string>")
			if err := xml.EscapeText(&list, []byte(path)); err != nil {
				return nil, err
			}
			list.WriteString("</string></dict>")
		}
		return []byte(`<plist version="1.0"><array>` + list.String() + "</array></plist>"), nil
	}, asked
}

func (a *archive) backups(ask doctor.AskExcluded, args ...string) string {
	a.t.Helper()
	var out strings.Builder
	a.must(printBackups(a.t.Context(), args, ask, &out))
	return strings.ReplaceAll(out.String(), a.base, "")
}

const backupMessage = `\"Included\" means that Time Machine does not report the path as excluded right now. ` +
	"It can say that of a path that it never copies, such as a system folder. It does not mean that a backup exists, ran or can be restored. This is only about these paths. " +
	"Something inside an included folder can still be excluded. diskmap can't tell whether Time Machine is turned on."

func TestTimeMachine_MixedStatuses(t *testing.T) {
	a := backupHome(t)
	ask, _ := excluding(a.base + "/archive/rust/app-1a2b")
	app := a.base + "/home/Projects/app"
	paths := []string{app, app + "/target", a.base + "/home/external/photos", a.base + "/home/gone"}
	equal(t, a.backups(ask, paths...), `
"Included" means that Time Machine does not report the path as excluded right
now. It can say that of a path that it never copies, such as a system folder. It
does not mean that a backup exists, ran or can be restored.

  included  ~/Projects/app
  excluded  ~/Projects/app/target
              leads to /archive/rust/app-1a2b, which is what was asked about
  unknown   ~/external/photos    destination external: it is not connected
  unknown   ~/gone               nothing is there

1 included, 1 excluded, 2 unknown
This is only about these paths. Something inside an included folder can still be
excluded.
diskmap can't tell whether Time Machine is turned on.
`)
	out := a.backups(ask, append([]string{"--json"}, paths...)...)
	equal(t, out, `{"schema":1,"command":"timemachine","status":"ok","data":{"mode":"paths","message":"`+backupMessage+`",`+
		`"counts":{"included":1,"excluded":1,"unknown":2},"paths":[`+
		`{"path":"/home/Projects/app","resolved":{"path":"/home/Projects/app"},"status":"included","reason":null,"detail":"","expected":null,"why":null},`+
		`{"path":"/home/Projects/app/target","resolved":{"path":"/archive/rust/app-1a2b"},"status":"excluded","reason":null,"detail":"","expected":null,"why":null},`+
		`{"path":"/home/external/photos","resolved":null,"status":"unknown","reason":"not-connected","detail":"destination external: it is not connected","expected":null,"why":null},`+
		`{"path":"/home/gone","resolved":null,"status":"unknown","reason":"missing","detail":"nothing is there","expected":null,"why":null}`+
		`],"projects":null,"suggestions":null},"warnings":[],"error":null}`+"\n")
	decoded(t, out)
}

func TestTimeMachine_RelativeArguments(t *testing.T) {
	a := backupHome(t)
	t.Chdir(a.base + "/home/Projects")
	ask, asked := excluding()
	out := a.backups(ask, "app", "../Projects/app/main.rs", ".")
	holds(t, out, "\n  included  ~/Projects/app\n  included  ~/Projects/app/main.rs\n  included  ~/Projects\n")
	want := []string{a.base + "/home/Projects", a.base + "/home/Projects/app", a.base + "/home/Projects/app/main.rs"}
	if !slices.Equal(*asked, want) {
		t.Errorf("asked about %q, want %q", *asked, want)
	}
	if err := printBackups(t.Context(), []string{""}, ask, &strings.Builder{}); err == nil || errorJSON(err).Code != "usage" {
		t.Errorf("an empty path: err = %v", err)
	}
}

func TestTimeMachine_FlagAfterAPath(t *testing.T) {
	a := backupHome(t)
	ask, asked := excluding()
	args := []string{a.base, "--json"}
	var out strings.Builder
	if err := withJSONError(&out, "timemachine", args, printBackups(t.Context(), args, ask, &out)); err == nil || len(*asked) != 0 {
		t.Errorf("err = %v, asked about %q", err, *asked)
	}
	has(t, out.String(), `"code":"usage","message":"flags go before the paths`)
	t.Chdir(a.base + "/home")
	holds(t, a.backups(ask, "--", "--json", "./--all"), "  unknown   ~/--json    nothing is there\n  unknown   ~/--all     nothing is there\n")
}

func TestTimeMachine_OddNames(t *testing.T) {
	a := backupHome(t)
	a.write("home/two\nlines", "x")
	broken := func(context.Context, []string) ([]byte, error) { return nil, errors.New("exit\x1b status") }
	holds(t, a.backups(broken, a.base+"/home/two\nlines"), "\n  unknown   ~/two\\nlines    exit\\x1b status\n")

	ask, _ := excluding()
	long := strings.Repeat("x", 50)
	holds(t, a.backups(ask, a.base+"/home/"+long, a.base+"/home/gone"),
		"\n  unknown   ~/"+long+"    nothing is there\n  unknown   ~/gone"+strings.Repeat(" ", 38)+"nothing is there\n")

	bad := a.base + "/home/caf\xe9"
	has(t, a.backups(ask, "--json", bad), `"paths":[{"path":"/home/caf`+"\ufffd"+`","path_base64":"`+base64.StdEncoding.EncodeToString([]byte(bad))+`","resolved":null,`)
}

// withKnownPlaces adds places to the config, and moves to a drive that is no longer in it. Only that of the photos is finished.
func (a *archive) withKnownPlaces() {
	a.t.Helper()
	external, home := a.base+"/home/external", a.base+"/home"
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[protect]\npaths = [%q, %q]\n[destinations.external]\nroot = %q\nrust_targets = %q\n[destinations.external.mirror]\n%q = %q\n",
		a.base+"/data", home+"/taxes", home+"/Projects/app", external, external+"/rust", home+"/taxes", external+"/taxes"))
	a.write("home/taxes/2025", "x")
	a.write("archive/photos/a", "x")
	record, err := moves.Open(a.base+"/data", a.base+"/conf/config.toml")
	a.must(err)
	for _, name := range []string{"photos", "music", "videos"} {
		id, err := record.Begin(moves.Move{Plan: "p", Entry: name, Source: home + "/" + name, DestinationName: "archive", Root: a.base + "/archive",
			Destination: a.base + "/archive/" + name, Kind: plan.Folder, Files: 1, Bytes: 1})
		a.must(err, record.Verify(id, []moves.File{{Path: "a", Kind: moves.Regular, Size: 1, SHA256: [32]byte{1}}}))
		if name != "music" {
			a.must(record.Change(id, moves.Removing))
		}
		if name == "photos" {
			a.must(record.Change(id, moves.Done))
		}
	}
	a.must(record.Close())
}

// indexedProjects makes a classified current index with one project for each size.
func (a *archive) indexedProjects(sizes map[string]int64) string {
	a.t.Helper()
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(a.base + "/data")
	a.must(err, w.AddDir(index.Dir{ID: 1, Name: a.base + "/home/Projects"}))
	var projects []index.Project
	for _, name := range slices.Sorted(maps.Keys(sizes)) {
		id := int64(len(projects) + 2)
		a.must(w.AddDir(index.Dir{ID: id, Parent: 1, Name: name}), w.AddFile(index.File{Dir: id, Name: "f", Size: 1, Allocated: sizes[name]}))
		projects = append(projects, index.Project{Dir: id, Kind: "rust", LastActivity: time.Unix(id, 0)})
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{a.base + "/home/Projects"}, FinishedAt: scanEnd, Scope: &index.Scope{}})
	a.must(err)
	r, err := index.Open(res.Path)
	a.must(err, r.Classify(a.t.Context(), index.Classification{}, projects, nil), r.Close())
	return res.Path
}

// everyKept has a place with each reason, and returns a pinned scan that isn't the current one, and the current one.
func everyKept(t *testing.T) (a *archive, pinned, current string) {
	t.Helper()
	a = backupHome(t)
	a.withKnownPlaces()
	a.write("data/moves.jsonl", "{}\n")
	a.write("conf/moves.jsonl", "{}\n")
	a.write("data/plans/plan-1.json", "{}")
	a.write("home/Projects/site/f", "x")
	pinned = a.indexedProjects(map[string]int64{"app": 1})
	_, err := history.SetPin(a.base+"/data", pinned, true)
	a.must(err)
	return a, pinned, a.indexedProjects(map[string]int64{"app": 1, "site": 2})
}

func TestTimeMachine_KnownPlaces(t *testing.T) {
	a, pinned, current := everyKept(t)
	ask, _ := excluding(a.base+"/home/taxes", a.base+"/home/Projects/app", a.base+"/archive/photos", pinned)
	named := strings.NewReplacer(filepath.Base(pinned), "index-1.db", filepath.Base(current), "index-2.db")
	pad := strings.Repeat(" ", 40-len("~/taxes")) // the paths in the temporary folder are longer than the column
	equal(t, named.Replace(a.backups(ask)), `
"Included" means that Time Machine does not report the path as excluded right
now. It can say that of a path that it never copies, such as a system folder. It
does not mean that a backup exists, ran or can be restored.
This covers the config file, protected paths, mirrored folders and their
archives, the record of moves, saved plans, pinned scans and the current index,
the copies of finished moves, and the project folders in the current index, as
far as they exist and can be read.

Excluded, and diskmap expects these to be kept
  ~/taxes`+pad+`    protected in the config; mirrored folder
  ~/Projects/app`+pad[7:]+`    protected in the config; project folder
  /archive/photos    copy of a finished move
  /data/index-1.db    pinned scan
  Time Machine reports them as excluded. Each one and the folders above it are
  worth reviewing in the Time Machine settings. diskmap can't tell which rule
  excludes a path.

Not known
  ~/external/taxes    archive of a mirrored folder
    destination external: it is not connected

Included: 8 paths. This is not a backup.

Regenerable, so not expected
  ~/external/rust    unknown
    destination external: it is not connected

This is only about these paths. Something inside an included folder can still be
excluded.
diskmap can't tell whether Time Machine is turned on.
`)

	out := named.Replace(a.backups(ask, "--json"))
	row := func(path, status, reason, detail, expected, why string) string {
		resolved := `{"path":"` + path + `"}`
		if status == "unknown" {
			resolved = "null"
		}
		return `{"path":"` + path + `","resolved":` + resolved + `,"status":"` + status + `","reason":` + reason + `,"detail":"` + detail + `","expected":` + expected + `,"why":[` + why + `]}`
	}
	in := func(path, why string) string { return row(path, "included", "null", "", "true", why) }
	ex := func(path, why string) string { return row(path, "excluded", "null", "", "true", why) }
	away := func(path, expected, why string) string {
		return row(path, "unknown", `"not-connected"`, "destination external: it is not connected", expected, why)
	}
	equal(t, out, `{"schema":1,"command":"timemachine","status":"ok","data":{"mode":"known","message":"`+backupMessage+`",`+
		`"counts":{"included":8,"excluded":4,"unknown":2},"paths":[`+strings.Join([]string{
		in("/conf/config.toml", `"config"`),
		ex("/home/taxes", `"protected","mirror-source"`),
		ex("/home/Projects/app", `"protected","project"`),
		away("/home/external/taxes", "true", `"archive"`),
		away("/home/external/rust", "false", ""),
		in("/data/moves.db", `"move-record"`), in("/conf/moves.db", `"move-record"`),
		in("/data/moves.jsonl", `"move-record"`), in("/conf/moves.jsonl", `"move-record"`),
		in("/data/plans", `"plans"`),
		ex("/archive/photos", `"moved-copy"`),
		in("/data/index-2.db", `"current-index"`),
		ex("/data/index-1.db", `"pinned-scan"`),
		in("/home/Projects/site", `"project"`),
	}, ",")+`],"projects":{"total_count":2,"truncated":false},"suggestions":null},"warnings":[`+
		`{"code":"important-excluded","message":"Time Machine reports 4 paths as excluded that diskmap expects to be kept. Each one and the folders above it are worth reviewing in the Time Machine settings. diskmap can't tell which rule excludes a path."},`+
		`{"code":"status-unknown","message":"It is not known whether Time Machine excludes 1 path that diskmap expects to be kept."}],"error":null}`+"\n")
	decoded(t, out)
}

func TestTimeMachine_KnownPlacesChangeNothing(t *testing.T) {
	a, _, _ := everyKept(t)
	ask, _ := excluding()
	bytes := func() map[string]string {
		found := map[string]string{}
		for path := range tree(t, a.base) {
			if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				a.must(err)
				found[path] = string(data)
			}
		}
		return found
	}
	files, before := bytes(), tree(t, a.base)
	a.backups(ask)
	a.backups(ask, "--json")
	a.finding(ask)
	a.backups(ask, "--suggest", "--min-size", "1 B")
	a.backups(ask, "--suggest", "--all", "--json")
	if !maps.Equal(before, tree(t, a.base)) || !maps.Equal(files, bytes()) {
		t.Error("something changed")
	}
}

func TestTimeMachine_KnownPlacesOrder(t *testing.T) {
	cfg := &config.Config{Path: t.TempDir() + "/config.toml", Destinations: map[string]config.Destination{
		"nas":      {Root: "/mnt/nas", Mirror: map[string]string{"/home/me/a": "/mnt/nas/a"}},
		"external": {Root: "/mnt/external", RustTargets: "/mnt/external/rust", Mirror: map[string]string{"/home/me/c": "/mnt/external/c", "/home/me/b": "/mnt/external/b"}},
	}}
	want := []string{cfg.Path, "/home/me/b", "/mnt/external/b", "/home/me/c", "/mnt/external/c", "/mnt/external/rust", "/home/me/a", "/mnt/nas/a"}
	for range 20 { // the order of a map is random
		var got []string
		for _, p := range knownPlaces(t.Context(), cfg).places {
			got = append(got, p.path)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

// A project that the config protects through a symlink is one row with both reasons.
func TestTimeMachine_MergesWhatLeadsToTheSamePath(t *testing.T) {
	a := backupHome(t)
	a.must(os.Symlink(a.base+"/home/Projects/app", a.base+"/home/work"))
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[protect]\npaths = [%q]\n", a.base+"/data", a.base+"/home/work"))
	a.indexedProjects(map[string]int64{"app": 1})
	ask, asked := excluding(a.base + "/home/Projects/app")
	holds(t, a.backups(ask), "\n  ~/work    protected in the config; project folder\n    leads to ~/Projects/app, which is what was asked about\n  Time Machine reports")
	if n := len(slices.DeleteFunc(*asked, func(path string) bool { return path != a.base+"/home/Projects/app" })); n != 1 {
		t.Errorf("asked %d times", n)
	}
}

func TestTimeMachine_RustTargetsAreNeverExpected(t *testing.T) {
	a := backupHome(t)
	rust := a.base + "/archive/rust"
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[protect]\npaths = [%q]\n[destinations.nas]\nrust_targets = %q\n", a.base+"/data", rust, rust))
	ask, _ := excluding(rust)
	out := a.backups(ask)
	holds(t, out, "\nRegenerable, so not expected\n  /archive/rust    excluded; protected in the config\n")
	if strings.Contains(out, "expects these") {
		t.Errorf("printed\n%s", out)
	}
	out = a.backups(ask, "--json")
	has(t, out, `"status":"excluded","reason":null,"detail":"","expected":false,"why":["protected"]}`)
	if strings.Contains(out, codeExcluded) {
		t.Errorf("printed\n%s", out)
	}

	// The same for one that is also a project, and one that is also the copy of a move.
	a.withKnownPlaces()
	project, moved := a.base+"/home/Projects/site", a.base+"/archive/photos"
	a.write("home/Projects/site/f", "x")
	a.indexedProjects(map[string]int64{"site": 1})
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[destinations.external]\nrust_targets = %q\n[destinations.nas]\nrust_targets = %q\n", a.base+"/data", project, moved))
	ask, _ = excluding(project, moved)
	out = a.backups(ask, "--json")
	has(t, out, `"expected":false,"why":["project"]}`, `"expected":false,"why":["moved-copy"]}`, `"warnings":[]`)
}

func TestTimeMachine_OneRecordFileExcluded(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	ask, _ := excluding(a.base + "/data/moves.db")
	holds(t, a.backups(ask), "expects these to be kept\n  /data/moves.db    record of moves\n  Time Machine reports")
	has(t, a.backups(ask, "--json"), `{"path":"/conf/moves.db","resolved":{"path":"/conf/moves.db"},"status":"included"`)
}

func TestTimeMachine_MovedCopyChanges(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	const row = "\n  /archive/photos    copy of a finished move\n"
	before, _ := excluding()
	if out := a.backups(before); strings.Contains(out, row) {
		t.Errorf("printed\n%s", out)
	}
	after, _ := excluding(a.base + "/archive/photos")
	holds(t, a.backups(after), row)
}

func TestTimeMachine_CopyStaysExpectedAfterACopyBack(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	record, err := moves.Open(a.base+"/data", a.base+"/conf/config.toml")
	a.must(err)
	all, err := record.All()
	a.must(err, record.BeginReturn(all[0].ID), record.Change(all[0].ID, moves.Returned), record.Close())
	ask, _ := excluding(a.base + "/archive/photos")
	holds(t, a.backups(ask), "\n  /archive/photos    copy of a finished move\n")
}

func TestTimeMachine_OnlyTheLargestProjects(t *testing.T) {
	a := backupHome(t)
	sizes := map[string]int64{}
	for i := range maxProjects + 2 {
		name := fmt.Sprintf("p%03d", i)
		sizes[name] = int64(i + 1)
		a.must(os.Mkdir(a.base+"/home/Projects/"+name, 0o755))
	}
	a.indexedProjects(sizes)
	ask, _ := excluding()
	out := a.backups(ask, "--json")
	has(t, out, `"projects":{"total_count":502,"truncated":true}`)
	if n := strings.Count(out, `"why":["project"]`); n != maxProjects || strings.Contains(out, "/p000\"") || strings.Contains(out, "/p001\"") {
		t.Errorf("%d projects are listed, or not the largest", n)
	}
	holds(t, a.backups(ask), "\nOf 502 project folders, only the 500 largest are covered.\n")

	delete(sizes, "p000")
	delete(sizes, "p001")
	a.indexedProjects(sizes)
	has(t, a.backups(ask, "--json"), `"projects":{"total_count":500,"truncated":false}`)
	if out := a.backups(ask); strings.Contains(out, "largest") {
		t.Errorf("printed\n%s", out)
	}
}

func TestTimeMachine_LongSections(t *testing.T) {
	a := backupHome(t)
	sizes := map[string]int64{}
	var paths []string
	for i := range maxKeptRows + 3 {
		name := fmt.Sprintf("p%02d", i)
		sizes[name] = int64(100 - i)
		paths = append(paths, a.base+"/home/Projects/"+name)
		a.must(os.Mkdir(paths[i], 0o755))
	}
	a.indexedProjects(sizes)
	ask, _ := excluding(paths...)
	out := a.backups(ask)
	holds(t, out, "\n  ~/Projects/p19    project folder\n  and 3 more; `diskmap timemachine --json` lists all\n  Time Machine reports them as excluded.")
	if strings.Contains(out, "/p20") {
		t.Errorf("printed\n%s", out)
	}
	has(t, a.backups(ask, "--json"), `"excluded":23,`, `"path":"/home/Projects/p22"`)
}

// Only a project that is really gone is left out, not one whose drive is away or that the config names too.
func TestTimeMachine_ProjectsThatAreGone(t *testing.T) {
	a := backupHome(t)
	gone, protected := a.base+"/home/Projects/gone", a.base+"/home/Projects/protected"
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[protect]\npaths = [%q]\n[destinations.external]\nroot = %q\n",
		a.base+"/data", protected, a.base+"/home/Projects/drive"))
	a.indexedProjects(map[string]int64{"app": 1, "drive": 1, "gone": 1, "protected": 1})
	ask, _ := excluding()
	out := a.backups(ask)
	holds(t, out, "\n  ~/Projects/protected    protected in the config; project folder\n    nothing is there\n",
		"\n  ~/Projects/drive        project folder\n    destination external: it is not connected\n")
	if out += a.backups(ask, "--json"); strings.Contains(out, strings.TrimPrefix(gone, a.base)) || strings.Contains(out, "~/Projects/gone") {
		t.Errorf("printed\n%s", out)
	}
}

func TestTimeMachine_FreshSetup(t *testing.T) {
	a := backupHome(t)
	ask, _ := excluding()
	out := a.backups(ask)
	holds(t, out, "Note: Project folders are not covered: there is no current index\n", "\nIncluded: 1 path. This is not a backup.\n")
	if strings.Contains(out, "Not known") || strings.Contains(out, "Warning") {
		t.Errorf("printed\n%s", out)
	}
	has(t, a.backups(ask, "--json"), `"projects":null`, `"warnings":[]`)
}

func TestTimeMachine_WithoutProjects(t *testing.T) {
	a := backupHome(t)
	ask, _ := excluding()
	const none = "Project folders are not covered: "
	listing(t, a.base+"/data", a.base+"/home", index.Scan{FinishedAt: scanEnd}, nil)
	holds(t, a.backups(ask), "Note: "+none+"the index is not classified yet\n", "\nIncluded: 2 paths.")
	has(t, a.backups(ask, "--json"), `"projects":null`, `"warnings":[{"code":"note","message":"`+none)

	a.must(os.RemoveAll(a.base + "/data"))
	holds(t, a.backups(ask), "Warning: the record of moves can't be read: ", "Note: Scans and project folders are not covered: data_dir /data does not exist")
}

func TestTimeMachine_OneRecordFileMissing(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	a.must(os.Remove(a.base + "/conf/moves.db"))
	ask, _ := excluding()
	const warning = "Only /data/moves.db could be read: /conf/moves.db is missing."
	holds(t, a.backups(ask), "Warning: "+warning, "\nNot known\n", "\n  /conf/moves.db    record of moves\n    nothing is there\n")
	has(t, a.backups(ask, "--json"), `"status":"ok"`, `"warnings":[{"code":"record-problem","message":"`+warning, `{"path":"/data/moves.db","resolved":{"path":"/data/moves.db"},"status":"included"`)
}

// The places in the config are still worth asking about without the record of moves.
func TestTimeMachine_UnreadableRecord(t *testing.T) {
	a := backupHome(t)
	a.write("data/moves.db", "garbage")
	ask, _ := excluding()
	holds(t, a.backups(ask), "Warning: the record of moves can't be read: ", "\nIncluded: 2 paths.")
	has(t, a.backups(ask, "--json"), `"status":"ok"`, `"warnings":[{"code":"record-problem","message":"the record of moves can't be read: `)
}

func TestTimeMachine_EverythingUnknownIsNoFailure(t *testing.T) {
	a := backupHome(t)
	broken := func(context.Context, []string) ([]byte, error) { return nil, errors.New("exit status 64") }
	app := a.base + "/home/Projects/app"
	holds(t, a.backups(broken, app, app+"/target"), "  unknown   ~/Projects/app           exit status 64\n",
		"  unknown   ~/Projects/app/target    exit status 64\n              leads to /archive/rust/app-1a2b\n", "\n0 included, 0 excluded, 2 unknown\n")
	has(t, a.backups(broken, "--json", app), `"status":"ok"`, `"reason":"tool-failed"`, `"error":null`)
}

func TestTimeMachine_Stopped(t *testing.T) {
	a := backupHome(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ask, asked := excluding()
	var out strings.Builder
	err := printBackups(ctx, []string{a.base}, ask, &out)
	if err == nil || errorJSON(err).Code != "interrupted" || out.Len() != 0 || len(*asked) != 0 {
		t.Errorf("err = %v, printed %q, asked about %q", err, out.String(), *asked)
	}
}

func TestTimeMachine_NotSupported(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	want := failure(t, "timemachine", "not-supported", "Time Machine exists only on macOS")
	args := []string{"--json", "/home/me"}
	var out strings.Builder
	if err := withJSONError(&out, "timemachine", args, printBackups(t.Context(), args, nil, &out)); err == nil {
		t.Error("no error")
	}
	equal(t, out.String(), want)
	if runtime.GOOS != "linux" {
		return // it is supported there
	}
	if out, stderr, code := diskmap(t, append([]string{"timemachine"}, args...)...); out != want || stderr != "diskmap: Time Machine exists only on macOS\n" || code != 1 {
		t.Errorf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
	}
}

func TestTimeMachine_PromisesNothing(t *testing.T) {
	a, _, _ := everyKept(t)
	ask, _ := excluding(a.base + "/home/taxes")
	shown := a.backups(ask) + a.backups(ask, "--json") + a.backups(ask, a.base+"/home/taxes", a.base+"/home/gone")
	broken := func(context.Context, []string) ([]byte, error) { return nil, errors.New("tmutil: exit status 64") }
	none, _ := excluding()
	for _, ask := range []doctor.AskExcluded{ask, none, broken} {
		shown += a.finding(ask)
	}
	b := suggestHome(t, "[protect]\npaths = [\"BASE/home/Projects/web\"]\n")
	b.built(map[string]int64{appFile: 1, appTarget: 2 * gib, webFile: 1, webDeps: 3 * gib, "stray/node_modules/x": gib})
	suggested := b.backups(none, "--suggest", "--all") + b.backups(none, "--suggest", "--json") + b.backups(broken, "--suggest", "--all")
	for _, reason := range slices.Concat(heldWords, uncheckedWords) {
		suggested += reason.words + "\n"
	}
	for _, word := range []string{"should", "will save", "saves"} {
		if strings.Contains(strings.ToLower(suggested), word) {
			t.Errorf("%q is in\n%s", word, suggested)
		}
	}
	shown += suggested
	var files string
	for _, part := range []struct{ path, start, end string }{
		{"../../docs/reports.md", "\n## Time Machine\n", "\n##"}, {"../../docs/getting-started.md", "\n- On a Mac it also counts ", "\n- "},
		{"../../docs/json.md", "\n## timemachine\n", "\n## "}, {"../../docs/json.md", "\nOn a Mac, the finding ", "\n\n"},
	} {
		all, err := os.ReadFile(part.path)
		a.must(err)
		files += string(all)
		_, section, ok := strings.Cut(string(all), part.start)
		if !ok {
			t.Fatalf("%s has no part %q", part.path, part.start)
		}
		section, _, _ = strings.Cut(section, part.end)
		shown += section
	}
	for _, word := range []string{"backed up", "safe", "will be backed", "protected by time machine", "will be skipped", "will skip", "tmutil", "addexclusion", "removeexclusion"} {
		if strings.Contains(strings.ToLower(shown), word) {
			t.Errorf("%q is in\n%s", word, shown)
		}
	}
	for _, word := range []string{"addexclusion", "removeexclusion"} {
		if strings.Contains(strings.ToLower(files), word) {
			t.Errorf("%q is in the docs", word)
		}
	}
}
