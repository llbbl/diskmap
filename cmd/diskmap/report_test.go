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
		"\nStale build output: 12 projects, 41 GiB, idle for more than 90 days\n  Removing all of it would free about 41 GiB.\n  Clones, snapshots and later changes can make that less.\n      30 GiB  412 days idle  ~/Projects/bad\\x1b[2J\\u202e\n",
		"\n  and 2 more, 2.0 GiB\n",
		"\n  Active projects, not listed: 1 project, 7.0 GiB\n",
		"\n  Unknown owner, so not called stale: 1 folder, 1.0 GiB. Reason: no project",
		"\nTool caches: 2 folders, 6.0 GiB\n  Removing all of it would free about 6.0 GiB.\n  Clones, snapshots and later changes can make that less.\n     4.0 GiB  ~/go/pkg/mod\n              In use, don't clear wholesale.",
		"\n              Command: go clean -modcache\n",
		"\nUser data that may be unused: 1 folder, 9.0 GiB\n  Removing all of it would free about 9.0 GiB.\n  Clones, snapshots and later changes can make that less.\n",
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

func TestReport_EstimatesWhatIsStillListed(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(scanEnd-800*24*60*60, 0)
	entries := []string{gduFile("new", 0, 1)}
	for name, gib := range map[string]int64{"old": 2, "recent": 3} {
		file := filepath.Join(root, name, "x")
		if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o700), os.WriteFile(file, nil, 0o600), os.Truncate(file, gib<<30), os.Chtimes(file, at, at)); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, gduFolder(name, gduFile("x", float64(gib), 800)))
	}
	reportable(t, root, "", entries...)
	t.Setenv("HOME", root)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = printReport(t.Context(), nil, func(_ context.Context, paths []string) (dates []time.Time, _ error) {
		for _, path := range paths {
			days := 700
			if strings.Contains(path, "/recent/") {
				days = 1
			}
			dates = append(dates, time.Unix(scanEnd, 0).AddDate(0, 0, -days))
		}
		return dates, nil
	}, &out)
	if err != nil || !strings.Contains(out.String(), "may be unused: 1 folder, 2.0 GiB\n  Removing all of it would free about 2.0 GiB.\n") {
		t.Errorf("%v, printed\n%s", err, out.String())
	}
}

func TestReport_FailedEstimate(t *testing.T) {
	data := reportable(t, "/homes/me", "", gduFolder("app", gduFile("go.mod", 0, 100), gduFolder("node_modules", gduFile("broken", 0.01, 1))))
	path, err := currentIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Only the estimate reads the allocation of such a small file.
	_, err = db.Exec(`ALTER TABLE files RENAME TO stored; CREATE VIEW files AS SELECT rowid, dir_id, name, size,
		IIF(name = 'broken', abs(-9223372036854775807 - dir_id / dir_id), allocated) AS allocated, mtime, dev, ino, nlink FROM stored`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := printReport(t.Context(), nil, nil, &out); err == nil || !strings.Contains(err.Error(), "estimate reclaimable space") || out.Len() != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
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

func TestReport_Protected(t *testing.T) {
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/go\", \"~/projects/BAD\\u001b[2J\\u202e/node_modules/x\", \"~/Documents/old\", \"/System/Volumes/Data/homes/me/app-00\"]\n", sampleHome()...)
	out := reported(t, "--all")
	for _, want := range []string{
		"\nStale build output: 12 projects, 41 GiB total, 31 GiB protected, 10 GiB eligible\nfor cleanup, idle for more than 90 days\n  Removing what is eligible would free about 10 GiB.\n  Clones, snapshots and later changes can make that less.\n",
		"\n      30 GiB  412 days idle  protected  ~/Projects/bad\\x1b[2J\\u202e\n",
		"The config protects\n              ~/projects/BAD\\x1b[2J\\u202e/node_modules/x.\n",
		"\n     1.0 GiB  100 days idle  protected  ~/app-00\n",
		"\n     1.0 GiB  100 days idle  ~/app-01\n",
		"\nTool caches: 2 folders, 6.0 GiB total, 4.0 GiB protected, 2.0 GiB eligible for\ncleanup\n",
		"\n     4.0 GiB  protected  ~/go/pkg/mod\n              The config protects ~/go.\n     2.0 GiB  ~/.npm\n",
		"\n              Command: npm cache clean --force\n",
		"\nUser data that may be unused: 1 folder, 9.0 GiB\n",
		"\n     9.0 GiB  700 days old  ~/Documents/old-videos\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	if strings.Contains(out, "go clean") || strings.ContainsAny(out, "\x1b\u202e") {
		t.Error("has a command for a protected cache, or an unsafe character")
	}
	if t.Failed() {
		t.Log("\n" + out)
	}
}

func TestReport_ProtectedNextToBuildOutput(t *testing.T) {
	node := func(name string, entries ...string) string {
		return gduFolder(name, append(entries, gduFile("package.json", 0, 412), gduFolder("node_modules", gduFile("x", 1, 1)))...)
	}
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/Projects/near/notes\", \"~/Projects/whole\", \"~/Projects/inside/node_modules/x\", \"~/Work\"]\n",
		gduFolder("Projects", node("near", gduFolder("notes", gduFile("n", 0, 412))), node("whole"), node("inside")), gduFolder("Work", node("below")))
	out := reported(t)
	for path, protected := range map[string]bool{"~/Projects/near": false, "~/Projects/whole": true, "~/Projects/inside": true, "~/Work/below": true} {
		mark := map[bool]string{true: "protected  "}[protected]
		if !strings.Contains(out, "\n     1.0 GiB  412 days idle  "+mark+path+"\n") {
			t.Errorf("%s: protected should be %v", path, protected)
		}
	}
	if t.Failed() {
		t.Log("\n" + out)
	}
}

