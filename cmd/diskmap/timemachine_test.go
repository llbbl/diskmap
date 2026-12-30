package main

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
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
		`],"suggestions":null},"warnings":[],"error":null}`+"\n")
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

func TestTimeMachine_KnownPlaces(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	ask, _ := excluding(a.base + "/home/taxes")
	equal(t, a.backups(ask), `
"Included" means that Time Machine does not report the path as excluded right
now. It can say that of a path that it never copies, such as a system folder. It
does not mean that a backup exists, ran or can be restored.
These are the config file, protected paths, mirrored folders and their targets,
Rust target folders, and the copies of finished moves.

  included  /conf/config.toml
  excluded  ~/taxes
  included  ~/Projects/app
  unknown   ~/external/taxes    destination external: it is not connected
  unknown   ~/external/rust     destination external: it is not connected
  included  /archive/photos

3 included, 1 excluded, 2 unknown
This is only about these paths. Something inside an included folder can still be
excluded.
diskmap can't tell whether Time Machine is turned on.
`)
	has(t, a.backups(ask, "--json"), `"mode":"known"`, `"counts":{"included":3,"excluded":1,"unknown":2}`, `"warnings":[]`)
}

func TestTimeMachine_KnownPlacesOrder(t *testing.T) {
	cfg := &config.Config{Path: t.TempDir() + "/config.toml", Destinations: map[string]config.Destination{
		"nas":      {Root: "/mnt/nas", Mirror: map[string]string{"/home/me/a": "/mnt/nas/a"}},
		"external": {Root: "/mnt/external", RustTargets: "/mnt/external/rust", Mirror: map[string]string{"/home/me/c": "/mnt/external/c", "/home/me/b": "/mnt/external/b"}},
	}}
	want := []string{cfg.Path, "/home/me/b", "/mnt/external/b", "/home/me/c", "/mnt/external/c", "/mnt/external/rust", "/home/me/a", "/mnt/nas/a"}
	for range 20 { // the order of a map is random
		if got, _ := knownPlaces(cfg); !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestTimeMachine_OneRecordFileMissing(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	a.must(os.Remove(a.base + "/conf/moves.db"))
	ask, _ := excluding()
	const warning = "Only /data/moves.db could be read: /conf/moves.db is missing."
	holds(t, a.backups(ask), "Warning: "+warning, "\n  included  /archive/photos\n")
	has(t, a.backups(ask, "--json"), `"status":"ok"`, `"warnings":[{"code":"record-problem","message":"`+warning)
}

// The places in the config are still worth asking about without the record of moves.
func TestTimeMachine_UnreadableRecord(t *testing.T) {
	a := backupHome(t)
	a.write("data/moves.db", "garbage")
	ask, _ := excluding()
	holds(t, a.backups(ask), "Warning: the record of moves can't be read: ", "\n  included  /conf/config.toml\n")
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
		return // the program itself would ask the real Time Machine
	}
	if out, stderr, code := diskmap(t, append([]string{"timemachine"}, args...)...); out != want || stderr != "diskmap: Time Machine exists only on macOS\n" || code != 1 {
		t.Errorf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
	}
}

func TestTimeMachine_PromisesNothing(t *testing.T) {
	a := backupHome(t)
	a.withKnownPlaces()
	ask, _ := excluding(a.base + "/home/taxes")
	shown := a.backups(ask) + a.backups(ask, "--json") + a.backups(ask, a.base+"/home/taxes", a.base+"/home/gone")
	var files string
	for path, title := range map[string]string{"../../README.md": "\n### Time Machine\n", "../../docs/json.md": "\n## timemachine\n"} {
		all, err := os.ReadFile(path)
		a.must(err)
		files += string(all)
		_, section, ok := strings.Cut(string(all), title)
		if !ok {
			t.Fatalf("%s has no section %q", path, title)
		}
		section, _, _ = strings.Cut(section, "\n## ")
		section, _, _ = strings.Cut(section, "\n### ")
		shown += section
	}
	for _, word := range []string{"backed up", "safe", "will be backed", "addexclusion", "removeexclusion"} {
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
