package transfer

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
)

// limitedJob returns a job with a small source, for a destination that has neither exclusive renames nor
// hard links. The test fails if one of them is tried.
func limitedJob(t *testing.T) Job {
	t.Helper()
	j := newJob(t, plan.Folder)
	j.small(t)
	must(t, os.Remove(j.Source+"/dir/hard"))
	j.age(t)
	j.Limits = Limits{NoExclusiveRename: true, NoHardLinks: true}
	replace(t, &rename, func(_ int, name string, _ int, newName string) error {
		t.Errorf("an exclusive rename of %q to %q", name, newName)
		return unix.ENOTSUP
	})
	replace(t, &linkat, func(_ int, name string, _ int, newName string, _ int) error {
		t.Errorf("a hard link from %q to %q", name, newName)
		return unix.ENOTSUP
	})
	return j
}

func TestLimits_CopyPublishDiscard(t *testing.T) {
	j := limitedJob(t)
	before, plain := snapshot(t, j.Source, true), snapshot(t, j.Source, false)
	onStep(t, "opened", "a", func() {
		if !exists(j.entry()+"/marker") || exists(j.entry()+"/marker.new") {
			t.Error("the marker doesn't have its final name before the first file")
		}
	})
	files, err := Copy(t.Context(), j)
	must(t, err)
	checkFiles(t, j, files, len(before))
	equal(t, "staged copy", plain, snapshot(t, j.entry()+"/data", false))
	where, err := Inspect(j)
	must(t, err)
	if len(where) != len(before) || where["dir/b"] != Staged {
		t.Errorf("places %v", where)
	}

	root := snapshot(t, j.Root, true)
	if err := Publish(j); err == nil || !strings.Contains(err.Error(), "no other way yet to put a folder in place") {
		t.Errorf("Publish: %v", err)
	}
	equal(t, "destination after Publish", root, snapshot(t, j.Root, true))
	j.discarded(t)
	equal(t, "original", before, snapshot(t, j.Source, true))
}

// A run is stopped at each step and right before and after each plain rename and flush.
func TestLimits_KilledAtEveryStep(t *testing.T) {
	copied := func(j Job) error {
		_, err := Copy(t.Context(), j)
		return err
	}
	for name, c := range map[string]struct {
		before, run func(Job) error
		steps       int
	}{
		"copy":    {func(Job) error { return nil }, copied, 25},
		"discard": {copied, Discard, 12},
	} {
		t.Run(name, func(t *testing.T) {
			j := limitedJob(t)
			must(t, write(j.Root+"/other", "stays"))
			original := snapshot(t, j.Source, true)
			step, last := 0, 0
			tick := func() {
				if step++; step == last {
					panic("killed")
				}
			}
			replace(t, &hook, func(string, string) { tick() })
			replace(t, &flushOne, func(*os.File, bool) error { tick(); return nil })
			replace(t, &renameOver, func(from int, name string, to int, newName string) error {
				tick()
				err := unix.Renameat(from, name, to, newName)
				tick()
				return err
			})
			for i, killed := 1, true; killed; i++ {
				last = 0
				must(t, c.before(j)) // a fresh copy after the last Discard
				step, last = 0, i
				func() {
					defer func() { killed = recover() != nil }()
					must(t, c.run(j))
				}()
				last = 0
				j.discarded(t)
				if !killed && i <= c.steps {
					t.Errorf("only %d steps", i-1)
				}
			}
			equal(t, "original", original, snapshot(t, j.Source, true))
			if !exists(j.Root + "/other") {
				t.Error("something else in the root is gone")
			}
		})
	}
}

