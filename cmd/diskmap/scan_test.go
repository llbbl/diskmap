package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// setupScan writes a config that scans a small tree, and returns the tree and data_dir.
func setupScan(t *testing.T) (root, data string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data = t.TempDir()
	for _, name := range []string{"a/f", "b/f", "skip/f"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(t.TempDir(), "config.toml")
	body := fmt.Appendf(nil, "data_dir = %q\n[scan]\nroots = [%q]\nexclude = [%q]\n", data, root, root+"/skip")
	if err := os.WriteFile(config, body, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", config)
	t.Setenv("HOME", t.TempDir())
	return root, data
}

// nothing is the summary of an index without anything to tag.
const nothing = "Classified in TIME: 0 projects (0 idle for more than 90 days, 0 with unknown activity), " +
	"0 build folders (0 without a known project), 0 tool caches, 0 user data folders, 0 to review by hand\n"

var elapsed = regexp.MustCompile(`Classified in [0-9.]+m?s:`)

func TestScan_PrintsASummary(t *testing.T) {
	root, _ := setupScan(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"roots from the config": {nil, "Indexed 2 files in 4 folders, 0.0 GiB allocated, in TIME\nINDEX\n" + nothing},
		"folder as argument":    {[]string{root + "/a"}, "Indexed 1 files in 1 folders, 0.0 GiB allocated, in TIME\nINDEX\n" + nothing},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			if err := scanFolders(t.Context(), tc.args, &out); err != nil {
				t.Fatal(err)
			}
			got := regexp.MustCompile(`in [0-9.]+m?s\n.*index-.*\.db\n`).ReplaceAllString(out.String(), "in TIME\nINDEX\n")
			got = elapsed.ReplaceAllString(got, "Classified in TIME:")
			if got != tc.want {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScan_ListsAFewUnreadableFolders(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	root, _ := setupScan(t)
	for i := range 7 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("closed\n%d", i)), 0); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := scanFolders(t.Context(), nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "Could not read 7 folders") || !strings.Contains(got, "  and 2 more\nClassified in ") ||
		strings.Count(got, `closed\n`) != 5 || strings.Count(got, "permission denied") != 5 {
		t.Errorf("output = %q", got)
	}
}

func TestScan_StoppedSaysSoAndLeavesNothing(t *testing.T) {
	_, data := setupScan(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := scanFolders(ctx, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "scan stopped. The unfinished index was removed") {
		t.Errorf("err = %v", err)
	}
	if got := list(t, data); len(got) != 0 {
		t.Errorf("left behind: %q", got)
	}
}
