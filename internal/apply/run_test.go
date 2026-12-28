package apply

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

func TestRun_CopiesOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	last := map[string]Progress{}
	w.progress = func(p Progress) { last[fmt.Sprint(p.Entry.Kind, " ", p.Phase)] = p }
	if res, err := w.check(); err != nil || len(res.Plan.Entries) != 2 || len(res.Before)+len(res.Interrupted)+len(res.Notes) != 0 {
		t.Fatalf("check before: %+v, %v", res, err)
	}
	w.ends(0, 2)
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		for _, phase := range []Phase{Copying, Reading} {
			// Links have no contents to read.
			if p := last[fmt.Sprint(kind, " ", phase)]; p.Bytes < big || p.Bytes > p.Entry.Logical || p.Bytes < p.Entry.Logical-20 {
				t.Errorf("%s, phase %d: %d of %d bytes", kind, phase, p.Bytes, p.Entry.Logical)
			}
		}
	}
	list, err := moves.Read(w.data, w.base+"/conf/config.toml")
	must(t, err)
	for _, m := range list.Moves {
		if want := fmt.Sprintf("%x", sha256.Sum256(must1(os.ReadFile(w.path)))); m.Plan != want || m.VolumeUUID != "U-1" {
			t.Errorf("recorded %+v, want plan %s", m, want)
		}
	}
	if res, err := w.check(); err != nil || res.Plan != nil || len(res.Before) != 2 {
		t.Errorf("check after: %+v, %v", res, err)
	}
	archive := snapshot(t, w.drive)
	w.ends(2, 0)
	equal(t, "copies", archive, snapshot(t, w.drive))
}

func TestRun_Stopped(t *testing.T) {
	t.Parallel()
	stopped := func(t *testing.T, w *world, step string, copied int) {
		t.Helper()
		before := w.states()
		started := 0
		w.progress = func(p Progress) {
			if p.Phase == Started {
				started++
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		w.on(step, cancel)
		res, err := w.run(ctx)
		if !errors.Is(err, context.Canceled) || len(res.Copied) != copied || len(res.Copied)+len(res.Left) != len(w.kinds) {
			t.Fatalf("%q: %+v, %v", step, res, err)
		}
		if started != 1 {
			t.Errorf("%q: %d entries were started", step, started)
		}
		if got := w.states(); got["copying"] != 0 || got["verified"] != before["verified"]+copied {
			t.Errorf("after %q, the record has %v", step, got)
		}
		if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*"); len(left) != 0 {
			t.Errorf("after %q, staging has %q", step, left)
		}
	}
	t.Run("before publish", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, plan.Folder)
		for _, step := range []string{"rechecked", "read film", "reread film", "copied"} {
			stopped(t, w, step, 0)
		}
		w.ends(0, 1)
	})
	for _, step := range []string{"verified", "publish"} { // the entry is published to the end
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			if step == "publish" {
				step = map[plan.Kind]string{plan.Folder: "publish old", plan.Files: "publish clip"}[w.entries()[0].Kind]
			}
			stopped(t, w, step, 1)
			w.ends(1, 1)
		})
	}
}

func TestRun_SourceChangesAfterTheCheck(t *testing.T) {
	t.Parallel()
	for step, want := range map[string]string{
		"begun":   "isn't what was approved",
		"listed ": "changed or replaced during the copy",
	} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, plan.Folder)
			w.on(step, func() {
				w.file(w.old+"/sub/small", 30, 700)
				w.originals = snapshot(t, w.home)
			})
			res, err := w.run(t.Context())
			w.fails(err, want)
			if len(res.Copied) != 0 || len(res.Left) != 1 || exists(w.drive+"/Docs") {
				t.Errorf("%+v", res)
			}
			if got := w.states(); got["failed"] != 1 || len(got) != 1 {
				t.Errorf("the record has %v", got)
			}
			_, err = w.run(t.Context())
			w.fails(err, "its files changed")
		})
	}
}

