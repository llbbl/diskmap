package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/duplicates"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/present"
	"github.com/llbbl/diskmap/internal/report"
)

const runsMain = "DISKMAP_TEST_RUNS_MAIN"

// TestMain lets a test start this binary as diskmap, to see its real exit code and streams.
func TestMain(m *testing.M) {
	if timeMachine() != nil {
		timeMachine = madeUpTimeMachine
	}
	if os.Getenv(runsMain) != "" {
		if base := os.Getenv(hasDrive); base != "" {
			runWithDrive(base)
		} else {
			main()
		}
		return
	}
	// One from the shell would add a line to stderr. Tests that want it set it themselves.
	if err := os.Unsetenv("DISKMAP_MEMSTATS"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// diskmap needs $DISKMAP_CONFIG to be set, so that it never reads a real config.
func diskmap(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	own := filepath.Dir(t.TempDir())
	resolved, err := filepath.EvalSymlinks(own)
	if err != nil {
		t.Fatal(err)
	}
	if conf := os.Getenv("DISKMAP_CONFIG"); !strings.HasPrefix(conf, own) && !strings.HasPrefix(conf, resolved) {
		t.Fatal("the config is not in a folder of this test")
	}
	var out, errs strings.Builder
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	cmd.Env = append(os.Environ(), runsMain+"=1")
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

// decoded also checks that out is one line with one JSON object.
func decoded(t *testing.T, out string) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || strings.Index(out, "\n") != len(out)-1 {
		t.Fatalf("err = %v, printed %q", err, out)
	}
	return got
}

func quoted(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestJSON_History(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = '1 KiB'")
	first := indexed(t, data, 0, nil)
	second := indexed(t, data, scanEnd, map[string]int64{"a": 10, "b": 3})
	damaged := indexed(t, data, scanEnd, nil)
	current := indexed(t, data, scanEnd+3600, map[string]int64{"a": 10})
	pruned := filepath.Join(data, "index-20000101-000000.000.db")
	if err := errors.Join(
		os.WriteFile(damaged, []byte("damaged"), 0o600),
		os.WriteFile(second+".pin", nil, 0o600),
		os.WriteFile(pruned+".summary.json", []byte(`{"format":1,"scan":{"roots":["/mnt/archive/<a>&b","/home/me"],"finished_at":"2000-01-01T02:00:00+02:00","files":4,"allocated":5000000000}}`), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	_, unreadable := index.Open(damaged)
	if unreadable == nil {
		t.Fatal("the damaged index can be read")
	}
	used := sizeOf(t, first) + sizeOf(t, second) + sizeOf(t, damaged) + sizeOf(t, current) + sizeOf(t, pruned+".summary.json")

	// Without an end time, a scan is placed by the time in its name, which is now.
	want := fmt.Sprintf(`{"schema":1,"command":"history","status":"ok","data":{"used_bytes":%d,"used_complete":true,"budget_bytes":1024,"scans":[`, used) +
		fmt.Sprintf(`{"path":%s,"current":false,"pinned":false,"pruned":false,"readable":false,"index_bytes":7,"roots":[],"finished_at":null,"file_count":null,"allocated_bytes":null,"destination":null},`, quoted(t, damaged)) +
		fmt.Sprintf(`{"path":%s,"current":false,"pinned":false,"pruned":false,"readable":true,"index_bytes":%d,"roots":[{"path":"/homes/me"}],"finished_at":null,"file_count":0,"allocated_bytes":0,"destination":null},`, quoted(t, first), sizeOf(t, first)) +
		fmt.Sprintf(`{"path":%s,"current":true,"pinned":false,"pruned":false,"readable":true,"index_bytes":%d,"roots":[{"path":"/homes/me"}],"finished_at":"2023-11-14T23:13:20Z","file_count":1,"allocated_bytes":10737418240,"destination":null},`, quoted(t, current), sizeOf(t, current)) +
		fmt.Sprintf(`{"path":%s,"current":false,"pinned":true,"pruned":false,"readable":true,"index_bytes":%d,"roots":[{"path":"/homes/me"}],"finished_at":"2023-11-14T22:13:20Z","file_count":2,"allocated_bytes":13958643712,"destination":null},`, quoted(t, second), sizeOf(t, second)) +
		fmt.Sprintf(`{"path":%s,"current":false,"pinned":false,"pruned":true,"readable":true,"index_bytes":0,"roots":[{"path":"/mnt/archive/<a>&b"},{"path":"/home/me"}],"finished_at":"2000-01-01T00:00:00Z","file_count":4,"allocated_bytes":5000000000,"destination":null}`, quoted(t, pruned)) +
		fmt.Sprintf(`]},"warnings":[{"code":"note","message":%s},{"code":"note","message":"Scan history is over the budget. To see what could go, run: diskmap prune"}],"error":null}`, quoted(t, unreadable.Error())) + "\n"
	out, stderr, code := diskmap(t, "history", "--json")
	if out != want || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
	}
	decoded(t, out)
}

func TestJSON_HistoryWithoutScans(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = 0")
	const want = `{"schema":1,"command":"history","status":"ok","data":{"used_bytes":0,"used_complete":true,"budget_bytes":null,"scans":[]},"warnings":[],"error":null}` + "\n"
	for _, flag := range []string{"--json", "-json", "--json=true"} {
		if out, stderr, code := diskmap(t, "history", flag); out != want || stderr != "" || code != 0 {
			t.Errorf("%s: exit code %d, stderr %q, printed\n%s", flag, code, stderr, out)
		}
	}
	decoded(t, want)
}

func TestJSON_HistoryIncompleteSize(t *testing.T) {
	var out strings.Builder
	if err := writeJSON(&out, historyJSON(nil, 3072, 0, errors.New("open /mnt/archive: permission denied"))); err != nil {
		t.Fatal(err)
	}
	const want = `{"schema":1,"command":"history","status":"ok","data":{"used_bytes":3072,"used_complete":false,"budget_bytes":null,"scans":[]},` +
		`"warnings":[{"code":"note","message":"The total size is incomplete: open /mnt/archive: permission denied"}],"error":null}` + "\n"
	if out.String() != want {
		t.Errorf("printed\n%swant\n%s", &out, want)
	}
	decoded(t, out.String())
}

func TestJSON_Times(t *testing.T) {
	east := time.FixedZone("", 2*60*60)
	for want, end := range map[string]time.Time{
		`"2026-03-01T09:14:00Z"`: time.Date(2026, 3, 1, 11, 14, 0, 0, east),
		`"9999-12-31T23:00:00Z"`: time.Date(10000, 1, 1, 1, 0, 0, 0, east),
		"null":                   {},
		"null ":                  time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		"null  ":                 time.Date(0, 1, 1, 1, 0, 0, 0, east),
	} {
		var out strings.Builder
		scan := history.Scan{Summary: index.Summary{FinishedAt: end}}
		if err := writeJSON(&out, historyJSON([]history.Scan{scan}, 0, 0, nil)); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), `"finished_at":`+strings.TrimSpace(want)+",") {
			t.Errorf("%v: printed\n%s", end, &out)
		}
	}
}

// A time in milliseconds, read as seconds, is tens of thousands of years away.
func TestJSON_HistoryWithATimeThatCantBeWritten(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	good, far := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd*1000, nil)
	if out, stderr, code := diskmap(t, "history"); !strings.Contains(out, "2 scans") || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
	}
	out, stderr, code := diskmap(t, "history", "--json")
	got := decoded(t, out)
	if got["status"] != "ok" || stderr != "" || code != 0 {
		t.Fatalf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
	}
	ends := map[any]any{}
	for _, scan := range got["data"].(map[string]any)["scans"].([]any) {
		ends[scan.(map[string]any)["path"]] = scan.(map[string]any)["finished_at"]
	}
	if want := map[any]any{good: "2023-11-14T22:13:20Z", far: nil}; !maps.Equal(ends, want) {
		t.Errorf("got %v, want %v", ends, want)
	}
}

