package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/plan"
)

var memoryLine = regexp.MustCompile(`(?m)^memstats: go_peak_bytes=([0-9]+) rss_peak_bytes=([0-9]+)\n\z`)

func TestMemstats_OnlyAddsALineToStderr(t *testing.T) {
	setupScan(t)
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"version"}, 0},
		{[]string{"history", "--json"}, 0},
		{[]string{"report", "-h"}, 0},
		{[]string{"report"}, 1}, // there is no index
		{[]string{"report", "--json"}, 1},
	} {
		t.Setenv("DISKMAP_MEMSTATS", "")
		wantOut, wantErr, code := diskmap(t, tc.args...)
		if code != tc.code || strings.Contains(wantErr, "memstats") {
			t.Errorf("%v, unset: exit code %d, stderr %q", tc.args, code, wantErr)
		}
		t.Setenv("DISKMAP_MEMSTATS", "1")
		out, stderr, code := diskmap(t, tc.args...)
		if out != wantOut || code != tc.code {
			t.Errorf("%v: exit code %d, want %d, printed\n%swant\n%s", tc.args, code, tc.code, out, wantOut)
		}
		checkMemoryLine(t, stderr, wantErr)
	}
}

// Doctor ends the program itself if something is wrong.
func TestMemstats_DoctorThatFails(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	t.Setenv("DISKMAP_MEMSTATS", "1")
	out, stderr, code := diskmap(t, "doctor", "--json")
	if got := decoded(t, out); got["status"] != statusProblems || code != 1 {
		t.Errorf("exit code %d, printed\n%s", code, out)
	}
	checkMemoryLine(t, stderr, "")
}

// checkMemoryLine wants the line after what the command prints without it.
func checkMemoryLine(t *testing.T, stderr, before string) {
	t.Helper()
	line := memoryLine.FindStringSubmatch(stderr)
	if line == nil || strings.TrimSuffix(stderr, line[0]) != before {
		t.Fatalf("stderr = %q", stderr)
	}
	// Outside of these limits, the unit is wrong.
	for _, value := range line[1:] {
		if n, err := strconv.ParseInt(value, 10, 64); err != nil || n < 1<<20 || n > 4<<30 {
			t.Errorf("%s bytes in %q", value, line[0])
		}
	}
}

// It makes real files to measure with, so it only runs if $DISKMAP_TREE names an empty folder. Half of
// the files are in one folder of old user data, the others in the node_modules of old projects.
func TestTree(t *testing.T) {
	root, files := emptyFolder(t)
	const perFolder, perProject = 20, 1000
	makeFiles(t, files, func(n int) string {
		dir := fmt.Sprintf("Archive/part-%d/folder-%d", n/perProject, n/perFolder)
		if n >= files/2 {
			dir = fmt.Sprintf("Projects/app-%d/node_modules/package-%d", n/perProject, n/perFolder)
		}
		if n >= files/2 && (n == files/2 || n%perProject == 0) {
			return filepath.Join(root, filepath.Dir(filepath.Dir(dir)), "package.json")
		}
		return filepath.Join(root, dir, fmt.Sprintf("file-%d.txt", n))
	})
}

// emptyFolder skips the test unless the environment names a folder to make files in, and how many.
func emptyFolder(t *testing.T) (root string, files int) {
	t.Helper()
	root = os.Getenv("DISKMAP_TREE")
	if root == "" {
		t.Skip("docs/development.md says how to run it")
	}
	files, err := strconv.Atoi(os.Getenv("DISKMAP_TREE_FILES"))
	if err != nil || files < 1 {
		t.Fatal("DISKMAP_TREE_FILES must be the number of files")
	}
	if !filepath.IsAbs(root) {
		t.Fatal("DISKMAP_TREE must be a full path")
	}
	if held, err := os.ReadDir(root); err != nil {
		t.Fatal("DISKMAP_TREE can't be read:", err)
	} else if len(held) > 0 {
		t.Fatal("DISKMAP_TREE must be an empty folder")
	}
	return root, files
}

var treeTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// makeFiles makes old files of up to 4 KB. Every 50th is a hard link to the one before it.
func makeFiles(t *testing.T, files int, at func(n int) string) {
	t.Helper()
	content, previous := bytes.Repeat([]byte("x"), 4000), ""
	for n := range files {
		path := at(n)
		err := os.MkdirAll(filepath.Dir(path), 0o700)
		if n%50 == 49 {
			err = errors.Join(err, os.Link(previous, path))
		} else {
			err = errors.Join(err, os.WriteFile(path, content[:1+n%len(content)], 0o600), os.Chtimes(path, treeTime, treeTime))
		}
		if err != nil {
			t.Fatal(err)
		}
		previous = path
	}
}