func TestLimits_TornMarker(t *testing.T) {
	j := limitedJob(t)
	replace(t, &flushOne, func(*os.File, bool) error { return nil })
	_, err := Copy(t.Context(), j)
	text, readErr := os.ReadFile(j.entry() + "/marker")
	must(t, err, readErr)
	j.discarded(t)
	_, rest, _ := strings.Cut(string(text), "\nmade ")
	_, rest, _ = strings.Cut(rest, "\n")
	first := strings.TrimSuffix(string(text), rest) // what is written before anything is copied

	stage := func(text string) {
		must(t, os.MkdirAll(j.entry()+"/partial", 0o700), write(j.entry()+"/marker", text))
	}
	refused := func(what string) {
		t.Helper()
		root := snapshot(t, j.Root, true)
		if err := Discard(j); err == nil {
			t.Errorf("%s: Discard didn't refuse", what)
		}
		equal(t, what, root, snapshot(t, j.Root, true))
		must(t, os.RemoveAll(j.entry()))
	}
	for length := range len(first) {
		stage(first[:length])
		if err := Publish(j); err == nil {
			t.Errorf("published with a marker of %d bytes", length)
		}
		j.discarded(t)
	}
	stage(first) // it names another folder than the one that is there now
	refused("complete marker")
	stage(first + "made 1")
	refused("complete marker with a torn line after it")
	stage("mine")
	refused("another file called marker")
	stage(first[:len(first)/2])
	must(t, write(j.entry()+"/partial/a", "mine"))
	refused("torn marker with a file in the copy")

	stage(first[:len(first)/2])
	onStep(t, "removed", "partial", func() { must(t, os.Rename(j.entry()+"/marker", j.Root+"/away"), write(j.entry()+"/marker", "")) })
	if err := Discard(j); err == nil || !exists(j.entry()+"/marker") {
		t.Errorf("Discard with a torn marker that was replaced: %v", err)
	}
}

func TestLimits_NewNameTaken(t *testing.T) {
	folder := func(path string) error { return os.Mkdir(path, 0o700) }
	full := func(path string) error { return errors.Join(folder(path), write(path+"/theirs", "mine")) }
	file := func(path string) error { return write(path, "mine") }
	for name, c := range map[string]struct {
		put  func(string) error
		late bool // only after the check
	}{
		"empty folder before the check": {folder, false},
		"file before the check":         {file, false},
		"full folder after the check":   {full, true},
		"file after the check":          {file, true},
	} {
		for _, newName := range []string{data, partial} {
			t.Run(name+", "+newName, func(t *testing.T) {
				j := limitedJob(t)
				taken := j.entry() + "/" + newName
				var theirs map[string]string
				put := func() {
					must(t, c.put(taken))
					theirs = snapshot(t, taken, true)
				}
				run := func() error { return Discard(j) }
				if newName == data {
					run = func() error { _, err := Copy(t.Context(), j); return err }
				} else {
					_, err := Copy(t.Context(), j)
					must(t, err)
				}
				switch {
				case c.late:
					replace(t, &renameOver, func(from int, name string, to int, newName string) error {
						put()
						return unix.Renameat(from, name, to, newName)
					})
				case newName == data:
					onStep(t, "compared", "", put)
				default:
					j.Discarding = func() error { put(); return nil }
				}
				err := run()
				if err == nil || !c.late && !errors.Is(err, fs.ErrExist) {
					t.Errorf("err = %v", err)
				}
				equal(t, "what took the name", theirs, snapshot(t, taken, true))
				j.Discarding = nil
				if err := Discard(j); err == nil {
					t.Error("Discard removed something that isn't from the move")
				}
				equal(t, "what took the name", theirs, snapshot(t, taken, true))
				must(t, os.RemoveAll(taken))
				replace(t, &renameOver, unix.Renameat)
				j.discarded(t)
			})
		}
	}
}

// A plain rename would put one file over the other.
func TestLimits_CopySwappedForFile(t *testing.T) {
	for name, newName := range map[string]string{partial: data, data: partial} {
		t.Run(name, func(t *testing.T) {
			j := limitedJob(t)
			run := func() error { _, err := Copy(t.Context(), j); return err }
			if name == data {
				must(t, run())
				run = func() error { return Discard(j) }
			}
			swapped := false
			replace(t, &fstatat, func(dir int, path string, st *unix.Stat_t, flags int) error {
				err := unix.Fstatat(dir, path, st, flags)
				if path == newName && errors.Is(err, unix.ENOENT) && !swapped { // the check found the name free
					swapped = true
					must(t, os.Rename(j.entry()+"/"+name, j.Root+"/away"), write(j.entry()+"/"+name, "other"), write(j.entry()+"/"+newName, "mine"))
				}
				return err
			})
			if err := run(); err == nil || !strings.Contains(err.Error(), `"`+name+`" was replaced`) {
				t.Errorf("err = %v", err)
			}
			for path, want := range map[string]string{newName: "mine", name: "other"} {
				if got, err := os.ReadFile(j.entry() + "/" + path); string(got) != want {
					t.Errorf("%s has %q, want %q: %v", path, got, want, err)
				}
			}
			if !swapped {
				t.Error("the new name was never checked")
			}
		})
	}
}