func TestJSON_Doctor(t *testing.T) {
	fine := []doctor.Finding{{Level: doctor.OK, Subject: "config", Message: "read from /home/me/config.toml"},
		{Level: doctor.Warn, Subject: "protect", Message: "nothing is at /home/me/taxes", Fix: "Correct the path."},
		{Level: doctor.Unknown, Subject: "destinations.archive", Message: "/mnt/archive did not answer"}}
	const rows = `{"level":"ok","subject":"config","message":"read from /home/me/config.toml","fix":""},` +
		`{"level":"warn","subject":"protect","message":"nothing is at /home/me/taxes","fix":"Correct the path."},` +
		`{"level":"unknown","subject":"destinations.archive","message":"/mnt/archive did not answer","fix":""}`
	for _, tc := range []struct {
		findings     []doctor.Finding
		code         int
		status, rows string
	}{
		{nil, 0, "ok", ""},
		{fine, 0, "ok", rows},
		{append(fine[:3:3], doctor.Finding{Level: doctor.Fail, Subject: "data_dir", Message: "is not set", Fix: "Set data_dir."}), 1, "problems",
			rows + `,{"level":"fail","subject":"data_dir","message":"is not set","fix":"Set data_dir."}`},
	} {
		var out strings.Builder
		result, code := doctorJSON(tc.findings, nil)
		if err := writeJSON(&out, result); err != nil {
			t.Fatal(err)
		}
		if code != tc.code {
			t.Errorf("%s: exit code %d, want %d", tc.status, code, tc.code)
		}
		want := `{"schema":1,"command":"doctor","status":"` + tc.status + `","data":{"findings":[` + tc.rows + `],"links":null},"warnings":[],"error":null}` + "\n"
		if out.String() != want {
			t.Errorf("printed\n%swant\n%s", &out, want)
		}
		decoded(t, out.String())
	}
}