// hasDrive names the folder that a started diskmap takes as the base of otherVolume.
const hasDrive = "DISKMAP_TEST_DRIVE"

// runWithDrive is main, but the commands that need a drive or the last use of files get made-up ones.
func runWithDrive(base string) {
	volume := otherVolume(base)
	run := map[string]func(context.Context, []string) error{
		"plan": func(ctx context.Context, args []string) error {
			return printPlan(ctx, args, longAgo, volume, os.Stdout)
		},
		"apply": func(ctx context.Context, args []string) error {
			return applyPlan(ctx, args, longAgo, volume, os.Stdout)
		},
		"audit": func(ctx context.Context, args []string) error { return auditMoves(ctx, args, volume, os.Stdout) },
		"back":  func(ctx context.Context, args []string) error { return moveBack(ctx, args, volume, os.Stdout) },
	}[os.Args[1]]
	if run == nil {
		main()
		return
	}
	printMemory = watchMemory(os.Stderr)
	if err := run(context.Background(), os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "diskmap:", err)
		exit(1)
	}
	printMemory()
}

// Like TestTree, it only runs by hand. It moves all of the files as the five folders of one plan, and prints the memory
// of each command. The number of folders is fixed, because one with more files is what could need more memory.
func TestTree_Moved(t *testing.T) {
	base, files := emptyFolder(t)
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	a := &archive{t: t, base: base}
	const folders = 5
	part := func(n int) string { return fmt.Sprintf("%s/home/Archive/part-%d", base, n) }
	makeFiles(t, files, func(n int) string {
		return fmt.Sprintf("%s/folder-%d/file-%d.txt", part(n*folders/files), n/20, n)
	})
	for n := range folders { // without a file over 100 MB, a folder is in no plan
		large := part(n) + "/large"
		a.must(os.WriteFile(large, nil, 0o600), os.Truncate(large, 100_000_001), os.Chtimes(large, treeTime, treeTime))
	}
	a.write("home/Archive/new", "x") // or else the folder above them would be the only entry
	conf := filepath.Join(t.TempDir(), "config.toml")
	a.must(os.Mkdir(base+"/drive", 0o700), os.Mkdir(base+"/data", 0o700), os.WriteFile(conf, fmt.Appendf(nil,
		"data_dir = %q\n[scan]\nroots = [%q]\n[rules]\nmin_unused_size = 0\n[destinations.nas]\nroot = %q\n[destinations.nas.mirror]\n\"~/Archive\" = %q\n",
		base+"/data", base+"/home", base+"/drive", base+"/drive/Archive"), 0o600))
	t.Setenv("DISKMAP_CONFIG", conf)
	t.Setenv("HOME", base+"/home")
	t.Setenv("DISKMAP_MEMSTATS", "1")
	t.Setenv(hasDrive, base)

	run := func(name string, args ...string) string {
		t.Helper()
		start := time.Now()
		out, stderr, code := diskmap(t, args...)
		took := time.Since(start)
		line := memoryLine.FindStringSubmatch(stderr)
		if code != 0 || line == nil {
			t.Fatalf("%s: exit code %d, stderr %q, printed\n%s", name, code, stderr, out)
		}
		t.Logf("%-24s go_peak_bytes=%s rss_peak_bytes=%s in %s", name, line[1], line[2], took.Round(10*time.Millisecond))
		return out
	}
	code := func(out, flag string) string {
		t.Helper()
		_, found, _ := strings.Cut(out, " "+flag+" ")
		found, _, _ = strings.Cut(found, "\n")
		return found
	}
	run("version", "version")
	run("scan", "scan")
	run("plan --save", "plan", "--save")
	a.path = list(t, base+"/data/plans")[0]
	file, err := plan.Read(t.Context(), a.path)
	a.must(err)
	var covered int64
	for _, e := range file.Entries() {
		covered += e.Files
	}
	if n := len(file.Entries()); n != folders || covered != int64(files+folders) {
		t.Fatalf("the plan has %d folders with %d files", n, covered)
	}
	out := run("apply", "apply", a.path)
	run("apply --approve", "apply", a.path, "--approve", code(out, "--approve"))
	run("audit", "audit")
	run("audit --full", "audit", "--full")
	out = run("apply, all copied", "apply", a.path)
	run("apply --remove", "apply", a.path, "--remove", code(out, "--remove"))
	id := a.newest().ID
	out = run("back", "back", id)
	run("back --approve", "back", id, "--approve", code(out, "--approve"))
	if got := a.states(); got != "done done done done returned" {
		t.Errorf("the record has %s", got)
	}
}