func TestReport_CommandThatCouldCleanProtected(t *testing.T) {
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/go\", \"~/Library/pnpm\"]\n",
		gduFolder("go", gduFolder("pkg", gduFolder("mod", gduFile("x", 4, 1)))), gduFolder(".go", gduFolder("pkg", gduFolder("mod", gduFile("x", 2, 1)))),
		gduFolder("Library", gduFolder("pnpm", gduFolder("store", gduFile("x", 5, 1)))), gduFolder(".pnpm-store", gduFile("x", 1, 1)))
	out := reported(t)
	for _, want := range []string{
		"\nTool caches: 4 folders, 12 GiB total, 9.0 GiB protected, 3.0 GiB eligible for\ncleanup\n",
		"\n     2.0 GiB  ~/.go/pkg/mod\n              In use, don't clear wholesale. No cleanup command, because it\n              could also clean ~/go, which the config protects.\n",
		"could also clean ~/Library/pnpm, which the config protects.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	if strings.Contains(out, "Command: ") || t.Failed() {
		t.Error("\n" + out)
	}
}

func TestReport_ProtectedCantBeChecked(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	locked, loop := filepath.Join(root, "locked"), filepath.Join(root, "loop")
	if err := errors.Join(os.Mkdir(locked, 0), os.Symlink(loop, loop)); err != nil {
		t.Fatal(err)
	}
	video := func(name string) string { return gduFolder(name, gduFolder("a", gduFile("x", 3, 800))) }
	reportable(t, root, "[protect]\npaths = [\"~/locked/a\", \"~/loop/a\"]\n", gduFile("new", 0, 1), gduFile("big", 2, 800), video("locked"), video("loop"), video("free"))
	t.Setenv("HOME", root)
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	folders, files := reported(t), filed(t)
	for path, why := range map[string]string{locked: "permission denied", loop: "too many levels of symbolic links"} {
		want := path + "/a, which the config protects, can't be checked (" + why + "). Rows are marked by its name only."
		for _, out := range []string{folders, files} {
			if !strings.Contains(strings.Join(strings.Fields(out), " "), want) {
				t.Errorf("%q is missing in\n%s", want, out)
			}
		}
		if !strings.Contains(folders, "protected  ~/"+filepath.Base(path)+"\n") {
			t.Errorf("%s is not marked in\n%s", path, folders)
		}
	}
	if !strings.Contains(folders, "800 days old  ~/free\n") {
		t.Errorf("printed\n%s", folders)
	}
}

func TestReport_CommandOfAProtectedCacheNotScanned(t *testing.T) {
	caches := []string{gduFolder(".go", gduFolder("pkg", gduFolder("mod", gduFile("x", 4, 1)))), gduFolder(".pnpm-store", gduFile("x", 2, 1)),
		gduFolder(".npm", gduFile("x", 1, 1))}
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/go/pkg/mod/keep\", \"~/Library/pnpm\"]\n", caches...)
	out := reported(t)
	for _, want := range []string{"\nTool caches: 3 folders, 7.0 GiB\n", "could also clean ~/go/pkg/mod/keep, which the config protects.",
		"could also clean ~/Library/pnpm, which the config protects.", "Command: npm cache clean --force\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	if strings.Count(out, "Command: ") != 1 || strings.Contains(out, "protected  ") || t.Failed() {
		t.Error("\n" + out)
	}
}
