package apply

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// None of these tests is parallel, because they replace transferRename.

var noRename = transfer.Limits{NoExclusiveRename: true}

const unknownFolder = "nothing shows that diskmap made it"

// newShare is newWorld with a share in place of the drive. Only a test of it shows its limits, not the volume itself.
func newShare(t *testing.T, limits transfer.Limits, kinds ...plan.Kind) *world {
	t.Helper()
	w := newWorld(t, kinds...)
	w.volume.Local, w.limits = false, limits
	if limits.NoExclusiveRename {
		replace(t, &transferRename, func(_ int, name string, _ int, newName string) error {
			t.Errorf("an exclusive rename of %q to %q", name, newName)
			return unix.ENOTSUP
		})
	}
	return w
}

// resumes ends the plan without copying its folder again.
func (w *world) resumes() {
	w.t.Helper()
	begun := w.begun()
	w.ends(1, 0)
	if w.begun() != begun {
		w.t.Error("it was copied again")
	}
}

func TestShare_CopiesFolder(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	if res, err := w.check(); err != nil || len(res.Plan.Entries) != 1 || w.tests != 0 {
		t.Fatalf("check: %+v, %v, %d tests", res, err, w.tests)
	}
	res, err := w.run(t.Context())
	must(t, err)
	w.complete()
	if len(res.Copied) != 1 || w.tests != 1 || len(res.Notes) != 0 {
		t.Errorf("%+v, %d tests", res, w.tests)
	}
	want := fmt.Sprintf("The destination %q has limits. It can't rename without the risk of replacing something, so diskmap makes an empty folder "+
		"at the target and puts the copy of a folder in its place. Single files are not copied there.", w.drive)
	lines, err := res.Lines(t.Context(), w.home, nil)
	must(t, err)
	if len(res.Limited) != 1 || !slices.Contains(lines, Line{Text: want}) {
		t.Errorf("%q\n%+v", res.Limited, lines)
	}
	if !slices.Contains(w.steps, "held old") {
		t.Errorf("no empty folder was made: %q", w.steps)
	}
	w.resumes()
	if w.tests != 1 {
		t.Error("the share was tested although nothing was left to do")
	}
}

func TestShare_WithoutLimitsIsTestedOnce(t *testing.T) {
	w := newShare(t, transfer.Limits{})
	res, err := w.run(t.Context())
	must(t, err)
	w.complete()
	if len(res.Copied) != 2 || len(res.Limited) != 0 || w.tests != 1 {
		t.Errorf("%+v, %d tests", res, w.tests)
	}
	if slices.Contains(w.steps, "held old") {
		t.Error("an empty folder was made")
	}
}

func TestShare_StoppedAtEachStep(t *testing.T) {
	for step, want := range map[string]struct {
		before  int  // entries that the check finds copied
		planned bool // it still has the entry in the plan
		again   bool // it is copied again
	}{
		"copied":        {0, true, true},
		"verified":      {0, true, false},
		"publish old":   {0, true, false},
		"held old":      {0, false, false},
		"published old": {1, false, false},
	} {
		t.Run(step, func(t *testing.T) {
			w := newShare(t, noRename, plan.Folder)
			w.crashes(step)
			for _, says := range []bool{false, true} { // whether the volume itself says what it can't do
				w.volume.NoRenameExcl = says
				res, err := w.check()
				if err != nil || len(res.Before) != want.before || len(res.Interrupted) != 1-want.before || (res.Plan != nil) != want.planned || len(res.Notes) != 0 {
					t.Errorf("check: %+v, %v", res, err)
				}
			}
			if want.again {
				w.ends(0, 1)
			} else {
				w.resumes()
			}
		})
	}
}

// A stop between the empty folder and its line in the marker leaves a folder that could be anyone's.
func TestShare_UnknownFolderStays(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("holding old")
	target := w.drive + "/Docs/old"
	for _, says := range []bool{false, true} {
		w.volume.NoRenameExcl = says
		notes := w.refused("something is already at its target")
		if len(notes) != 1 || !strings.Contains(notes[0], unknownFolder) || !strings.Contains(notes[0], fmt.Sprintf("%q", target)) {
			t.Errorf("notes %q", notes)
		}
	}
	must(t, os.Remove(target)) // it is still there, and empty
	w.resumes()
}

