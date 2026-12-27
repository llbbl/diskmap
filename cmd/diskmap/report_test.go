package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const scanEnd = 1_700_000_000

func gduFile(name string, gib float64, days int64) string {
	size := int64(gib * (1 << 30))
	return fmt.Sprintf(`{"name":"%s","asize":%d,"dsize":%d,"mtime":%d}`, name, size, size, scanEnd-days*24*60*60)
}

func gduFolder(name string, entries ...string) string {
	return fmt.Sprintf(`[{"name":"%s"},%s]`, name, strings.Join(entries, ","))
}

// reportable imports a made-up home folder and returns data_dir. rules go into the config.
func reportable(t *testing.T, root, rules string, entries ...string) string {
	t.Helper()
	data := t.TempDir()
	file := setup(t, data, fmt.Sprintf(`[1,2,{"progname":"gdu","timestamp":%d},%s]`, scanEnd, gduFolder(root, entries...)))
	t.Setenv("HOME", "/homes/me")
	if err := importGDU(t.Context(), []string{file}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("DISKMAP_CONFIG"), fmt.Appendf(nil, "data_dir = %q\n%s", data, rules), 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func reported(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := printReport(t.Context(), args, nil, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func sampleHome() []string {
	entries := []string{
		gduFolder("Projects",
			gduFolder("active-app", gduFile("go.mod", 0, 3), gduFolder("node_modules", gduFile("x", 7, 3))),
			gduFolder(`bad\u001b[2J\u202e`, gduFile("package.json", 0, 412), gduFolder("node_modules", gduFile("x", 30, 1)))),
		gduFolder(".npm", gduFile("x", 2, 1)),
		gduFolder("go", gduFolder("pkg", gduFolder("mod", gduFile("x", 4, 1)))),
		gduFolder("Documents", gduFile("new", 0, 1), gduFolder("old-videos", gduFile("x", 9, 700))),
		gduFolder("Library", gduFolder("Application Support", gduFile("x", 20, 900))),
		gduFolder("loose", gduFolder("node_modules", gduFile("x", 1, 1))),
	}
	for i := range 11 {
		entries = append(entries, gduFolder(fmt.Sprintf("app-%02d", i), gduFile("go.mod", 0, 100), gduFolder("node_modules", gduFile("x", 1, 1))))
	}
	return entries
}

func TestReport_Prints(t *testing.T) {
	data := reportable(t, "/homes/me", "", sampleHome()...)
	out := reported(t)
	for _, want := range []string{
		"\nStale build output: 12 projects, 41 GiB, idle for more than 90 days\n      30 GiB  412 days idle  ~/Projects/bad\\x1b[2J\\u202e\n",
		"\n  and 2 more, 2.0 GiB\n",
		"\n  Active projects, not listed: 1 project, 7.0 GiB\n",
		"\n  Unknown owner, so not called stale: 1 folder, 1.0 GiB. Reason: no project",
		"\nTool caches: 2 folders, 6.0 GiB\n     4.0 GiB  ~/go/pkg/mod\n              In use, don't clear wholesale.",
		"\n              Command: go clean -modcache\n",
		"\nUser data that may be unused: 1 folder, 9.0 GiB\n",
		"\n     9.0 GiB  700 days old  ~/Documents/old-videos\n",
		"Last use unknown: this system has no\n",
		"\n  Each command cleans the cache that its tool is set to use, which may not be\n",
		"\n  Large files last used long ago: none. Last use unknown: 1 folder, 9.0 GiB.\n",
		"\nReview by hand: 1 folder, 20 GiB\n      20 GiB  ~/Library/Application Support\n",
		"not a promise",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	for _, bad := range []string{"active-app", "~/loose", "different now", "below your home", "Undecided"} {
		if strings.Contains(out, bad) {
			t.Errorf("has %q", bad)
		}
	}
	for line := range strings.Lines(out) {
		if n := utf8.RuneCountInString(line) - 1; n > 80 && !strings.HasPrefix(line, "Index ") {
			t.Errorf("%d columns: %q", n, line)
		}
	}
	if strings.Count(out, "Each command cleans") != 1 {
		t.Error("the note on commands is not there once")
	}
	if t.Failed() {
		t.Log("\n" + out)
	}

	all := reported(t, "--all", data+"/current.db")
	if strings.Contains(all, " more, ") || strings.Count(all, "~/app-") != 11 || !strings.Contains(all, "~/loose/node_modules\n") || strings.Contains(all, "active-app") {
		t.Errorf("--all printed\n%s", all)
	}
}

func TestReport_ChangedRules(t *testing.T) {
	data := reportable(t, "/homes/me", "[rules]\nstale_days = 1000\n", sampleHome()...)
	path, err := currentIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	if out := reported(t); !strings.Contains(out, "different now") || !strings.Contains(out, "\n  diskmap classify '"+path+"'\n") || !strings.Contains(out, "idle for more than 90 days") {
		t.Errorf("printed\n%s", out)
	}
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if out := reported(t); strings.Contains(out, "different now") || !strings.Contains(out, "Stale build output: none, idle for more than 1,000 days") {
		t.Errorf("printed\n%s", out)
	}
}

func TestReport_ScanBelowHome(t *testing.T) {
	reportable(t, "/homes/me/Documents", "", gduFile("x", 3, 800))
	if out := reported(t); !strings.Contains(out, "started below your home folder") {
		t.Errorf("printed\n%s", out)
	}
}

func TestReport_RecentUse(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file, at := filepath.Join(root, "x"), time.Unix(scanEnd-800*24*60*60, 0)
	if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Truncate(file, 3<<30), os.Chtimes(file, at, at)); err != nil {
		t.Fatal(err)
	}
	data := reportable(t, root, "", gduFile("x", 3, 800))
	t.Setenv("HOME", root)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	for days, want := range map[int]string{
		1:   "\nUser data that may be unused: none\n",
		700: "\n     3.0 GiB  800 days old  ~\n              Newest file 2021-09-0",
	} {
		var out strings.Builder
		err := printReport(t.Context(), []string{data + "/current.db"}, func(context.Context, []string) ([]time.Time, error) {
			return []time.Time{time.Unix(scanEnd, 0).AddDate(0, 0, -days)}, nil
		}, &out)
		left := strings.Contains(out.String(), "according to Spotlight now: 1 folder, 3.0 GiB\n")
		if err != nil || !strings.Contains(out.String(), want) || left != (days == 1) {
			t.Errorf("%d days: %v, printed\n%s", days, err, out.String())
		}
	}
}

func TestReport_ChangedSinceTheScan(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "x"), nil, 0o600); err != nil { // modified now
		t.Fatal(err)
	}
	reportable(t, root, "", gduFile("x", 3, 800))
	t.Setenv("HOME", root)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = printReport(t.Context(), nil, func(context.Context, []string) ([]time.Time, error) { return nil, errors.New("asked") }, &out)
	if err != nil || !strings.Contains(out.String(), "a large file changed since the scan: 1 folder, 3.0 GiB\n") || strings.Contains(out.String(), "Spotlight") {
		t.Errorf("%v, printed\n%s", err, out.String())
	}
}

func TestReport_Unclassified(t *testing.T) {
	data := t.TempDir()
	file := setup(t, data, export)
	t.Setenv("HOME", "")
	if err := importGDU(t.Context(), []string{file}, io.Discard); err == nil {
		t.Fatal("the import classified without a home folder")
	}
	t.Setenv("HOME", t.TempDir())
	path, err := currentIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := printReport(t.Context(), nil, nil, io.Discard); err == nil || !strings.HasSuffix(err.Error(), "not classified yet. To classify it, run: diskmap classify '"+path+"'") {
		t.Errorf("err = %v", err)
	}
}

func TestReport_StoppedPrintsNothing(t *testing.T) {
	reportable(t, "/homes/me", "", sampleHome()...)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	err := printReport(ctx, nil, func(context.Context, []string) ([]time.Time, error) { return nil, nil }, &out)
	if err == nil || !strings.Contains(err.Error(), "report stopped") || out.Len() != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}

func TestReport_EscapesUnknownRulesAndReasons(t *testing.T) {
	data := reportable(t, "/homes/me", "", sampleHome()...)
	path, err := currentIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE dir_tags SET rule = char(27) || '[2J' WHERE kind = 'build';
		UPDATE projects SET last_activity = NULL, unknown = char(27) || '[3J'`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	if out := reported(t, "--all"); strings.Contains(out, "\x1b") || !strings.Contains(out, `\x1b[2J`) || !strings.Contains(out, `\x1b[3J`) {
		t.Errorf("printed %q", out)
	}
}
