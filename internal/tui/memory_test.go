package tui

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

// limiter returns a function that sets the memory limit in the config of a test.
func limiter(t *testing.T) func(size string) {
	t.Helper()
	conf := os.Getenv("DISKMAP_CONFIG")
	body, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	return func(size string) {
		t.Helper()
		if err := os.WriteFile(conf, append(slices.Clip(body), "\n[memory]\nlimit = '"+size+"'\n"...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemory_TheLimitReachesEachRun(t *testing.T) {
	a, _ := setupApply(t, "a.json")
	res, volume := everything(os.Getenv("HOME"))
	a.volume = volume
	limiter(t)("1 GiB")
	var got []string
	saw := func(run string, req apply.Request) {
		if got = append(got, run); req.MemoryLimit != config.Size(1<<30) {
			t.Errorf("%s has the limit %d", run, req.MemoryLimit)
		}
	}
	a.checker = func(_ context.Context, req apply.Request) (apply.Checked, error) { saw("check", req); return res, nil }
	a.copier = func(_ context.Context, req apply.Request, _ string) (apply.Result, error) {
		saw("copy", req)
		return apply.Result{}, nil
	}
	a.remover = func(_ context.Context, req apply.Request, _ string) (apply.Removal, error) {
		saw("removal", req)
		return apply.Removal{}, nil
	}
	a.returner = func(_ context.Context, req apply.Request, _, _ string) (apply.Back, error) {
		saw("copy back", req)
		return apply.Back{}, nil
	}
	a.press("enter", "c", "y", "esc", "D", "y", "esc", "M", "y")
	a.moved = &moved{home: os.Getenv("HOME")}
	a.settle(a.startBack(apply.Back{}))
	want := []string{"check", "copy", "check", "removal", "check", "copy", "check", "check", "copy back"} // move mode stops at its own check
	if !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
}

func TestMemory_ACopyBackIsRefused(t *testing.T) {
	a := setupMoved(t)
	m, limit := a.moveAway("old"), limiter(t)
	const refusal = "2 files at once are too many for memory.limit in the config: 1 B allows 0 files."
	limit("1 GiB")
	a.press("3", "m", "enter")
	limit("1 B")
	a.press("y")
	a.shows(refusal, "This run copied nothing back.")
	a.press("esc", "enter")
	a.shows(refusal, "Raise memory.limit in the config and check again.")
	a.neverRuns()
	a.press("y")
	a.gone(m.Source)
}

// interruptFirst leaves the staging folder of a copy of the first entry of the only plan, and returns the names of its entries.
func interruptFirst(t *testing.T, dataDir, target string) (names []string) {
	t.Helper()
	paths, err := filepath.Glob(dataDir + "/plans/*.json")
	if err != nil || len(paths) != 1 {
		t.Fatalf("plans %q, %v", paths, err)
	}
	file, err := moves.Read(t.Context(), paths[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range file.Entries() {
		names = append(names, filepath.Base(e.Source))
	}
	e := file.Entries()[0]
	r, err := record.Open(dataDir, os.Getenv("DISKMAP_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.Begin(record.Move{Plan: file.Hash, Entry: e.ID, Source: e.Source, DestinationName: e.DestinationName, Root: target,
		Destination: e.Destination, VolumeUUID: "U-1", Kind: e.Kind, Files: e.Files, Bytes: e.Logical})
	if err := errors.Join(err, r.Close(), os.MkdirAll(target+"/.diskmap-staging/"+id+"/partial", 0o700)); err != nil {
		t.Fatal(err)
	}
	return names
}

// One entry was interrupted, and the other one is new and too large.
func TestMemory_FinishesOnlyWhatHasBegun(t *testing.T) {
	a, dataDir, target := setupReal(t, "old", "tapes")
	docs, limit := os.Getenv("HOME")+"/Documents", limiter(t)
	names := interruptFirst(t, dataDir, target)
	before := snapshot(t, docs)
	limit("1 B")
	a.press("a", "enter")
	const refusal = ": 2 files at once are too many for memory.limit in the config: 1 B allows 0 files"
	a.shows("Interrupted. A run finishes these", "Under the memory limit, a run finishes only what was interrupted. What is too large for the limit isn't copied",
		"~/Documents/"+names[1]+refusal, "Press c to finish only what was interrupted.", "c finish")
	a.hides("~/Documents/" + names[0] + refusal)
	a.press("M")
	a.shows("Move mode: there is nothing here that y could move.")
	a.press("y")
	if a.run != nil {
		t.Fatal("y started a move")
	}
	a.press("M", "c")
	a.shows("Press y to finish only what was interrupted. What is too large for the memory limit isn't copied, nor is anything else that is new.", "y finish  esc back")
	limit("1 GiB") // the page said that the other entry isn't copied
	a.press("y")
	a.shows("Copied and checked 1 folder with 101 MiB.", "Not copied:\n  ~/Documents/"+names[1], apply.Untouched, "~/Documents/"+names[1]+refusal)
	wantCopy(t, target+"/diskmap-test/"+names[0], 101<<20)
	gone(t, target+"/diskmap-test/"+names[1])
	if after := snapshot(t, docs); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

// A copy that has begun is finished, but its removal is new.
func TestMemory_AMoveThatCantRemove(t *testing.T) {
	a, dataDir, target := setupReal(t, "old")
	docs := os.Getenv("HOME") + "/Documents"
	interruptFirst(t, dataDir, target)
	before := snapshot(t, docs)
	const stays, reason = "But the originals of these stay, because of the memory limit:", "2 files at once are too many for memory.limit in the config: 1 B allows 0 files. Raise memory.limit in the config"
	limit := limiter(t)
	limit("1 GiB")
	a.press("a", "M", "enter")
	a.shows(willMove)
	a.hides(stays)
	limit("1 B")
	a.press("r")
	a.shows(willMove, stays, "~/Documents/old", "A removal leaves this entry as it is: "+reason+".")
	a.press("y")
	a.shows("Copied and checked 1 folder", "Not finished:\n", "/old\" stay: "+reason, "This run removed no file.", "Problem: the removal isn't finished for 1 folder")
	wantCopy(t, target+"/diskmap-test/old", 101<<20)
	wantStates(t, dataDir, map[string]record.State{"old": record.Verified})
	if after := snapshot(t, docs); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}
