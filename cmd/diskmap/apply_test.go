package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
)

// drive is on another volume than every temporary folder, on each system. It is only looked at.
const drive = "/dev"

func connected(string) (mount.Volume, error) {
	var st unix.Stat_t
	err := unix.Stat(drive, &st)
	return mount.Volume{Mounted: true, Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}, err
}

// savedPlan is like planned, and also saves the plan.
func savedPlan(t *testing.T, folders ...string) (base, path string) {
	t.Helper()
	base = planned(t, folders...)
	replace(t, os.Getenv("DISKMAP_CONFIG"), base+"/drive", drive)
	var out strings.Builder
	if err := printPlan(t.Context(), []string{"--save"}, longAgo, connected, &out); err != nil {
		t.Fatal(err)
	}
	files := list(t, base+"/data/plans")
	if len(files) != 1 {
		t.Fatalf("saved %q", files)
	}
	if !strings.HasSuffix(out.String(), "\n"+plan.Saved+files[0]+"\n") {
		t.Errorf("printed\n%s", out.String())
	}
	return base, files[0]
}

func replace(t *testing.T, path, old, with string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%q is not in %s", old, data)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(data), old, with)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st, err := d.Info()
		if err == nil {
			found[path] = fmt.Sprint(st.Mode(), st.Size(), st.ModTime())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func TestApply_Holds(t *testing.T) {
	base, path := savedPlan(t, "Documents/old\x1b[2J\u202e", "Music/album")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before := tree(t, base)
	var out strings.Builder
	if err := applyPlan(t.Context(), []string{path}, longAgo, connected, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\nTo nas at " + drive + ": 1 folder, needs 200 MiB\n  It has 100 GiB free now.\n",
		"  ~/Documents/old\\x1b[2J\\u202e\n              to " + drive + "/Docs/old\\x1b[2J\\u202e\n              1 file, ",
		"\nNothing was moved.",
		"Approval code: " + fmt.Sprintf("%x", sha256.Sum256(data))[:12] + "\nThe code changes when the file changes.\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing", want)
		}
	}
	for _, unwanted := range []string{"\x1b", "\u202e", "decide", "Music"} {
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("printed %q", unwanted)
		}
	}
	if t.Failed() {
		t.Log("\n" + out.String())
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestApply_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(base, path string)
		volume volumeLookup
		wants  []string
	}{
		"drive":      {func(string, string) {}, missing, []string{"\n  destination nas at " + drive + ": it is not connected"}},
		"files gone": {func(base, _ string) { _ = os.RemoveAll(base + "/home/Documents") }, connected, []string{"\n  ~/Documents/old\\x1b[2J\\n\\u202e: it is not", "\n  ~/Documents/other: it is not"}},
		"name in it": {func(_, path string) { replace(t, path, `"destinations"`, `"\u001b[2J"`) }, connected, []string{"can't be used as a plan"}},
	} {
		t.Run(name, func(t *testing.T) {
			base, path := savedPlan(t, "Documents/old\x1b[2J\n\u202e", "Documents/other")
			tc.change(base, path)
			before := tree(t, base)
			var out strings.Builder
			err := applyPlan(t.Context(), []string{path}, longAgo, tc.volume, &out)
			if err == nil || out.Len() != 0 {
				t.Fatalf("err = %v, printed %q", err, out.String())
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q", err, want)
				}
			}
			if strings.ContainsAny(err.Error(), "\x1b\u202e") || strings.Contains(err.Error(), "pproval code") {
				t.Errorf("err = %q", err)
			}
			if after := tree(t, base); !maps.Equal(before, after) {
				t.Errorf("before %v\nafter  %v", before, after)
			}
		})
	}
	if err := applyPlan(t.Context(), nil, longAgo, connected, &strings.Builder{}); err == nil || err.Error() != "usage: "+usageApply {
		t.Errorf("err = %v", err)
	}
}

func TestApply_Stopped(t *testing.T) {
	_, path := savedPlan(t, "Documents/old")
	ctx, cancel := context.WithCancel(t.Context())
	var out strings.Builder
	err := applyPlan(ctx, []string{path}, func(context.Context, []string) ([]time.Time, error) { cancel(); return nil, nil }, connected, &out)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "was stopped") || out.Len() != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}