// A missing config is a finding, and doctor stops there, before it looks at the system.
func TestJSON_DoctorFindsAProblem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	const fix = "Copy config.example.toml to that path and edit it."
	want := "fail     config: there is no config file at " + path + "\n         " + fix + "\n\n0 ok, 0 warn, 1 fail, 0 unknown\n"
	if out, stderr, code := diskmap(t, "doctor"); out != want || stderr != "" || code != 1 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
	}
	want = `{"schema":1,"command":"doctor","status":"problems","data":{"findings":[{"level":"fail","subject":"config","message":` +
		quoted(t, "there is no config file at "+path) + `,"fix":"` + fix + `"}],"links":null},"warnings":[],"error":null}` + "\n"
	out, stderr, code := diskmap(t, "doctor", "--json")
	if out != want || stderr != "" || code != 1 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
	}
	decoded(t, out)
}

func TestJSON_Errors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "archive")
	budgeted(t, missing, "")
	for _, tc := range []struct{ command, args, code, message string }{
		{"history", "--json", "failed", "data_dir " + missing + " does not exist; drive not mounted?"},
		{"history", "--json extra", "usage", "usage: " + usageHistory},
		{"history", "--wrong --json", "usage", "flag provided but not defined: -wrong"},
		{"doctor", "--json extra", "usage", "usage: " + usageDoctor},
		{"doctor", "--wrong --json", "usage", "flag provided but not defined: -wrong"},
	} {
		args := append([]string{tc.command}, strings.Fields(tc.args)...)
		want := `{"schema":1,"command":"` + tc.command + `","status":"error","data":null,"warnings":[],"error":{"code":"` + tc.code + `","message":` + quoted(t, tc.message) + "}}\n"
		out, stderr, code := diskmap(t, args...)
		if out != want || code != 1 || !strings.HasSuffix(stderr, "diskmap: "+tc.message+"\n") {
			t.Errorf("%v: exit code %d, stderr %q, printed\n%swant\n%s", args, code, stderr, out, want)
		}
		decoded(t, out)

		args = strings.Fields(tc.command + " " + strings.ReplaceAll(tc.args, "--json", ""))
		if out, text, code := diskmap(t, args...); out != "" || code != 1 || text != stderr {
			t.Errorf("%v: exit code %d, printed %q, stderr %q, and with --json %q", args, code, out, text, stderr)
		}
	}
	if out, stderr, code := diskmap(t, "history", "--json", "-h"); out != "" || code != 0 || !strings.HasPrefix(stderr, "usage: "+usageHistory+"\n") {
		t.Errorf("exit code %d, printed %q, stderr %q", code, out, stderr)
	}
}

func TestJSON_OtherCommandsRejectTheFlag(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	for _, command := range []string{"classify", "import", "pin",
		"rust-targets", "scan", "tui", "unpin"} {
		out, stderr, code := diskmap(t, command, "--json")
		if out != "" || code != 1 || !strings.HasSuffix(stderr, "\ndiskmap: flag provided but not defined: -json\n") {
			t.Errorf("%s: exit code %d, printed %q, stderr %q", command, code, out, stderr)
		}
	}
}

type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestJSON_FailedWriteIsAnError(t *testing.T) {
	budgeted(t, t.TempDir(), "")
	args := []string{"--json"}
	if err := withJSONError(brokenPipe{}, "history", args, listHistory(args, brokenPipe{})); !errors.Is(err, syscall.EPIPE) {
		t.Errorf("err = %v", err)
	}
	if err := withJSONError(brokenPipe{}, "history", args, usageError{flag.ErrHelp}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("err = %v", err)
	}
}