// A copy at the target needs no more renames.
func TestLimits_AlreadyPublished(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	plain := snapshot(t, j.Source, false)
	files, err := Copy(t.Context(), j)
	must(t, err, Publish(j))
	published := snapshot(t, j.Target, true)

	j.Limits = Limits{NoExclusiveRename: true, NoHardLinks: true}
	replace(t, &rename, unsupported)
	must(t, Publish(j))
	where, err := Inspect(j)
	must(t, err)
	for _, f := range files {
		if where[f.Path] != Published {
			t.Errorf("%q is at place %d", f.Path, where[f.Path])
		}
	}
	j.discarded(t)
	equal(t, "target", published, snapshot(t, j.Target, true))
	equal(t, "content of the target", plain, snapshot(t, j.Target, false))
}

// With an exclusive rename the marker is never torn, so one that looks like it is not from Copy.
func TestLimits_ZeroRefusesTornMarker(t *testing.T) {
	j := newJob(t, plan.Folder)
	for text, want := range map[string]string{
		"":                                  "the staging folder has no marker of move MOVE1",
		"diskmap mo":                        "the staging folder has no marker of move MOVE1",
		j.title() + "\n":                    `the marker is damaged at ""`,
		j.title() + "\n755\nfile \"a\"\n":   `"partial" doesn't belong to the move`,
		j.title() + "\n755\nmade 1 2 \".\"": `"partial" doesn't belong to the move`,
	} {
		must(t, os.MkdirAll(j.entry()+"/partial", 0o700), write(j.entry()+"/marker", text))
		root := snapshot(t, j.Root, true)
		if err := Discard(j); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("marker %q: %v", text, err)
		}
		equal(t, "destination", root, snapshot(t, j.Root, true))
	}
}

func TestLimits_CopyRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		kind   plan.Kind
		limits Limits
		want   string
	}{
		"single files":         {plan.Files, Limits{NoExclusiveRename: true}, "no safe way to put single files in place there"},
		"hard links":           {plan.Folder, Limits{NoHardLinks: true}, "the destination has no hard links, and 5 files of this folder are hard links of each other"},
		"hard links and files": {plan.Files, Limits{NoHardLinks: true}, "3 files of this folder"},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJob(t, c.kind)
			j.small(t) // a and dir/hard are the same file
			must(t, os.Link(j.Source+"/z", j.Source+"/z2"), os.Link(j.Source+"/z", j.Source+"/z3"))
			if c.kind == plan.Files {
				must(t, os.Remove(j.Source+"/dir/hard"))
			}
			j.Limits = c.limits
			source, root := snapshot(t, j.Source, true), snapshot(t, j.Root, true)
			if _, err := Copy(t.Context(), j); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v", err)
			}
			equal(t, "original", source, snapshot(t, j.Source, true))
			equal(t, "destination", root, snapshot(t, j.Root, true))
		})
	}
}

// Single files can only be staged there if the destination could do more when they were copied.
func TestLimits_PublishRefusesSingleFiles(t *testing.T) {
	j := newJob(t, plan.Files)
	j.small(t)
	must(t, os.Remove(j.Source+"/dir/hard"))
	_, err := Copy(t.Context(), j)
	must(t, err)
	j.Limits.NoExclusiveRename = true
	root := snapshot(t, j.Root, true)
	if err := Publish(j); !errors.Is(err, errSingleFiles) {
		t.Errorf("err = %v", err)
	}
	equal(t, "destination", root, snapshot(t, j.Root, true))
	j.discarded(t)
}
