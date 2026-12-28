package apply

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/plan"
)

func TestCheck_WrongCodeWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	before := snapshot(t, w.base)
	code := w.request().File.Code
	for _, wrong := range []string{"", code[:11], code + "0", strings.ToUpper(code) + " ", "000000000000"} {
		if _, err := Run(t.Context(), w.request(), wrong); err == nil || !strings.Contains(err.Error(), "doesn't approve") {
			t.Errorf("%q: %v", wrong, err)
		}
	}
	must(t, os.WriteFile(w.path+"2", append(must1(os.ReadFile(w.path)), '\n'), 0o600))
	w.path += "2"
	if _, err := Run(t.Context(), w.request(), code); err == nil {
		t.Error("the code of the file before it was changed was accepted")
	}
	must(t, os.Remove(w.path))
	delete(before, w.data+"/plans") // its time changed
	after := snapshot(t, w.base)
	delete(after, w.data+"/plans")
	equal(t, "files", before, after)
}

func TestCheck_SourceChangesBeforeItsTurn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	last := w.entries()[1]
	w.on("discarded", func() { // of the first entry
		w.file(last.Source+"/more", 30, 700)
		w.originals = snapshot(t, w.home)
	})
	if last.Kind == plan.Folder {
		must(t, os.Chmod(w.old, 0o755))
		w.originals = snapshot(t, w.home)
	}
	res, err := w.run(t.Context())
	w.fails(err, "its files changed")
	if len(res.Copied) != 1 || len(res.Left) != 1 || res.Left[0].ID != last.ID || exists(last.Destination+"/more") {
		t.Errorf("%+v", res)
	}
	if got := w.states(); got["verified"] != 1 || w.begun() != 1 {
		t.Errorf("the record has %v", got)
	}
}

func TestCheck_ChangesAfterTheFirstCheck(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(w *world)
		want   string
	}{
		"excluded": {func(w *world) { w.config(fmt.Sprintf("exclude = [%q]", w.old+"/sub")) }, "which the config excludes"},
		"data_dir": {func(w *world) {
			data := w.data
			w.data += "2"
			must(w.t, os.Mkdir(w.data, 0o755))
			w.config("")
			w.data = data
		}, "data_dir in the config changed"},
		"config gone":  {func(w *world) { must(w.t, os.Rename(w.base+"/conf/config.toml", w.base+"/conf/x")) }, "load config"},
		"other volume": {func(w *world) { w.volume.UUID = "U-2" }, `with the UUID "U-2"`},
		"not mounted":  {func(w *world) { w.volume.Mounted = false }, "plain folder"},
		"full":         {func(w *world) { w.volume.Free = 1 << 30 }, "enough room"},
		"target taken": {func(w *world) { w.file(w.drive+"/Docs/OLD/x", 1, 1) }, "its target"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, plan.Folder)
			w.progress = func(p Progress) {
				if p.Phase == Started {
					tc.change(w)
				}
			}
			res, err := w.run(t.Context())
			w.fails(err, tc.want)
			if len(res.Left) != 1 || w.begun() != 0 || exists(w.drive+"/.diskmap-staging") {
				t.Errorf("%+v", res)
			}
		})
	}
}

func TestCheck_RootReplacedDuringTheCheck(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	calls, replaced := 0, false
	req := w.request()
	req.LastUsed = func(ctx context.Context, paths []string) ([]time.Time, error) {
		if calls++; calls == 3 { // the first check asks once for each entry
			replaced = true
			must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755))
		}
		return longAgo(ctx, paths)
	}
	res, err := Run(t.Context(), req, req.File.Code)
	w.fails(err, "another folder or drive came to")
	if !replaced || len(res.Copied) != 0 || len(must1(os.ReadDir(w.drive))) != 0 {
		t.Errorf("replaced %t, %+v", replaced, res)
	}
}

// With its drive gone, an earlier copy only seems to be missing.
func TestCheck_DriveGone(t *testing.T) {
	t.Parallel()
	w := newWorld(t, plan.Files)
	w.ends(0, 1)
	must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755))
	w.volume.Mounted = false
	_, err := w.run(t.Context())
	w.fails(err, "plain folder")
	if got := w.states(); got["verified"] != 1 || len(got) != 1 {
		t.Errorf("the record has %v", got)
	}
}

func TestCheck_RefusedSaysWhatIsLeft(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.volume.Free = 1 << 30
	res, err := w.run(t.Context())
	w.fails(err, "enough room")
	if len(res.Left) != 2 {
		t.Errorf("%+v", res)
	}
}

// The check without approval says the same as a run about a finished copy that was changed.
func TestCheck_ChangedBeforeTheStagingFolderWasRemoved(t *testing.T) {
	t.Parallel()
	w, _, target := stopped(t, plan.Files, "removed marker")
	must(t, os.Truncate(target+"/clip", 1))
	w.only(plan.Folder) // for which the other copy is done, whatever became of it
	if res, err := w.check(); err != nil || len(res.Notes) != 0 {
		t.Errorf("%q, %v", res.Notes, err)
	}
	w.only(plan.Files)
	_, err := w.check()
	w.fails(err, "isn't all as it was recorded")
	_, err = w.run(t.Context())
	w.fails(err, "isn't all as it was recorded")
}