func TestShare_FolderInUseStays(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("held old")
	theirs := w.drive + "/Docs/old/mine"
	w.file(theirs, 3, 5)
	w.refused("something is already at its target")
	must(t, os.Remove(theirs))
	w.resumes()
}

func TestShare_PublishRefused(t *testing.T) {
	start := func(t *testing.T) *world {
		w := newShare(t, noRename, plan.Folder)
		w.on("verified", func() { must(t, os.MkdirAll(w.drive+"/Docs/old", 0o755)) })
		res, err := w.run(t.Context())
		w.fails(err, unknownFolder, "The checked copy stays in", "the next run goes on with it")
		if len(res.Copied)+len(res.Before) != 0 || len(res.Left) != 1 || w.states()["verified"] != 1 {
			t.Errorf("%+v, the record has %v", res, w.states())
		}
		w.refused("something is already at its target")
		must(t, os.Remove(w.drive+"/Docs/old"))
		return w
	}
	t.Run("goes on", func(t *testing.T) { start(t).resumes() })
	t.Run("source changed", func(t *testing.T) {
		w := start(t)
		w.file(w.old+"/sub/small", 30, 700)
		w.originals = snapshot(t, w.home)
		w.refused("its files changed")
	})
	t.Run("content of the source changed", func(t *testing.T) {
		w := start(t)
		rewrite(t, w.old+"/sub/small")
		w.originals = snapshot(t, w.home)
		w.refused("has other content than the copy that was checked")
	})
	t.Run("copy changed", func(t *testing.T) {
		w := start(t)
		rewrite(t, must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/sub/small"))[0])
		_, err := w.run(t.Context())
		w.fails(err, "in the staging folder has other content than what was copied")
		if exists(w.drive + "/Docs/old") {
			t.Error("it was published")
		}
	})
}

func TestShare_StagedCopyChanged(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("held old")
	rewrite(t, must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/sub/small"))[0])
	w.refused("in the staging folder has other content than what was copied")
}

// The copy of another plan is finished too, as after its rename. Then its target is taken for this one.
func TestShare_OtherPlanFinishes(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("held old")
	w.other()
	_, err := w.check()
	w.fails(err, "something is already at its target")
	_, err = w.run(t.Context())
	w.fails(err, "something is already at its target")
	w.complete()
}

// The marker is written under its own name there, so a stop can leave a part of it.
func TestShare_MarkerCutOff(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("listed ")
	id := must1(moves.Read(w.data, w.base+"/conf/config.toml")).Moves[0].ID
	staging := w.drive + "/.diskmap-staging/" + id
	must(t, os.MkdirAll(staging+"/partial", 0o700), os.WriteFile(staging+"/marker", []byte("diskmap move "+id+" fol"), 0o600))
	if res, err := w.check(); err != nil || len(res.Interrupted) != 1 || res.Plan == nil {
		t.Errorf("check: %+v, %v", res, err)
	}
	w.ends(0, 1)
}

func TestShare_CannotTakeEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		kind   plan.Kind
		limits transfer.Limits
		want   string
	}{
		"single files": {plan.Files, noRename, "so there is no safe way to put single files in place there"},
		"hard links":   {plan.Folder, transfer.Limits{NoHardLinks: true}, "the destination has no hard links, and some files of this folder are hard links of each other"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newShare(t, tc.limits, tc.kind)
			if _, err := w.check(); err != nil {
				t.Errorf("the check can't know it: %v", err)
			}
			drive := snapshot(t, w.drive)
			res, err := w.run(t.Context())
			w.fails(err, tc.want, "Make a new plan without that")
			if len(res.Left) != 1 || len(res.Limited) != 1 || w.tests != 1 || len(w.states()) != 0 {
				t.Errorf("%+v, %d tests, the record has %v", res, w.tests, w.states())
			}
			equal(t, "the share", drive, snapshot(t, w.drive))

			w.volume.NoRenameExcl, w.volume.NoHardLinks = tc.limits.NoExclusiveRename, tc.limits.NoHardLinks
			w.refused(tc.want, "Make a new plan without that")
			if w.tests != 1 {
				t.Error("the share was tested although the check refused the plan")
			}
		})
	}
}

