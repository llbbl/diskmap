package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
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
		"\nTo nas at " + drive + ": 1 folder, needs 200 MiB\n  It has 100 GiB free now.\n  Removing the originals later would free about ",
		"\nTogether: needs 200 MiB at the destinations, would free about ",
		"  ~/Documents/old\\x1b[2J\\u202e\n              to " + drive + "/Docs/old\\x1b[2J\\u202e\n              1 file, ",
		"\nClones, snapshots and later changes can make that less.\nNothing was moved just now.",
		"Approval code: " + fmt.Sprintf("%x", sha256.Sum256(data))[:12] + "\nThe code changes when the file changes.",
		"\n  diskmap apply '" + path + "' --approve " + fmt.Sprintf("%x", sha256.Sum256(data))[:12] + "\n",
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
	for _, args := range [][]string{nil, {"--approve", "x"}, {"a", "b"}, {"a", "--approve", "x", "b"},
		{"--remove", "x"}, {"a", "--approve", "x", "--remove", "y"}, {"--remove", "", "a", "--approve", ""}} {
		if err := applyPlan(t.Context(), args, longAgo, connected, &strings.Builder{}); err == nil || err.Error() != "usage: "+usageApply {
			t.Errorf("%q: err = %v", args, err)
		}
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

func TestApply_WrongCode(t *testing.T) {
	base, path := savedPlan(t, "Documents/old")
	before := tree(t, base)
	for _, args := range [][]string{{path, "--approve", ""}, {path, "--approve", "123456789012"}, {"--approve=x", path}} {
		var out strings.Builder
		err := applyPlan(t.Context(), args, longAgo, connected, &out)
		if err == nil || err.Error() != "nothing was copied: the code doesn't approve this file as it is now" || out.Len() != 0 {
			t.Errorf("%q: %v, printed %q", args, err, out.String())
		}
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

//go:linkname planLstat github.com/llbbl/diskmap/internal/plan.lstat
var planLstat func(path string, st *unix.Stat_t) error

//go:linkname sameVolume github.com/llbbl/diskmap/internal/transfer.sameVolume
var sameVolume func(a, b uint64) bool

// copyable is like savedPlan, with a drive that can be written to.
func copyable(t *testing.T, folders ...string) (base, path string, volume volumeLookup) {
	t.Helper()
	base = planned(t, folders...)
	real, realVolumes := planLstat, sameVolume
	t.Cleanup(func() { planLstat, sameVolume = real, realVolumes })
	volume = otherVolume(base)
	if err := printPlan(t.Context(), []string{"--save"}, longAgo, volume, io.Discard); err != nil {
		t.Fatal(err)
	}
	return base, list(t, base+"/data/plans")[0], volume
}

// otherVolume makes the drive in base seem to be another volume from now on.
func otherVolume(base string) volumeLookup {
	real := planLstat
	sameVolume = func(uint64, uint64) bool { return false }
	planLstat = func(at string, st *unix.Stat_t) error {
		err := real(at, st)
		if config.Within(base+"/drive", at) {
			st.Dev++
		}
		return err
	}
	return func(root string) (mount.Volume, error) {
		var st unix.Stat_t
		err := planLstat(root, &st)
		return mount.Volume{Mounted: true, UUID: "U-1", Device: uint64(st.Dev), Free: 100 << 30, Total: 200 << 30}, err
	}
}

// interrupted records a copy of an entry that was stopped, and returns its staging folder.
func interrupted(t *testing.T, base, hash string, e plan.Entry) (staging string) {
	t.Helper()
	record, err := moves.Open(base+"/data", os.Getenv("DISKMAP_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := record.Begin(moves.Move{Plan: hash, Entry: e.ID, Source: e.Source, DestinationName: "nas", Root: base + "/drive",
		Destination: e.Destination, VolumeUUID: "U-1", Kind: e.Kind, Files: 1, Bytes: 1})
	staging = base + "/drive/.diskmap-staging/" + id
	if err := errors.Join(err, record.Close(), os.MkdirAll(staging+"/partial", 0o700)); err != nil {
		t.Fatal(err)
	}
	return staging
}

// Nothing here knows if the originals are still there, so no output may say so.
func TestApply_OriginalGone(t *testing.T) {
	base, path, volume := copyable(t, "Documents/old")
	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	try := func(says bool, args ...string) error {
		t.Helper()
		var out strings.Builder
		err := applyPlan(t.Context(), append([]string{path}, args...), longAgo, volume, &out)
		if all := out.String() + fmt.Sprint(err); strings.Contains(all, "still there") || strings.Contains(all, "Nothing was deleted") ||
			strings.Contains(all, "\n"+originalsUntouched+"\n") != says || strings.HasPrefix(all, "Warning: the staged copy of ") != (err != nil) {
			t.Errorf("printed\n%s", all)
		}
		return err
	}
	source, away := file.Entries()[0].Source, base+"/away"
	interrupted(t, base, file.Hash, file.Entries()[0])
	if err := os.Rename(source, away); err != nil {
		t.Fatal(err)
	}
	if try(false) == nil || try(true, "--approve", file.Code) == nil {
		t.Error("the plan still holds without its original")
	}
	if err := errors.Join(os.Rename(away, source), try(true, "--approve", file.Code), os.RemoveAll(source)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(try(true), try(true, "--approve", file.Code)); err != nil {
		t.Errorf("copied before: %v", err)
	}
}

func TestApply_LeftoverOfAnotherPlan(t *testing.T) {
	base, path, volume := copyable(t, "Documents/old")
	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	e := file.Entries()[0]
	e.Source = "/homes/me/x\x1b[2J"
	staging := interrupted(t, base, "other", e)
	if err := os.WriteFile(staging+"/partial/mine", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mine := interrupted(t, base, file.Hash, file.Entries()[0])
	if err := os.WriteFile(mine+"/partial/mine", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = applyPlan(t.Context(), []string{path, "--approve", file.Code}, longAgo, volume, &out)
	if err == nil || !strings.Contains(err.Error(), mine) || !strings.HasPrefix(out.String(), "Warning: an earlier copy of ") {
		t.Errorf("%v, printed\n%s", err, out.String())
	}
	if err := os.Remove(mine + "/partial/mine"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{path}, {path, "--approve", file.Code}, {path, "--approve", file.Code}} {
		var out strings.Builder
		err := applyPlan(t.Context(), args, longAgo, volume, &out)
		if err != nil || strings.Count(out.String(), "Warning: an earlier copy of ") != 1 || !strings.Contains(out.String(), staging) || strings.Contains(out.String(), "\x1b") {
			t.Errorf("%v, printed\n%s", err, out.String())
		}
	}
}

func TestApply_Copies(t *testing.T) {
	const odd = "old\x1b[2J\u202e"
	base, path, volume := copyable(t, "Documents/"+odd, "Documents/other")
	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	try := func(args ...string) (string, error) {
		t.Helper()
		before := tree(t, base+"/home")
		var out strings.Builder
		err := applyPlan(t.Context(), append([]string{path}, args...), longAgo, volume, &out)
		if after := tree(t, base+"/home"); !maps.Equal(before, after) {
			t.Errorf("before %v\nafter  %v", before, after)
		}
		if all := out.String() + fmt.Sprint(err); strings.ContainsAny(all, "\x1b\u202e") {
			t.Errorf("printed %q", all)
		}
		return out.String(), err
	}
	expect := func(out string, err error, failed bool, wants ...string) {
		t.Helper()
		if (err != nil) != failed {
			t.Errorf("err = %v", err)
		}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("%q is missing in\n%s", want, out)
			}
		}
	}

	second := base + "/home/" + strings.TrimPrefix(file.Entries()[1].Source, base+"/home/")
	if err := os.Rename(second, second+"2"); err != nil {
		t.Fatal(err)
	}
	interrupted(t, base, file.Hash, file.Entries()[0])
	printed, err := try()
	expect(printed+fmt.Sprint(err), err, true, "Interrupted. A run finishes these, or cleans up if the originals pass its check:\n", "the plan no longer holds:\n  ~/Documents/")
	printed, err = try("--approve", file.Code)
	expect(printed+fmt.Sprint(err), err, true, "Nothing was copied.\nNot copied:\n  ~/Documents/", "\n"+originalsUntouched+"\nthe plan no longer holds:\n  ~/Documents/")
	if err := os.Rename(second+"2", second); err != nil {
		t.Fatal(err)
	}
	printed, err = try("--approve", file.Code)
	expect(printed, err, false,
		"Copying ~/Documents/old\\x1b[2J\\u202e, 200 MiB\n  to "+base+"/drive/Docs/old\\x1b[2J\\u202e\n  Copied and checked 200 MiB in ",
		"\nCopied and checked 2 folders with 400 MiB.\n"+originalsUntouched+"\n")
	if st, err := os.Stat(base + "/drive/Docs/other/x"); err != nil || st.Size() != 200<<20 {
		t.Errorf("%v, %v", st, err)
	}

	printed, err = try()
	expect(printed, err, false, "Everything in this plan was copied before.\n"+originalsUntouched+"\n\nRecorded as copied. A removal deletes the originals that still match their copy:\n     200 MiB  ~/Documents/")
	printed, err = try("--approve", file.Code)
	expect(printed, err, false, "Copied before with this file:\n     200 MiB  ~/Documents/", "\nEverything in this plan was copied before.\n"+originalsUntouched)

	if err := os.RemoveAll(base + "/drive/Docs/other"); err != nil {
		t.Fatal(err)
	}
	var stopped strings.Builder
	ctx, cancel := context.WithCancel(t.Context())
	err = applyPlan(ctx, []string{"--approve", file.Code, path}, func(ctx context.Context, paths []string) ([]time.Time, error) {
		cancel()
		return longAgo(ctx, paths)
	}, volume, &stopped)
	if !errors.Is(err, context.Canceled) || !strings.Contains(stopped.String(), "Copied before with this file:\n     200 MiB  ~/Documents/old") ||
		!strings.Contains(stopped.String(), "Nothing was copied.\nNot copied:\n  ~/Documents/other\n"+originalsUntouched) {
		t.Errorf("err = %v, printed\n%s", err, stopped.String())
	}
}

func TestCopying_LiveLine(t *testing.T) {
	e := plan.Entry{Source: "/homes/me/a", Destination: "/drive/a", Kind: plan.Folder, Logical: 4 << 20}
	for _, live := range []bool{false, true} {
		var out strings.Builder
		c := copying{out: &out, home: "/homes/me", live: live}
		for _, p := range []apply.Progress{{Phase: apply.Started}, {Phase: apply.Copying, Bytes: 1 << 20}, {Phase: apply.Copying, Bytes: 2 << 20}, {Phase: apply.Copied}} {
			p.Entry = e
			c.progress(p)
		}
		want := "Copying ~/a, 4.0 MiB\n  to /drive/a\n"
		if live {
			want = "\r\x1b[K" + want // whatever the entry before left
		}
		if live {
			want += "\r\x1b[K  1.0 MiB of 4.0 MiB copied\r\x1b[K" // the second one comes too soon
		}
		if want += "  Copied and checked 4.0 MiB in 0s\n"; out.String() != want {
			t.Errorf("printed %q, want %q", out.String(), want)
		}
	}
}

func TestApply_RefusedWithoutLastUse(t *testing.T) {
	base, path := savedPlan(t, "Documents/old")
	before := tree(t, base)
	volume := func(string) (mount.Volume, error) {
		t.Error("looked up a drive")
		return mount.Volume{}, os.ErrNotExist
	}
	for _, args := range [][]string{{path}, {path, "--approve", "x"}, {path, "--remove", "x"}, {base + "/no-such-plan.json"}} {
		var out strings.Builder
		err := applyPlan(t.Context(), args, nil, volume, &out)
		if err == nil || !strings.HasPrefix(err.Error(), "apply is not available on this system, because it has no last-use dates") || out.Len() != 0 {
			t.Errorf("%q: err = %v, printed %q", args, err, out.String())
		}
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}
