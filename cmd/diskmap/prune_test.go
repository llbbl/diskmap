package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
)

func pruneOutput(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := pruneHistory(t.Context(), args, &out)
	return out.String(), err
}

var codeLine = regexp.MustCompile(`\n  diskmap prune --remove ([0-9a-f]{12})\n$`)

// previewed runs the preview, checks that it changes nothing and returns what it printed and the code.
func previewed(t *testing.T, dataDir string) (out, code string) {
	t.Helper()
	before := tree(t, dataDir)
	out, err := pruneOutput(t)
	if err != nil {
		t.Fatal(err)
	}
	if after := tree(t, dataDir); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	if found := codeLine.FindStringSubmatch(out); found != nil {
		code = found[1]
	}
	return out, code
}

// pastScans makes n scans of the same folders, the oldest first.
func pastScans(t *testing.T, dataDir string, n int) (paths []string) {
	t.Helper()
	for i := range n {
		paths = append(paths, indexed(t, dataDir, scanEnd+int64(i)*86400, map[string]int64{"a": int64(i + 1)}))
	}
	return paths
}

func TestPrune_DeletesWhatThePreviewLists(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	paths := pastScans(t, data, 5)
	size := sizeOf(t, paths[0])
	budget := 4*size - 1
	budgeted(t, data, fmt.Sprintf("budget = '%d B'", budget))
	saved, err := json.Marshal(plan.Plan{Format: 2, Index: paths[1], Entries: []plan.Entry{{ID: "a"}}})
	if err := errors.Join(err, os.Mkdir(data+"/plans", 0o700), os.WriteFile(data+"/plans/plan-1.json", saved, 0o600)); err != nil {
		t.Fatal(err)
	}

	names := make([]string, len(paths))
	for i, path := range paths {
		names[i] = filepath.Base(path)
	}
	day := func(i int) string { return time.Unix(scanEnd+int64(i)*86400, 0).Format("2006-01-02") }
	out, code := previewed(t, data)
	want := "Scan history uses " + text.Size(5*size) + ", " + text.Size(5*size-budget) + " over the " + text.Size(budget) + " budget.\n" +
		"Would delete 2 indexes, " + text.Size(2*size) + ":\n" +
		"  " + names[0] + "  " + day(0) + "  " + text.Size(size) + "\n" +
		"  " + names[1] + "  " + day(1) + "  " + text.Size(size) + "\n" +
		"    A saved plan reads this index: plan-1.json. It could not copy anything more.\n" +
		"This deletes only diskmap's own index files, never scanned files. A summary of\neach stays in \"diskmap history\".\n" +
		"Nothing was deleted. To delete them, run:\n  diskmap prune --remove " + code + "\n"
	if out != want || code == "" {
		t.Errorf("printed\n%swant\n%s", out, want)
	}

	before := contents(t, data+"/plans")
	out, err = pruneOutput(t, "--remove", code)
	want = "Deleted " + names[0] + ", " + text.Size(size) + "\nDeleted " + names[1] + ", " + text.Size(size) + "\nDeleted 2 indexes, " + text.Size(2*size) + ". Scan history now uses "
	if err != nil || !strings.HasPrefix(out, want) {
		t.Errorf("%v, printed\n%swant\n%s", err, out, want)
	}
	if after := contents(t, data+"/plans"); !maps.Equal(before, after) {
		t.Error("a plan changed")
	}
	for i, path := range paths {
		if _, err := os.Lstat(path); os.IsNotExist(err) != (i < 2) {
			t.Errorf("%s: %v", path, err)
		}
	}

	out = historyOf(t, data)
	for _, want := range []string{"Scan history: 5 scans, ", "  1      1.0 GiB            pruned  " + names[0] + "  summary only\n",
		"  2.0 GiB  +1.0 GiB  pruned  " + names[1] + "  summary only\n", "  1      3.0 GiB  +1.0 GiB  "} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing, printed\n%s", want, out)
		}
	}
	for _, arg := range []string{names[0], paths[0]} {
		refused(t, data, arg, names[0]+" was pruned, only its summary is left")
	}
	refused(t, data, "index-none.db", "no such file")
	if out := compared(t); !strings.Contains(out, "New index "+paths[4]) || !strings.Contains(out, "Old index "+paths[3]) {
		t.Errorf("compared\n%s", out)
	}
	if out, code := previewed(t, data); code != "" || !strings.HasPrefix(out, "Scan history uses ") || !strings.HasSuffix(out, "budget. Nothing to prune.\n") {
		t.Errorf("printed\n%s", out)
	}
}