func TestRun_TargetTaken(t *testing.T) {
	t.Parallel()
	t.Run("folder", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, plan.Folder)
		foreign := w.drive + "/Docs/old/film"
		w.on("verified", func() { w.file(foreign, 3, 5) })
		_, err := w.run(t.Context())
		w.fails(err, "exist")
		if got := w.states(); got["failed"] != 1 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
		_, err = w.run(t.Context())
		w.fails(err, "something is already at its target")
		if st, err := os.Lstat(foreign); err != nil || st.Size() != 3 {
			t.Errorf("%v, %v", st, err)
		}
		must(t, os.RemoveAll(w.drive+"/Docs/old"))
		w.ends(0, 1)
	})
	t.Run("after a crash, for another plan", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.crashes("verified")
		taken := w.drive + "/Videos/notes"
		if got := must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/film")); len(got) == 1 {
			taken = w.drive + "/Docs/old/film"
		}
		w.file(taken, 3, 5)
		w.other()
		_, err := w.run(t.Context())
		w.fails(err, "it is not in a plan made now: something is already at its target")
		if got := w.states(); got["verified"] != 1 || len(got) != 1 {
			t.Errorf("the record has %v", got)
		}
	})
	t.Run("empty folder after a crash", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, plan.Folder)
		w.crashes("verified")
		must(t, os.MkdirAll(w.drive+"/Docs/old", 0o755))
		w.keeps("It was fully checked", "something is already at its target")
		must(t, os.Remove(w.drive+"/Docs/old"))
		w.ends(0, 1)
		w.ends(1, 0)
	})
	t.Run("one of several files", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, plan.Files)
		foreign := w.drive + "/Videos/notes"
		w.on("published clip", func() { w.file(foreign, 3, 5) })
		_, err := w.run(t.Context())
		w.fails(err, "exist", ".diskmap-staging")
		_, err = w.run(t.Context())
		w.fails(err, `something else is at the target as "notes"`, "Nothing was changed", ".diskmap-staging")
		if st, err := os.Lstat(foreign); err != nil || st.Size() != 3 {
			t.Errorf("%v, %v", st, err)
		}
		must(t, os.Remove(foreign))
		w.ends(1, 0) // it goes on with the part that is staged
	})
}

func TestRun_RecordFails(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"rechecked", "copied"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, plan.Folder)
			record := w.base + "/conf/moves.db"
			staged := 0
			w.on(step, func() { must(t, os.Rename(record, record+"2")) })
			res, err := w.run(t.Context())
			w.fails(err, "moves.db")
			if len(res.Copied) != 0 || exists(w.drive+"/Docs") || exists(w.drive+"/Videos") {
				t.Errorf("%+v", res)
			}
			if step == "copied" {
				staged = 1
				w.fails(err, "until the next run")
			}
			if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*"); len(left) != staged {
				t.Errorf("staging has %q, want %d", left, staged)
			}
			must(t, os.Rename(record+"2", record))
			w.ends(0, 1)
		})
	}
}

func TestRun_TwoAtOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, plan.Files)
	w.on("copied", func() {
		req := w.request()
		if _, err := Run(t.Context(), req, req.File.Code); err == nil || !strings.Contains(err.Error(), "another run") {
			t.Errorf("the second run: %v", err)
		}
	})
	w.ends(0, 1)
}

// What could not be flushed only looks complete, so it doesn't count until Publish passed. Not parallel, because it replaces transferFlush.
func TestRun_PublishFails(t *testing.T) {
	for kind, last := range map[plan.Kind]string{plan.Folder: "published old", plan.Files: "published notes again"} {
		for _, crashes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, crash %t", kind, crashes), func(t *testing.T) {
				w := newWorld(t, kind)
				broken := true
				replace(t, &transferFlush, func(*os.File, bool) error {
					if broken && slices.Contains(w.steps, last) {
						return errors.New("broken drive")
					}
					return nil
				})
				if crashes {
					w.crashes("not published")
				}
				for range 2 { // the second time, or after a crash the first, it is during clean-up
					res, err := w.run(t.Context())
					w.fails(err, "broken drive", ".diskmap-staging")
					if len(res.Before)+len(res.Copied) != 0 {
						t.Errorf("%+v", res)
					}
					if left, _ := filepath.Glob(w.drive + "/.diskmap-staging/*/marker"); len(left) != 1 || w.states()["verified"] != 1 {
						t.Errorf("staging has %q, the record %v", left, w.states())
					}
				}
				broken = false
				w.ends(1, 0)
			})
		}
	}
}

// When Publish fails halfway in the run itself, what was published can be gone already.
func TestRun_PublishFailsAfterAPart(t *testing.T) {
	t.Parallel()
	w := newWorld(t, plan.Files)
	target := w.drive + "/Videos"
	w.on("published clip", func() {
		swap(t, target+"/clip")
		must(t, os.Remove(target+"/.DS_Store"))
		w.file(target+"/notes", 3, 5)
	})
	_, err := w.run(t.Context())
	w.fails(err, "exist", "The next run looks at it again, and finishes it if it can. Until then, keep both", w.drive+"/.diskmap-staging", target)
	if left := must1(filepath.Glob(w.drive + "/.diskmap-staging/*/data/notes*")); len(left) != 2 || w.states()["verified"] != 1 {
		t.Errorf("staging has %q, the record %v", left, w.states())
	}
}