func TestShare_TestFails(t *testing.T) {
	broken := errors.New("renaming a folder over a file must fail, but worked")
	t.Run("before the first copy", func(t *testing.T) {
		w := newShare(t, noRename, plan.Folder)
		w.broken = broken
		drive := snapshot(t, w.drive)
		res, err := w.run(t.Context())
		w.fails(err, broken.Error())
		if len(res.Left) != 1 || len(res.Limited) != 0 || len(w.states()) != 0 {
			t.Errorf("%+v, the record has %v", res, w.states())
		}
		equal(t, "the share", drive, snapshot(t, w.drive))
	})
	t.Run("with an earlier copy", func(t *testing.T) {
		w := newShare(t, noRename, plan.Folder)
		w.crashes("copied")
		drive, tests := snapshot(t, w.drive), w.tests
		w.config(fmt.Sprintf("[protect]\npaths = [%q]", w.drive+"/.diskmap-staging"))
		_, err := w.run(t.Context())
		w.fails(err, "the config protects")
		if w.tests != tests {
			t.Error("the test wrote into a protected folder")
		}
		w.config("")
		w.broken = broken
		_, err = w.run(t.Context())
		w.fails(err, "an earlier copy of", broken.Error())
		equal(t, "the share", drive, snapshot(t, w.drive))
		w.broken = nil
		w.ends(0, 1)
	})
}

// A copy that is given up says what it leaves at the target.
func TestShare_GivenUp(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	target := w.drive + "/Docs/old"
	ctx, cancel := context.WithCancel(t.Context())
	w.on("copied", func() {
		must(t, os.MkdirAll(target, 0o755))
		cancel()
	})
	res, err := w.run(ctx)
	if !errors.Is(err, context.Canceled) || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], unknownFolder) || !exists(target) {
		t.Errorf("%q, %v", res.Notes, err)
	}
	if left := must1(filepath.Glob(w.drive + "/.diskmap-staging/*")); len(left) != 0 || w.states()["failed"] != 1 {
		t.Errorf("staging has %q, the record %v", left, w.states())
	}
}

func TestShare_RemovesOriginals(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("held old")
	res, err := w.remove(t.Context())
	w.fails(err, "their copy was interrupted")
	if len(res.Left) != 1 || res.Left[0].Begun || len(res.Gone) != 0 {
		t.Errorf("with a staging folder: %+v", res)
	}
	w.untouched()

	w.resumes()
	archive := snapshot(t, w.drive)
	if res, err = w.remove(t.Context()); err != nil || len(res.Gone) != 1 || exists(w.old) {
		t.Errorf("%+v, %v", res, err)
	}
	equal(t, "the copy", archive, snapshot(t, w.drive))
	w.has(map[string]int{"done": 1})
}

// Single files after a folder must stop the run before hours of copying, not after them.
func TestShare_RefusesBeforeTheFirstCopy(t *testing.T) {
	w := newShare(t, noRename)
	var doc map[string]json.RawMessage
	var entries []json.RawMessage
	must(t, json.Unmarshal(must1(os.ReadFile(w.path)), &doc), json.Unmarshal(doc["entries"], &entries))
	if bytes.Contains(entries[0], []byte(w.videos+`"`)) {
		slices.Reverse(entries)
	}
	doc["entries"] = must1(json.Marshal(entries))
	must(t, os.WriteFile(w.path, must1(json.Marshal(doc)), 0o600))
	if got := w.entries(); len(got) != 2 || got[0].Kind != plan.Folder {
		t.Fatalf("entries %+v", got)
	}
	drive := snapshot(t, w.drive)
	res, err := w.run(t.Context())
	w.fails(err, "~/Videos", "no safe way to put single files in place there", "Make a new plan without that")
	if len(res.Copied) != 0 || len(res.Left) != 2 || len(w.states()) != 0 || w.tests != 1 {
		t.Errorf("%+v, %d tests, the record has %v", res, w.tests, w.states())
	}
	equal(t, "the share", drive, snapshot(t, w.drive))
}

