package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/index"
)

// linkedHome scans a home folder with symlinks and then changes it. The only destination is not connected.
func linkedHome(t *testing.T) (home, data string) {
	t.Helper()
	home, data = setupScan(t)
	t.Setenv("HOME", home)
	t.Setenv("TZ", "UTC") // for diskmap itself
	f, err := os.OpenFile(os.Getenv("DISKMAP_CONFIG"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	drive := filepath.Join(t.TempDir(), "nas")
	_, err = fmt.Fprintf(f, "[destinations.nas]\nroot = %q\n", drive)
	links := map[string]string{"fine": "a", "gone": "a", "away": drive + "/x\x1b", "loop": "loop"}
	for i := range 11 {
		links[fmt.Sprintf("b/l%02d", i)] = "../nothing"
	}
	for path, target := range links {
		err = errors.Join(err, os.Symlink(target, filepath.Join(home, path)))
	}
	if err := errors.Join(err, f.Close(), scanFolders(t.Context(), nil, io.Discard), os.Remove(filepath.Join(home, "gone"))); err != nil {
		t.Fatal(err)
	}
	return home, data
}

func finished(t *testing.T, path string) time.Time {
	t.Helper()
	r, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	return r.Summary().FinishedAt.UTC()
}

func TestDoctor_LinksText(t *testing.T) {
	home, data := linkedHome(t)
	path := currentOf(t, data)
	drive, err := os.Readlink(filepath.Join(home, "away"))
	if err != nil {
		t.Fatal(err)
	}
	drive = strings.ReplaceAll(drive, "\x1b", `\x1b`)
	row := func(i int) string { return fmt.Sprintf("    ~/b/l%02d -> ../nothing\n", i) }
	var first string
	for i := range 9 {
		first += row(i)
	}
	before := []map[string]string{tree(t, home), tree(t, data)}
	for _, tc := range []struct {
		args []string
		rest string
	}{{[]string{"--links"}, "    and 2 more\n"}, {[]string{"--links", "--all"}, row(9) + row(10)}} {
		out, stderr, code := diskmap(t, append([]string{"doctor"}, tc.args...)...)
		findings, section, _ := strings.Cut(out, "\nSymlinks in")
		holds(t, findings, "\nwarn     links: broken symlinks: 12 of the 15 in the current index. On a drive that is not connected: 1. Could not be checked: 0\n", " unknown\n")
		if strings.Contains(findings, " Time Machine exclusions: ") != (runtime.GOOS != "linux") {
			t.Errorf("printed\n%s", findings)
		}
		if stderr != "" || code != 1 { // the destination failed
			t.Errorf("exit code %d, stderr %q", code, stderr)
		}
		equal(t, section, " the index "+path+`
  Scanned `+finished(t, path).Format("2006-01-02 15:04")+`. The symlinks listed then were looked at just now.
  Fine: 1
  Changed since the scan, so gone or no longer a symlink: 1
  Could not be checked: 0
  Target on a drive or share that is not connected or gives no answer: 1
    ~/away -> `+drive+`
  Broken, because nothing is at the target: 12
    ~/loop -> loop
`+first+tc.rest)
		for _, word := range []string{"safe", "delete", "remove"} {
			if strings.Contains(section, word) {
				t.Errorf("%q is in\n%s", word, section)
			}
		}
	}
	if !maps.Equal(before[0], tree(t, home)) || !maps.Equal(before[1], tree(t, data)) {
		t.Error("something changed")
	}
}

func TestJSON_DoctorLinks(t *testing.T) {
	home, data := linkedHome(t)
	path := currentOf(t, data)
	drive, err := os.Readlink(filepath.Join(home, "away"))
	if err != nil {
		t.Fatal(err)
	}
	row := func(name, target string) string {
		return `{"link":{"path":` + quoted(t, filepath.Join(home, name)) + `},"target":{"path":` + quoted(t, target) + `}}`
	}
	rows := []string{row("loop", "loop")}
	for i := range 11 {
		rows = append(rows, row(fmt.Sprintf("b/l%02d", i), "../nothing"))
	}
	for _, tc := range []struct {
		args  []string
		shown int
	}{{[]string{"--links", "--json"}, 10}, {[]string{"--links", "--all", "--json"}, 12}} {
		out, stderr, code := diskmap(t, append([]string{"doctor"}, tc.args...)...)
		_, got, _ := strings.Cut(out, `],"links":`)
		equal(t, got, `{"index":{"path":`+quoted(t, path)+`},"finished_at":"`+finished(t, path).Format(time.RFC3339)+
			`","total_count":15,"fine_count":1,"changed_count":1,"unreadable_count":0,"target_not_connected":{"total_count":1,"truncated":false,"rows":[`+
			row("away", drive)+`]},"broken":{"total_count":12,"truncated":`+fmt.Sprint(tc.shown < 12)+`,"rows":[`+strings.Join(rows[:tc.shown], ",")+"]}}},\"warnings\":[],\"error\":null}\n")
		if status := decoded(t, out)["status"]; status != "problems" || stderr != "" || code != 1 {
			t.Errorf("status %v, exit code %d, stderr %q", status, code, stderr)
		}
	}
}

// Broken links are only a warning, and so change neither the status nor the exit code.
func TestDoctor_BrokenLinksAreNoFailure(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	root := t.TempDir()
	if err := os.Symlink("nothing", filepath.Join(root, "l")); err != nil {
		t.Fatal(err)
	}
	listing(t, data, root, index.Scan{FinishedAt: scanEnd}, nil, listedFile{"l", 7, scanEnd, unix.S_IFLNK})
	fails := func(args ...string) (n int, out string) {
		out, _, _ = diskmap(t, append([]string{"doctor"}, args...)...)
		return strings.Count(out, "\nfail "), out
	}
	without, _ := fails()
	with, out := fails("--links")
	holds(t, out, "\nwarn     links: broken symlinks: 1 of the 1 in the current index. On a drive that is not connected: 0. Could not be checked: 0\n")
	if with != without {
		t.Errorf("%d failures instead of %d in\n%s", with, without, out)
	}
}

func TestDoctor_NoLinksWithoutTheFlag(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	path := indexed(t, data, scanEnd, nil)
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"doctor"}, {"doctor", "--json"}} {
		out, stderr, _ := diskmap(t, args...)
		if stderr != "" || strings.Contains(strings.ReplaceAll(out, `"links":null`, ""), "links") {
			t.Errorf("%v: stderr %q, printed\n%s", args, stderr, out)
		}
		out, stderr, _ = diskmap(t, append(args, "--links")...)
		holds(t, out, "not checked: index can't be read")
		if stderr != "" || strings.Contains(out, "Symlinks in") || strings.Contains(out, `"links":{`) {
			t.Errorf("%v with --links: stderr %q, printed\n%s", args, stderr, out)
		}
	}
}

