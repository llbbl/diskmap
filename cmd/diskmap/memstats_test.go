package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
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
	root := os.Getenv("DISKMAP_TREE")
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
	const perFolder, perProject = 20, 1000
	old, content, previous := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), bytes.Repeat([]byte("x"), 4000), ""
	for n := range files {
		dir := fmt.Sprintf("Archive/part-%d/folder-%d", n/perProject, n/perFolder)
		if n >= files/2 {
			dir = fmt.Sprintf("Projects/app-%d/node_modules/package-%d", n/perProject, n/perFolder)
		}
		path := filepath.Join(root, dir, fmt.Sprintf("file-%d.txt", n))
		if n >= files/2 && (n == files/2 || n%perProject == 0) {
			path = filepath.Join(root, filepath.Dir(filepath.Dir(dir)), "package.json")
		}
		err := os.MkdirAll(filepath.Dir(path), 0o700)
		if n%50 == 49 {
			err = errors.Join(err, os.Link(previous, path))
		} else {
			err = errors.Join(err, os.WriteFile(path, content[:1+n%len(content)], 0o600), os.Chtimes(path, old, old))
		}
		if err != nil {
			t.Fatal(err)
		}
		previous = path
	}
}