// The marker shows whose the folder at the target was, so another one there is refused, also with the same number.
func TestShare_OtherEmptyFolderStays(t *testing.T) {
	const changed = "something is already at its target"
	for name, tc := range map[string]struct {
		change func(t *testing.T, target, marker string)
		undo   func(t *testing.T, target string)
	}{
		"other number": {func(t *testing.T, target, _ string) {
			must(t, os.Rename(target, target+" away"), os.Mkdir(target, 0o755))
		}, func(t *testing.T, target string) { must(t, os.Remove(target), os.Rename(target+" away", target)) }},
		"same number, made at another time": {func(t *testing.T, target, marker string) {
			text := string(must1(os.ReadFile(marker)))
			start := strings.LastIndex(text, "holder ")
			var number uint64
			var born int64
			must1(fmt.Sscanf(text[start:], "holder %d %d\n", &number, &born))
			var st unix.Stat_t
			if must(t, unix.Lstat(target, &st)); st.Ino != number {
				t.Fatalf("the marker has the number %d, not %d", number, st.Ino)
			}
			must(t, os.WriteFile(marker, fmt.Appendf(nil, "%sholder %d %d\n", text[:start], number, born-1), 0o600))
		}, func(t *testing.T, target string) { must(t, os.Remove(target)) }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newShare(t, noRename, plan.Folder)
			w.crashes("held old")
			target := w.drive + "/Docs/old"
			tc.change(t, target, must1(filepath.Glob(w.drive + "/.diskmap-staging/*/marker"))[0])
			if notes := w.refused(changed); len(notes) != 1 || !strings.Contains(notes[0], unknownFolder) {
				t.Errorf("notes %q", notes)
			}
			tc.undo(t, target)
			w.resumes()
		})
	}
}

func TestShare_ExclusiveRenameIsBack(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("held old")
	w.limits = transfer.Limits{}
	drive := snapshot(t, w.drive)
	res, err := w.run(t.Context())
	w.fails(err, "something is already at its target")
	if len(res.Notes) != 1 || strings.Contains(res.Notes[0], unknownFolder) || !strings.Contains(res.Notes[0], "an empty folder that diskmap made for this copy") {
		t.Errorf("notes %q", res.Notes)
	}
	equal(t, "the share", drive, snapshot(t, w.drive))
}

// What was put in place can be gone again before the run looks at it for the last time.
func TestShare_ResumedCopyGone(t *testing.T) {
	w := newShare(t, noRename, plan.Folder)
	w.crashes("verified")
	w.on("removed marker", func() { must(t, os.Chmod(w.drive+"/Docs/old", 0o755), os.Rename(w.drive+"/Docs/old", w.drive+"/away")) })
	res, err := w.run(t.Context())
	w.fails(err, "an earlier copy of", "isn't all as it was recorded")
	if len(res.Before)+len(res.Copied) != 0 || len(res.Left) != 1 {
		t.Errorf("%+v", res)
	}
}

// A local drive is not tested, so apply doesn't take it for limited, whatever it says.
func TestShare_NotALocalDrive(t *testing.T) {
	w := newWorld(t)
	w.volume.NoRenameExcl, w.volume.NoHardLinks = true, true
	if _, err := w.check(); err != nil {
		t.Errorf("check: %v", err)
	}
	res, err := w.run(t.Context())
	must(t, err)
	w.complete()
	if len(res.Copied) != 2 || len(res.Limited) != 0 || w.tests != 0 || slices.Contains(w.steps, "held old") {
		t.Errorf("%+v, %d tests", res, w.tests)
	}
}