func TestDoctor_LinksInAnImport(t *testing.T) {
	reportable(t, "/homes/me", "", gduFile("f", 0, 1))
	out, _, _ := diskmap(t, "doctor", "--links")
	holds(t, out, "\nunknown  links: not checked: the current index doesn't say which entries are symlinks, because an import or an earlier diskmap made it\n"+
		"         Make a new index with \"diskmap scan\", then run doctor again.\n")
	if strings.Contains(out, "Symlinks in") {
		t.Errorf("printed\n%s", out)
	}
}

func TestDoctor_AllNeedsLinks(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	if err := checkSetup([]string{"--all"}); err == nil || !strings.HasPrefix(err.Error(), "--all needs --links") {
		t.Errorf("err = %v", err)
	}
}

// excludedPaths is the environment variable for what the program's made-up Time Machine excludes, one path per line, or "fail".
const excludedPaths = "DISKMAP_TEST_EXCLUDED"

func madeUpTimeMachine() doctor.AskExcluded {
	paths := os.Getenv(excludedPaths)
	if paths == "fail" {
		return func(context.Context, []string) ([]byte, error) { return nil, errors.New("tmutil: exit status 64") }
	}
	ask, _ := excluding(strings.Split(paths, "\n")...)
	return ask
}

// finding returns the text and checks that the finding changes neither the exit code nor the status.
func (a *archive) finding(ask doctor.AskExcluded) string {
	a.t.Helper()
	findings := []doctor.Finding{backupFinding(ask, time.Minute)}
	var out strings.Builder
	code := doctor.Report(&out, findings)
	if result, jsonCode := doctorJSON(findings, nil); code != 0 || jsonCode != 0 || result.Status != statusOK {
		a.t.Errorf("exit code %d, with JSON %d and status %s", code, jsonCode, result.Status)
	}
	return strings.ReplaceAll(out.String(), a.base, "")
}