func TestJSON_NamesThatAreNotUTF8(t *testing.T) {
	const name = "/mnt/archive/caf\xe9"
	var out strings.Builder
	scan := history.Scan{Snapshot: index.Snapshot{Path: name}, Summary: index.Summary{Roots: []string{name, "/mnt/archive/café"}}}
	if err := writeJSON(&out, historyJSON([]history.Scan{scan}, 0, 0, nil)); err != nil {
		t.Fatal(err)
	}
	const field = `{"path":"/mnt/archive/caf` + "\ufffd" + `","path_base64":"L21udC9hcmNoaXZlL2NhZuk="`
	if got := out.String(); !strings.Contains(got, `"scans":[`+field+`,"current"`) || !strings.Contains(got, `"roots":[`+field+`},{"path":"/mnt/archive/café"}]`) {
		t.Errorf("printed\n%s", got)
	}
	decoded(t, out.String())
}

func TestJSON_FileNameThatIsNotUTF8(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	path := filepath.Join(data, "index-\xff.db")
	if err := os.WriteFile(path, []byte("damaged"), 0o600); errors.Is(err, syscall.EILSEQ) {
		t.Skip("this file system only takes names that are valid UTF-8")
	} else if err != nil {
		t.Fatal(err)
	}
	out, stderr, code := diskmap(t, "history", "--json")
	scan := decoded(t, out)["data"].(map[string]any)["scans"].([]any)[0].(map[string]any)
	raw, err := base64.StdEncoding.DecodeString(scan["path_base64"].(string))
	if err != nil || string(raw) != path || scan["path"] != filepath.Join(data, "index-\ufffd.db") || stderr != "" || code != 0 {
		t.Errorf("err = %v, exit code %d, stderr %q, printed\n%s", err, code, stderr, out)
	}
}

func TestHistory_TextOfWarnings(t *testing.T) {
	scan := history.Scan{Snapshot: index.Snapshot{Path: "/mnt/archive/index-a.db"}, Size: 7, Err: errors.New("bad\x1b index"), Pinned: true, PinErr: errors.New("bad pin")}
	p := printer{home: "/home/me"}
	p.history([]history.Scan{scan}, 7, 0, errors.New("no access"))
	const want = "Scan history: 1 scan, at least 7 B, no budget\n" +
		"  Ended  Files  Used  Change  Index  Name\n" +
		"  -      -      -             7 B    index-a.db  pinned, can't be read\n" +
		"\nWarning: bad\\x1b index\nWarning: bad pin\nWarning: The total size is incomplete: no access\n"
	if p.String() != want {
		t.Errorf("printed\n%swant\n%s", p.String(), want)
	}
}