func TestPrune_NothingToDo(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = 0")
	pastScans(t, data, 3)
	const none = "No budget is set in [history], so there is nothing to prune.\n"
	if out, _ := previewed(t, data); out != none {
		t.Errorf("printed\n%s", out)
	}
	before := tree(t, data)
	if out, err := pruneOutput(t, "--remove", ""); err == nil || out != none {
		t.Errorf("%v, printed\n%s", err, out)
	}
	if _, err := pruneOutput(t, "x"); err == nil || err.Error() != "usage: "+usagePrune {
		t.Errorf("err = %v", err)
	}
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}

	missing := filepath.Join(data, "archive")
	budgeted(t, missing, "")
	for _, args := range [][]string{nil, {"--remove", "0"}} {
		if out, err := pruneOutput(t, args...); err == nil || err.Error() != "data_dir "+missing+" does not exist; drive not mounted?" || out != "" {
			t.Errorf("%v, printed %q", err, out)
		}
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("data_dir was made: %v", err)
	}
}

func TestPrune_SaysWhatKeepsItOverTheBudget(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	paths := pastScans(t, data, 4)
	pinOutput(t, paths[0], true)
	if err := os.WriteFile(filepath.Join(data, "index-1.db.partial"), make([]byte, 3<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := previewed(t, data)
	flat := strings.ReplaceAll(out, "\n", " ")
	if !strings.Contains(out, "Would delete 1 index, ") || !strings.Contains(out, "\n  "+filepath.Base(paths[1])+"  ") || !strings.Contains(flat,
		"over the budget. Every other scan is current, pinned, renamed, among the newest two of its folders, or can't be read. Leftovers of unfinished scans use 3.0 KiB. prune leaves them alone. If no scan, ") {
		t.Errorf("printed\n%s", out)
	}
	if _, err := pruneOutput(t, "--remove", code); err != nil {
		t.Fatal(err)
	}
	out, code = previewed(t, data)
	if code != "" || !strings.Contains(out, "\nNothing can be deleted. Every scan is current, pinned, ") || strings.Contains(out, "run:") {
		t.Errorf("printed\n%s", out)
	}
	for _, i := range []int{0, 2, 3} {
		sizeOf(t, paths[i])
	}
}

func TestPrune_RefusesAnotherSet(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	paths := pastScans(t, data, 4)
	refuse := func(code string, listed int) {
		t.Helper()
		before := tree(t, data)
		out, err := pruneOutput(t, "--remove", code)
		if err == nil || !strings.Contains(err.Error(), "Nothing was deleted") || strings.Count(out, "\n  index-") != listed {
			t.Errorf("%v, printed\n%s", err, out)
		}
		if again := codeLine.FindStringSubmatch(out); listed > 0 && (again == nil || again[1] == code) {
			t.Errorf("no other code, printed\n%s", out)
		}
		if after := tree(t, data); !maps.Equal(before, after) {
			t.Errorf("before %v\nafter  %v", before, after)
		}
	}
	_, code := previewed(t, data)
	refuse("", 2)
	refuse("0123456789ab", 2)
	refuse(strings.ToUpper(code)+" ", 2)
	pinOutput(t, paths[0], true)
	refuse(code, 1)
	pinOutput(t, paths[0], false)
	budgeted(t, data, "budget = '1 TiB'")
	refuse(code, 0)
	budgeted(t, data, "budget = '1 B'")
	indexed(t, data, scanEnd+10*86400, nil)
	refuse(code, 3)
}

func TestPrune_LeavesOtherFiles(t *testing.T) {
	base := t.TempDir()
	data, other := filepath.Join(base, "data"), filepath.Join(base, "other")
	if err := errors.Join(os.Mkdir(data, 0o700), os.Mkdir(other, 0o700)); err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "budget = '1 B'")
	outside := indexed(t, other, scanEnd-1, nil)
	paths := pastScans(t, data, 3)
	saved, err := json.Marshal(plan.Plan{Format: 2, Index: paths[0], Entries: []plan.Entry{{ID: "a"}}})
	if err := errors.Join(err,
		os.Symlink(outside, filepath.Join(data, "index-link.db")),
		os.Symlink(outside, filepath.Join(data, "index-19990101-000000.000.db")),
		os.Mkdir(filepath.Join(data, "index-folder.db"), 0o700),
		os.Link(outside, filepath.Join(data, "index-folder.db", "index-1.db")),
		os.WriteFile(filepath.Join(data, "index-20000101-000000.000.db"), saved, 0o600), // a plan
		os.WriteFile(filepath.Join(data, "index-1.db.partial"), []byte("x"), 0o600),
		os.WriteFile(filepath.Join(data, "moves.db"), []byte("x"), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	want := tree(t, base)
	_, code := previewed(t, data)
	if out, err := pruneOutput(t, "--remove", code); err != nil || !strings.Contains(out, "\nDeleted 1 index, ") {
		t.Fatalf("%v, printed\n%s", err, out)
	}
	got := tree(t, base)
	if _, ok := got[paths[0]+".summary.json"]; !ok {
		t.Error("there is no summary")
	}
	delete(got, paths[0]+".summary.json")
	delete(want, paths[0])
	got[data] = want[data] // its time changed
	if !maps.Equal(want, got) {
		t.Errorf("before %v\nafter  %v", want, got)
	}
}

func TestPrune_StopsAtTheFirstFailure(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	paths := pastScans(t, data, 5)
	mine := paths[1] + ".summary.json"
	if err := os.WriteFile(mine, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, code := previewed(t, data)
	out, err := pruneOutput(t, "--remove", code)
	if err == nil || !strings.HasPrefix(err.Error(), filepath.Base(paths[1])+" was not deleted: its summary could not be saved: "+mine) || !strings.HasSuffix(err.Error(), "move it away first. To go on with the other scans, pin this one: diskmap pin "+filepath.Base(paths[1])) {
		t.Errorf("err = %v", err)
	}
	want := regexp.MustCompile(`^Deleted ` + filepath.Base(paths[0]) + `, .*\nNot deleted: ` + filepath.Base(paths[1]) + `\nNot deleted: ` + filepath.Base(paths[2]) + `\nDeleted 1 index, .*\n$`)
	if !want.MatchString(out) {
		t.Errorf("printed\n%s", out)
	}
	for _, path := range paths[1:] {
		sizeOf(t, path)
	}
	if got, err := os.ReadFile(mine); err != nil || string(got) != "mine" {
		t.Errorf("%q, %v", got, err)
	}
}

func TestPrune_ReadOnlyDataDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to every folder")
	}
	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	pastScans(t, data, 3)
	_, code := previewed(t, data)
	if err := os.Chmod(data, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) }) // TempDir has to remove it
	before := tree(t, data)
	if out, err := pruneOutput(t, "--remove", code); err == nil || !strings.HasSuffix(err.Error(), ": permission denied") || strings.HasPrefix(out, "Deleted") {
		t.Errorf("%v, printed\n%s", err, out)
	}
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestPrune_Stopped(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	paths := pastScans(t, data, 3)
	_, code := previewed(t, data)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	if err := pruneHistory(ctx, []string{"--remove", code}, &out); err == nil || !strings.HasPrefix(err.Error(), "prune stopped: ") || out.String() != "Not deleted: "+filepath.Base(paths[0])+"\n" {
		t.Errorf("%v, printed\n%s", err, out.String())
	}
	sizeOf(t, paths[0])
}

func TestPruneWarning_AfterScanAndImport(t *testing.T) {
	setupScan(t)
	const limit = "[history]\nbudget = '1 KiB'\n"
	config := os.Getenv("DISKMAP_CONFIG")
	scan := func(out io.Writer) error { return scanFolders(t.Context(), nil, out) }
	export := setup(t, t.TempDir(), export)
	imports := os.Getenv("DISKMAP_CONFIG")
	for path, run := range map[string]func(io.Writer) error{
		config:  scan,
		imports: func(out io.Writer) error { return importGDU(t.Context(), []string{export}, out) },
	} {
		t.Setenv("DISKMAP_CONFIG", path)
		var out strings.Builder
		if err := run(&out); err != nil || strings.Contains(out.String(), "budget") {
			t.Errorf("%v, printed\n%s", err, out.String())
		}
		body, err := os.ReadFile(path)
		if err := errors.Join(err, os.WriteFile(path, append(body, limit...), 0o600)); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := run(&out); err != nil || !regexp.MustCompile(`\nScan history uses [0-9]+ KiB, over the 1\.0 KiB budget\. To see what could go, run: diskmap prune\n$`).MatchString(out.String()) {
			t.Errorf("%v, printed\n%s", err, out.String())
		}
		if err := os.WriteFile(path, append(body, strings.Replace(limit, "'1 KiB'", "0", 1)...), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := run(&out); err != nil || strings.Contains(out.String(), "budget") {
			t.Errorf("%v, without a budget it printed\n%s", err, out.String())
		}
	}
}

func TestPrune_LeftoversCostNoScan(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	paths := pastScans(t, data, 4)
	size := sizeOf(t, paths[0])
	if err := os.WriteFile(filepath.Join(data, "index-20000101-000000.000.db.partial"), make([]byte, 5*size), 0o600); err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, fmt.Sprintf("budget = '%d B'", 4*size))
	leftovers := "Leftovers of unfinished scans use " + text.Size(5*size) + ". prune leaves them alone. If no scan,\nimport or classification is running, you can delete them by hand. In data_dir,\ntheir names have \".db.partial\" in them.\n"
	out, _ := previewed(t, data)
	want := "Scan history uses " + text.Size(9*size) + ", " + text.Size(5*size) + " over the " + text.Size(4*size) + " budget.\n" +
		"The scans fit the budget without the leftovers of unfinished ones. Nothing to\nprune.\n" + leftovers
	if out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
	budgeted(t, data, fmt.Sprintf("budget = '%d B'", 3*size))
	out, code := previewed(t, data)
	if code == "" || strings.Count(out, "\n  index-") != 1 || !strings.Contains(out, "\nThe other scans fit the budget without the leftovers of unfinished ones.\n"+leftovers) {
		t.Errorf("printed\n%s", out)
	}
}

func TestPrune_EscapesOddNames(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data\x1b[2J")
	if err := os.MkdirAll(data+"/plans", 0o700); err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "budget = '1 B'")
	paths := pastScans(t, data, 3)
	saved, err := json.Marshal(plan.Plan{Format: 2, Index: paths[0], Entries: []plan.Entry{{ID: "a"}}})
	if err := errors.Join(err, os.WriteFile(data+"/plans/odd\x1b[2J.json", saved, 0o600), os.Mkdir(paths[0]+".summary.json", 0o700)); err != nil {
		t.Fatal(err)
	}
	out, code := previewed(t, data)
	if strings.Contains(out, "\x1b") || !strings.Contains(out, `odd\x1b[2J.json`) {
		t.Errorf("printed %q", out)
	}
	if _, err := pruneOutput(t, "--remove", code); err == nil || strings.Contains(err.Error(), "\x1b") || !strings.Contains(err.Error(), `data\x1b[2J`) {
		t.Errorf("err = %q", err)
	}
}