func TestDoctor_TimeMachine(t *testing.T) {
	a := backupHome(t)
	none, _ := excluding()
	equal(t, a.finding(none), "ok       Time Machine exclusions: places that diskmap expects to be kept: 1. Reported as excluded: 0. Not known: 0. diskmap can't tell whether Time Machine is turned on.\n"+
		"\n1 ok, 0 warn, 0 fail, 0 unknown\n")

	a, pinned, _ := everyKept(t)
	const all = `For the full list, run "diskmap timemachine".` + "\n"
	const away = "/home/external/taxes, because destination external: it is not connected"
	equal(t, a.finding(none), "unknown  Time Machine exclusions: places that diskmap expects to be kept: 13. Reported as excluded: 0. Not known: 1 ("+away+")\n"+
		"         "+all+"\n0 ok, 0 warn, 0 fail, 1 unknown\n")

	ask, _ := excluding(a.base+"/home/taxes", a.base+"/home/Projects/app", a.base+"/archive/photos", pinned)
	const message = "places that diskmap expects to be kept: 13. Reported as excluded: 4 (/home/taxes; /home/Projects/app; /archive/photos; 1 more). Not known: 1 (" + away + ")"
	const review = "Each one and the folders above it are worth reviewing in the Time Machine settings. diskmap can't tell which rule excludes a path. "
	equal(t, a.finding(ask), "warn     Time Machine exclusions: "+message+"\n         "+review+all+"\n0 ok, 1 warn, 0 fail, 0 unknown\n")
	var out strings.Builder
	result, _ := doctorJSON([]doctor.Finding{backupFinding(ask, time.Minute)}, nil)
	a.must(writeJSON(&out, result))
	equal(t, strings.ReplaceAll(out.String(), a.base, ""), `{"schema":1,"command":"doctor","status":"ok","data":{"findings":[{"level":"warn","subject":"Time Machine exclusions","message":"`+message+
		`","fix":"`+review+`For the full list, run \"diskmap timemachine\"."}],"links":null},"warnings":[],"error":null}`+"\n")

	broken := func(context.Context, []string) ([]byte, error) { return nil, errors.New("tmutil: exit status 64") }
	holds(t, a.finding(broken), "unknown  Time Machine exclusions: places that diskmap expects to be kept: 13. Reported as excluded: 0. "+
		"Not known: 13 (/conf/config.toml, because Time Machine could not be asked or its answer can't be read; "+
		"/home/taxes, because Time Machine could not be asked or its answer can't be read; /home/Projects/app, because Time Machine could not be asked or its answer can't be read; 10 more)\n")
}

func TestDoctor_TimeMachineWithoutTheRecord(t *testing.T) {
	a := backupHome(t)
	a.write("data/moves.db", "garbage")
	none, _ := excluding()
	holds(t, a.finding(none), "unknown  Time Machine exclusions: ", ". Not known: 1 (/conf/moves.db, because nothing is there). Some places could be missing from this\n")
}

func TestDoctor_TimeMachineWithAnUnclassifiedIndex(t *testing.T) {
	a := backupHome(t)
	listing(t, a.base+"/data", a.base+"/home", index.Scan{FinishedAt: scanEnd}, nil)
	none, _ := excluding()
	holds(t, a.finding(none), "unknown  Time Machine exclusions: ",
		". Not known: 0. Some places could be missing from this: Project folders are not covered: the index is not classified yet\n         For the full list, ")
}

func TestDoctor_TimeMachineOddName(t *testing.T) {
	a := backupHome(t)
	a.write("home/a\nb", "x")
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[protect]\npaths = [%q]\n", a.base+"/data", a.base+"/home/a\nb"))
	ask, _ := excluding(a.base + "/home/a\nb")
	holds(t, a.finding(ask), `Reported as excluded: 1 (/home/a\nb). Not known: 0`+"\n")
}

// The question doesn't end with its context here, like a lookup on a dead share. The bubble also waits for the
// goroutine that backupFinding leaves behind, which must not read the config after this test.
func TestDoctor_TimeMachineGivesNoAnswer(t *testing.T) {
	everyKept(t)
	synctest.Test(t, func(t *testing.T) {
		answer := make(chan struct{})
		defer close(answer)
		start := time.Now()
		f := backupFinding(func(context.Context, []string) ([]byte, error) { <-answer; return nil, nil }, time.Second)
		if want := (doctor.Finding{Level: doctor.Unknown, Subject: "Time Machine exclusions", Message: "not known, because there was no answer within 1s", Fix: `To wait longer, run "diskmap timemachine".`}); f != want {
			t.Errorf("got %+v, want %+v", f, want)
		}
		if took := time.Since(start); took != time.Second {
			t.Errorf("it took %v", took)
		}
	})
}

func TestDoctor_TimeMachineInTheProgram(t *testing.T) {
	a, _, _ := everyKept(t)
	before := tree(t, a.base)
	var fails int
	for i, tc := range []struct{ excluded, level string }{{"", "unknown"}, {a.base + "/home/taxes", "warn"}, {"fail", "unknown"}} {
		t.Setenv(excludedPaths, tc.excluded)
		out, stderr, code := diskmap(t, "doctor")
		n := strings.Count(out, "\nfail ")
		if i == 0 {
			fails = n
		}
		if stderr != "" || code != 1 || n != fails { // the destination failed
			t.Errorf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
		}
		asJSON, _, code := diskmap(t, "doctor", "--json")
		if status := decoded(t, asJSON)["status"]; status != "problems" || code != 1 {
			t.Errorf("status %v, exit code %d", status, code)
		}
		if runtime.GOOS == "linux" {
			if strings.Contains(out+asJSON, "Time Machine") {
				t.Errorf("printed\n%s%s", out, asJSON)
			}
			continue
		}
		holds(t, out, fmt.Sprintf("\n%-8s Time Machine exclusions: places", tc.level))
		holds(t, asJSON, `{"level":"`+tc.level+`","subject":"Time Machine exclusions",`)
	}
	if !maps.Equal(before, tree(t, a.base)) {
		t.Error("something changed")
	}
}

// holds is has for text.
func holds(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}