// Scripts compare these values, so renaming one in another package must fail here.
func TestJSON_FixedValues(t *testing.T) {
	docs, err := os.ReadFile("../../docs/json.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ got, want string }{
		{statusOK, "ok"}, {statusProblems, "problems"}, {statusError, "error"},
		{string(doctor.OK), "ok"}, {string(doctor.Warn), "warn"}, {string(doctor.Fail), "fail"}, {string(doctor.Unknown), "unknown"},

		{codeFailed, "failed"}, {codeUsage, "usage"}, {codeInterrupted, "interrupted"}, {codeUnclassified, "unclassified"},
		{codeNote, "note"}, {codeScanEnd, "scan-end-unknown"}, {codeRules, "rules-changed"}, {codeBelowHome, "below-home"}, {codeUnprotected, "protection-unchecked"},
		{string(diff.Reversed), "reversed"}, {string(diff.OldNotRecorded), "old-not-recorded"}, {string(diff.NewNotRecorded), "new-not-recorded"},
		{string(diff.ExcludesChanged), "excludes-changed"}, {string(diff.FilesystemsChanged), "filesystems-changed"},
		{string(diff.OtherDrive), "other-drive"}, {string(diff.HardLinks), "hard-links"},

		{string(report.NoOwner), "no-owner"}, {string(index.NotRecorded), "not-recorded"}, {string(index.Incomplete), "incomplete"},
		{string(index.Enclosed), "enclosed"}, {string(index.Undated), "undated"},
		{string(report.NoSpotlight), "not-supported"}, {string(report.CheckFailed), "check-failed"}, {string(report.NotChecked), "not-checked"},
		{string(report.NoLargeFile), "no-large-file"}, {string(report.NoDate), "no-date"}, {string(report.Changed), "changed"},

		{causeCode(index.CauseNoLinkCounts), "no-link-counts"}, {causeCode(index.CauseIncomplete), "incomplete"},
		{causeCode(index.CauseNotRecorded), "not-recorded"}, {causeCode(index.CauseThin), "thin-files"}, {causeCode("a new cause"), "other"},

		{string(diff.Added), "added"}, {string(diff.Removed), "removed"}, {string(diff.Changed), "changed"}, {string(diff.Unknown), "unknown"},
		{string(index.Unreadable), "unreadable"}, {string(index.Protected), "protected"}, {string(index.Vanished), "vanished"}, {string(index.Excluded), "excluded"},
		{string(index.ExcludedFiles), "excluded-files"}, {string(index.OtherFilesystem), "other-filesystem"}, {string(index.Virtual), "virtual"},
		{string(index.Placeholder), "placeholder"}, {string(index.Duplicate), "duplicate"}, {string(diff.NotRecorded), "not-recorded"},
		{string(diff.Unmatched), "unmatched"}, {string(diff.Conflicting), "conflicting"},

		{scanSource(t), "walk"}, {importSource(t), "gdu"},
		{strings.Join(heldNames(t), " "), "__pycache__ build dist next node_modules target venv"},
		{strings.Join(slices.Compact(slices.Sorted(maps.Values(classify.CachePaths()))), " "), "bun cargo go-build go-mod gradle npm nuget pnpm poetry-envs uv"},
		{strings.Join(slices.Sorted(maps.Values(classify.ToolDataPaths())), " "), "docker simulators virtualenvs xcode-derived"},
		{strings.Join(slices.Sorted(maps.Values(classify.ToolchainPaths())), " "), "go nvm pyenv rbenv rustup uv"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
		for word := range strings.FieldsSeq(tc.want) {
			if !strings.Contains(string(docs), "`"+word+"`") {
				t.Errorf("%s is not in the docs", word)
			}
		}
	}

	// Other sections have some of these words too, so each must be in the right line of its own section.
	for _, tc := range []struct{ section, line, got, want string }{
		{"moves", "| `copying` |", moves.Copying.String(), "copying"},
		{"moves", "| `verified` |", moves.Verified.String(), "verified"},
		{"moves", "| `failed` |", moves.Failed.String(), "failed"},
		{"moves", "| `removing` |", moves.Removing.String(), "removing"},
		{"moves", "| `done` |", moves.Done.String(), "done"},
		{"moves", "The warning ", codeRecord, "record-problem"},
		{"audit", "Warnings: ", codeRecord, "record-problem"},
		{"audit", "Warnings: ", codeDrive, "drive-unavailable"},
		{"audit", "| `compared_by` |", byContents, "contents"},
		{"audit", "| `compared_by` |", bySizeAndTime, "size-and-time"},
		{"audit", "| `changed` |", changedContents, "contents"},
		{"audit", "| `changed` |", changedOther, "size-time-or-kind"},
		{"audit", "Each finding has ", levelFail, "fail"},
		{"audit", "Each finding has ", levelWarn, "warn"},
		{"audit", "| `copy-interrupted` |", findCopyInterrupted, "copy-interrupted"},
		{"audit", "| `removal-interrupted` |", findRemovalInterrupted, "removal-interrupted"},
		{"audit", "| `original-still-there` |", findStillThere, "original-still-there"},
		{"audit", "| `original-not-found` |", findNotFound, "original-not-found"},
		{"audit", "| `record-unusable` |", findRecordUnusable, "record-unusable"},
		{"audit", "| `drive-not-identified` |", findUnproven, "drive-not-identified"},
		{"audit", "| `neither-intact` |", findNeither, "neither-intact"},
		{"audit", "| `missing` |", findMissing, "missing"},
		{"audit", "| `changed` |", findChanged, "changed"},
		{"audit", "| `time-changed` |", findTime, "time-changed"},
		{"audit", "| `other-link-target` |", findLinkTarget, "other-link-target"},
		{"audit", "| `unreadable` |", findUnreadable, "unreadable"},
		{"audit", "| `original-changed` |", findOriginalChanged, "original-changed"},
		{"audit", "| `original-unreadable` |", findOriginalUnreadable, "original-unreadable"},
		{"back", "| `not-copied` |", apply.BackNotCopied, "not-copied"},
		{"back", "| `record-unusable` |", apply.BackRecord, "record-unusable"},
		{"back", "| `drive-unavailable` |", apply.BackDrive, "drive-unavailable"},
		{"back", "| `copy-missing` |", apply.BackNoCopy, "copy-missing"},
		{"back", "| `copy-differs` |", apply.BackDiffers, "copy-differs"},
		{"back", "| `parent-missing` |", apply.BackNoParent, "parent-missing"},
		{"back", "| `top-of-volume` |", apply.BackTop, "top-of-volume"},
		{"back", "| `original-place-read-only` |", apply.BackReadOnly, "original-place-read-only"},
		{"back", "| `original-volume-differs` |", apply.BackVolume, "original-volume-differs"},
		{"back", "| `finder-file-stays` |", apply.BackFinder, "finder-file-stays"},
		{"back", "| `original-place-taken` |", apply.BackTaken, "original-place-taken"},
		{"back", "| `original-place-unchecked` |", apply.BackUnchecked, "original-place-unchecked"},
		{"back", "| `not-enough-room` |", apply.BackNoRoom, "not-enough-room"},
		{"back", "| `protected` |", apply.BackProtected, "protected"},
		{"back", "| `record-problem` |", codeRecord, "record-problem"},
		{"plan", "- `problem`: ", problemOf(plan.ProblemNotConnected), "not-connected"},
		{"plan", "- `problem`: ", problemOf(plan.ProblemUnchecked + "timed out"), "check-failed"},
		{"plan", "- `problem`: ", problemOf(plan.ProblemNotMounted), "not-mounted"},
		{"plan", "- `problem`: ", problemOf(plan.ProblemUUIDUnknown), "uuids-not-supported"},
		{"plan", "  `no-uuid` ", problemOf(plan.ProblemNoUUID), "no-uuid"},
		{"plan", "  `no-uuid` ", problemOf(plan.ProblemOtherVolume + "U-2"), "other-volume"},
		{"plan", "  `no-uuid` ", problemOf(plan.ProblemSwapped), "other-volume"},
		{"plan", "  `no-uuid` ", problemOf(plan.ProblemNoSize), "no-size"},
		{"plan", "  `no-uuid` ", problemCode(&plan.Destination{Short: true}), "not-enough-room"},
		{"plan", "  `no-uuid` ", problemOf("a new problem"), "other"},
		{"plan", "- `warnings`: ", warnCode(plan.WarnHardLinked), "hard-linked-files"},
		{"plan", "- `warnings`: ", warnCode(plan.WarnLeftOut), "links-left-out"},
		{"plan", "  and `kept-beside` ", warnCode(plan.WarnKeptBeside + "/mnt/nas/a, so this is kept beside it"), "kept-beside"},
		{"plan", "| `last-use-unknown` |", whyCode(plan.Candidate{Row: report.Row{Unknown: report.NoDate}}), "last-use-unknown"},
		{"plan", "| `no-mirror` |", whyOf(plan.WhyNoMirror), "no-mirror"},
		{"plan", "| `several-mirrors` |", whyOf(plan.WhySeveralMirrors + "a, b"), "several-mirrors"},
		{"plan", "| `same-volume` |", whyOf(plan.WhySameVolume + "nas"), "same-volume"},
		{"plan", "| `target-taken` |", whyOf(plan.WhyTargetTaken + "/mnt/nas/a"), "target-taken"},
		{"plan", "| `already_there` |", bySizeAndTime, "size-and-time"},
		{"plan", "Each entry has ", kindCopy, "copy"},
		{"plan", "Each row of `already_there` has ", kindAdopt, "adopt"},
		{"plan", "- `compared_by`: ", bySizeAndTime, "size-and-time"},
		{"plan", "| `excluded` |", whyOf("it contains /home/me/a" + plan.WhyExcluded), "excluded"},
		{"plan", "| `protected` |", whyOf("it contains /home/me/a" + plan.WhyProtected), "protected"},
		{"plan", "| `other` |", whyOf("a new reason"), "other"},
		{"plan", "Warnings: ", codeScanEnd, "scan-end-unknown"},
		{"plan", "Warnings: ", codeRules, "rules-changed"},
		{"plan", "Warnings: ", codeRoom, "not-enough-room"},
		{"plan", "Warnings: ", codeDrive, "drive-unavailable"},
		{"apply", "| `holds` |", outcomeHolds, "holds"},
		{"apply", "| `only-interrupted` |", outcomeInterrupted, "only-interrupted"},
		{"apply", "| `copied-before` |", outcomeCopied, "copied-before"},
		{"apply", "| `no-longer-holds` |", outcomeRefused, "no-longer-holds"},
		{"apply", "Warnings, ", codeRecord, "record-problem"},
		{"apply", "Warnings, ", codeStaged, "staged-copy"},
		{"apply", "Warnings, ", codeHalfRemoved, "copy-incomplete"},
		{"duplicates", "| `compared_by` |", bySize, "size"},
		{"duplicates", "| `compared_by` |", byContents, "contents"},
		{"duplicates", "| `changed_since_scan` |", string(duplicates.Stale), "changed-since-scan"},
		{"duplicates", "| `in_cloud` |", string(duplicates.InCloud), "in-cloud"},
		{"duplicates", "| `unreadable` |", string(duplicates.Unread), "unreadable"},
		{"duplicates", "- `space`: ", causeCode(duplicates.CauseClones), "clones-unknown"},
		{"duplicates", "- `space`: ", causeCode(duplicates.CausePartial), "partial"},
		{"duplicates", "- `space`: ", causeCode(index.CauseThin), "thin-files"},
		{"duplicates", "Warnings: ", codeUnprotected, "protection-unchecked"},
		{"present", "| `compared_by` |", bySizeAndTime, "size-and-time"},
		{"present", "`compared_by` is ", byContents, "contents"},
		{"present", "- `problem`: ", string(present.Away), "destination-unavailable"},
		{"present", "The warning ", string(present.Away), "destination-unavailable"},
		{"present", "| `same_content` |", string(present.SameContent), "same-content"},
		{"present", "| `other_content` |", string(present.OtherContent), "other-content"},
		{"present", "| `changed_since_scan` |", string(present.Stale), "changed-since-scan"},
		{"present", "| `unreadable` |", string(present.Unread), "unreadable"},
		{"present", "`side` is ", string(present.Original), "original"},
		{"present", "`side` is ", string(present.Copy), "copy"},
		{"present", "- `problem`: ", string(present.NoScan), "no-destination-scan"},
		{"present", "- `problem`: ", string(present.Unreadable), "destination-scan-unreadable"},
		{"present", "- `problem`: ", string(present.Changed), "destination-changed"},
		{"present", "- `problem`: ", string(present.NotScanned), "mirror-not-scanned"},
		{"present", "| `present` |", string(present.Present), "present"},
		{"present", "| `differing` |", string(present.Differing), "differing"},
		{"present", "| `differing` |", string(present.Size), "size"},
		{"present", "| `differing` |", string(present.Time), "time"},
		{"present", "| `differing` |", string(present.SizeAndTime), "size-and-time"},
		{"present", "| `differing` |", string(present.Kind), "other-kind"},
		{"present", "| `only-internal` |", string(present.OnlyInternal), "only-internal"},
		{"present", "| `ambiguous` |", string(present.Ambiguous), "ambiguous"},
		{"present", "| `unknown` |", string(present.Unknown), "unknown"},
		{"present", "| `unknown` |", string(present.Undated), "undated"},
		{"present", "| `unknown` |", string(present.BehindLink), "behind-link"},
		{"present", "Warnings: ", string(present.NoScan), "no-destination-scan"},
		{"present", "Warnings: ", string(present.Unreadable), "destination-scan-unreadable"},
		{"present", "Warnings: ", string(present.Older), "destination-scan-older"},
		{"present", "`destination-changed` ", string(present.Changed), "destination-changed"},
		{"present", "`destination-changed` ", string(present.Incomplete), "destination-incomplete"},
		{"present", "`internal-incomplete` ", string(present.InternalGaps), "internal-incomplete"},
		{"present", "`internal-incomplete` ", string(present.NotScanned), "mirror-not-scanned"},
		{"dev", "`unsure` lists ", causeCode(index.CauseIncomplete), "incomplete"},
		{"dev", "`unsure` lists ", causeCode(index.CauseNotRecorded), "not-recorded"},
		{"dev", "`unsure` lists ", unsureClones, "clones-unknown"},
		{"dev", "- `owner_unknown`: ", string(report.NoOwner), "no-owner"},
		{"dev", "- `owner_unknown`: ", string(report.OwnerNotSeen), "owner-not-seen"},
		{"dev", "- `owner_unknown`: ", string(report.NoProjectFile), "no-project-file"},
		{"dev", "- `unsure`: ", causeCode(index.CauseNoLinkCounts), "no-link-counts"},
		{"dev", "- `unsure`: ", causeCode(index.CauseIncomplete), "incomplete"},
		{"dev", "- `unsure`: ", causeCode(index.CauseNotRecorded), "not-recorded"},
		{"dev", "- `unsure`: ", causeCode(index.CauseThin), "thin-files"},
		{"dev", "- `unsure`: ", causeCode("a new cause"), "other"},
		{"prune", "Warnings: ", codeOverBudget, "over-budget"},
		{"prune", "Warnings: ", codeLeftovers, "scan-leftovers"},
		{"prune", "Warnings: ", codePlans, "plans-unchecked"},
		{"prune", "`saved_plans` means nothing", codeNote, "note"},
		{"timemachine", "| `mode` |", modePaths, "paths"},
		{"timemachine", "| `mode` |", modeKnown, "known"},
		{"timemachine", "| `mode` |", modeSuggest, "suggest"},
		{"timemachine", "| `protected` | It is, is in ", heldProtected, "protected"},
		{"timemachine", "| `kept` |", heldKept, "kept"},
		{"timemachine", "| `no-project` |", heldNoProject, "no-project"},
		{"timemachine", "| `incomplete` |", heldIncomplete, "incomplete"},
		{"timemachine", "| `holds-repository` |", heldRepository, "holds-repository"},
		{"timemachine", "| `changed` |", heldChanged, "changed"},
		{"timemachine", "Warnings in `suggest`: ", codeUnprotected, "protection-unchecked"},
		{"timemachine", "Warnings in `suggest`: ", codeNote, "note"},
		{"timemachine", "- `status`: ", string(doctor.BackupIncluded), "included"},
		{"timemachine", "- `status`: ", string(doctor.BackupExcluded), "excluded"},
		{"timemachine", "- `status`: ", string(doctor.BackupUnknown), "unknown"},
		{"timemachine", "| `missing` |", string(doctor.ReasonMissing), "missing"},
		{"timemachine", "| `not-connected` |", string(doctor.ReasonNotConnected), "not-connected"},
		{"timemachine", "| `no-answer` |", string(doctor.ReasonNoAnswer), "no-answer"},
		{"timemachine", "| `unreadable` |", string(doctor.ReasonUnreadable), "unreadable"},
		{"timemachine", "| `tool-failed` |", string(doctor.ReasonToolFailed), "tool-failed"},
		{"timemachine", "| `unmatched` |", string(doctor.ReasonUnmatched), "unmatched"},
		{"timemachine", "On Linux ", string(doctor.ReasonNotSupported), "not-supported"},
		{"timemachine", "On Linux ", codeNotSupported, "not-supported"},
		{"timemachine", "`status` of the envelope", codeRecord, "record-problem"},
		{"timemachine", "| `config` |", keptConfig, "config"},
		{"timemachine", "| `protected` |", keptProtected, "protected"},
		{"timemachine", "| `mirror-source` |", keptSource, "mirror-source"},
		{"timemachine", "| `archive` |", keptArchive, "archive"},
		{"timemachine", "| `move-record` |", keptRecord, "move-record"},
		{"timemachine", "| `plans` |", keptPlans, "plans"},
		{"timemachine", "| `pinned-scan` |", keptPin, "pinned-scan"},
		{"timemachine", "| `current-index` |", keptIndex, "current-index"},
		{"timemachine", "| `moved-copy` |", keptCopy, "moved-copy"},
		{"timemachine", "| `project` |", keptProject, "project"},
		{"timemachine", "More warnings in `known`: ", codeExcluded, "important-excluded"},
		{"timemachine", "More warnings in `known`: ", codeStatusUnknown, "status-unknown"},
		{"timemachine", "More warnings in `known`: ", codeNote, "note"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
		_, section, _ := strings.Cut(string(docs), "\n## "+tc.section+"\n")
		section, _, _ = strings.Cut(section, "\n## ")
		_, line, _ := strings.Cut(section, "\n"+tc.line)
		line, _, _ = strings.Cut(tc.line+line, "\n")
		if line == tc.line || !strings.Contains(line, "`"+tc.want+"`") {
			t.Errorf("%s is not in the line %q of the section %s of the docs", tc.want, tc.line, tc.section)
		}
	}
}

func problemOf(problem string) string { return problemCode(&plan.Destination{Problem: problem}) }

func whyOf(why string) string { return whyCode(plan.Candidate{Why: why}) }

func sourceOf(t *testing.T, data string) string {
	t.Helper()
	r, err := index.Open(currentOf(t, data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	return r.Summary().Source
}

func scanSource(t *testing.T) string {
	t.Helper()
	_, data := setupScan(t)
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	return sourceOf(t, data)
}

func importSource(t *testing.T) string {
	t.Helper()
	return sourceOf(t, reportable(t, "/homes/me", "", gduFile("new", 0, 1)))
}

// heldNames returns what a project with every kind of build output holds.
func heldNames(t *testing.T) (names []string) {
	t.Helper()
	entries := []string{gduFile("package.json", 0, 412), gduFolder("target", gduFile("CACHEDIR.TAG", 0, 1)), gduFolder(".venv", gduFile("pyvenv.cfg", 0, 1))}
	for _, name := range []string{"node_modules", "__pycache__", ".next", "dist", "build"} {
		entries = append(entries, gduFolder(name, gduFile("x", 1, 1)))
	}
	reportable(t, "/homes/me", "", gduFolder("app", entries...))
	stale := decoded(t, reported(t, "--json"))["data"].(map[string]any)["stale"].(map[string]any)
	for _, name := range stale["rows"].([]any)[0].(map[string]any)["holds"].([]any) {
		names = append(names, name.(string))
	}
	return names
}
