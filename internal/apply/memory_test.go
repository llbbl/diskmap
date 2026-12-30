package apply

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

const (
	allowsNone = " for memory.limit in the config: 1 B allows 0 files"
	leaves     = "A removal leaves this entry as it is: "
)

// room is the smallest limit for an entry with that many files.
func room(files int64) config.Size { return config.Size(memoryBase + files*memoryPerFile) }

// recorded has the bytes of both files of the record.
func (w *world) recorded() string {
	w.t.Helper()
	return string(must1(os.ReadFile(w.data+"/moves.db"))) + string(must1(os.ReadFile(w.base+"/conf/moves.db")))
}

func (w *world) staging() []string {
	w.t.Helper()
	return must1(filepath.Glob(w.drive + "/.diskmap-staging/*"))
}

func TestMemory_TooMany(t *testing.T) {
	t.Parallel()
	const files = 20_000
	for limit, want := range map[config.Size]string{
		0: "", room(files): "", 1 << 40: "",
		64 << 20:        "20,000 files at once are too many for memory.limit in the config: 64 MiB allows 12,288 files",
		room(files) - 1: "20,000 files at once are too many for memory.limit in the config: 94 MiB allows 19,999 files",
		1:               "20,000 files at once are too many" + allowsNone,
	} {
		if err := tooMany(files, limit); (err != nil) != (want != "") || err != nil && err.Error() != want {
			t.Errorf("limit %d: %v, want %q", limit, err, want)
		}
	}
	if err := tooMany(1, 1); err == nil || err.Error() != "1 file at once is too many"+allowsNone {
		t.Errorf("err = %v", err)
	}
}

func TestMemory_NewCopy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	most := max(w.entries()[0].Files, w.entries()[1].Files)
	must(t, must1(moves.Open(w.data, w.base+"/conf/config.toml")).Close())
	record := w.recorded()
	w.limit = 1
	if notes := w.refused("Documents/old: ", "Videos (only the files directly in it): ", " files at once are too many"+allowsNone+"\n",
		"Raise memory.limit in the config, or make a new plan without that. In the plan of the viewer, Space leaves an entry out"); len(notes) != 0 {
		t.Errorf("notes %q", notes)
	}
	if checked, _ := w.check(); checked.FinishCode() != "" {
		t.Error("there is a code to finish nothing")
	}
	if w.begun() != 0 || len(must1(os.ReadDir(w.drive))) != 0 || w.recorded() != record {
		t.Error("something was written")
	}
	w.limit = room(most)
	w.ends(0, 2)
}

// The first entry was interrupted, so it is finished, and the other one is new.
func TestMemory_InterruptedCopy(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"copied", "verified", "published"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.crashes(step)
			w.limit = 1
			checked, err := w.check()
			w.fails(err, allowsNone)
			if len(checked.Interrupted)+len(checked.Before) != 1 || checked.Plan != nil || len(checked.Notes) != 0 || strings.Count(err.Error(), "at once") != 1 {
				t.Errorf("%+v, %v", checked, err)
			}
			code := w.request().File.Code
			if said := fmt.Sprint(checked.Earlier(w.home)); checked.FinishCode() != code || !strings.Contains(said, "Approval code: "+code) {
				t.Errorf("code %q, says %s", checked.FinishCode(), said)
			}
			res, err := w.run(t.Context())
			w.fails(err, allowsNone)
			if len(res.Before)+len(res.Copied) != 1 || len(res.Left) != 1 || len(res.Notes) != 0 {
				t.Errorf("%+v", res)
			}
			if got := w.states(); got["verified"] != 1 || got["copying"] != 0 || len(w.staging()) != 0 {
				t.Errorf("the record has %v, staging %q", got, w.staging())
			}
			w.refused(allowsNone)
			if checked, _ := w.check(); checked.FinishCode() != "" {
				t.Error("there is a code, but nothing is left to finish")
			}
			w.limit = 0
			w.ends(1, 1)
		})
	}
}

func TestMemory_AllThatIsLeftHasBegun(t *testing.T) {
	t.Parallel()
	w := newWorld(t, plan.Folder)
	w.crashes("copied")
	w.limit = 1
	checked, err := w.check()
	must(t, err)
	if _, code := checked.Approval(w.request().File); code != w.request().File.Code || checked.Plan == nil || checked.FinishCode() != "" {
		t.Errorf("code %q, %+v", code, checked)
	}
	if kept := fmt.Sprint(checked.Kept(w.home)); strings.Count(kept, leaves) != 1 { // the removal after it would be new
		t.Errorf("kept %s", kept)
	}
	w.ends(0, 1)
}

// Without a staging folder nothing is half done, so the entry counts as new.
func TestMemory_StoppedBeforeAnythingWasStaged(t *testing.T) {
	t.Parallel()
	w := newWorld(t, plan.Folder)
	w.crashes("begun")
	w.limit = 1
	checked, err := w.check()
	w.fails(err, allowsNone)
	if len(checked.Interrupted) != 0 || checked.FinishCode() != "" {
		t.Errorf("%+v", checked)
	}
	_, err = w.run(t.Context())
	w.fails(err, allowsNone)
	w.refused(allowsNone)
	if got := w.states(); got["failed"] != 1 || len(got) != 1 || len(must1(os.ReadDir(w.drive))) != 0 {
		t.Errorf("the record has %v", got)
	}
	w.limit = 0
	w.ends(0, 1)
}

// One entry has begun. The other one was copied once, but its copy is gone, so it would have to be copied again.
func TestMemory_RefusedEntryStaysInTheRecord(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	first := w.entries()[0].Destination
	w.on("discarded", func() { w.on("copied", func() { panic(crash{}) }) })
	func() {
		defer func() {
			if got := recover(); got != (crash{}) {
				t.Fatalf("no crash: %v", got)
			}
		}()
		_, _ = w.run(t.Context())
	}()
	must(t, filepath.WalkDir(first, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			err = os.Chmod(path, 0o700)
		}
		return err
	}), os.RemoveAll(first))
	w.limit = 1
	res, err := w.run(t.Context())
	w.fails(err, allowsNone)
	if len(res.Copied) != 1 || len(res.Left) != 1 || res.Left[0].Destination != first {
		t.Errorf("%+v", res)
	}
	w.has(map[string]int{"verified": 2, "failed": 1}) // the interrupted try failed
}

func TestMemory_Removal(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Files) // with 2 files and 3
	notes := func() string {
		t.Helper()
		checked, err := w.check()
		must(t, err)
		return fmt.Sprint(checked.Removals(w.home, w.lookup))
	}
	for _, w.limit = range []config.Size{0, room(3)} {
		if got := notes(); strings.Contains(got, "memory.limit") {
			t.Errorf("limit %d: %s", w.limit, got)
		}
	}
	record := w.recorded()
	w.limit = 1
	if got := notes(); strings.Count(got, leaves) != 2 || !strings.Contains(got, leaves+"3 files at once are too many"+allowsNone+". Raise memory.limit in the config.") {
		t.Error(got)
	}
	res, err := w.remove(t.Context())
	w.fails(err, `the originals in "`+w.home+`/0" stay: 2 files at once are too many`+allowsNone+". Raise memory.limit in the config;",
		`the originals in "`+w.home+`/1" stay: 3 files at once are too many`)
	if len(res.Left) != 2 || w.recorded() != record {
		t.Errorf("%+v", res)
	}
	w.remains(allOfFolder, ".DS_Store a b sub/b")

	w.limit = room(2)
	if got := notes(); strings.Count(got, leaves) != 1 || !strings.Contains(got, leaves+"3 files at once are too many for memory.limit in the config: 16 MiB allows 2 files.") {
		t.Error(got)
	}
	res, err = w.remove(t.Context())
	w.fails(err, "/1\" stay: 3 files at once")
	if len(res.Gone) != 1 || len(res.Left) != 1 {
		t.Errorf("%+v", res)
	}
	w.remains("", ".DS_Store a b sub/b")
	w.has(map[string]int{"done": 1, "verified": 1})
}

// The same limit refuses the removal until it has begun.
func TestMemory_InterruptedRemoval(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	removals := func() string {
		t.Helper()
		checked, err := w.check()
		must(t, err)
		return fmt.Sprint(checked.Removals(w.home, w.lookup))
	}
	w.limit = 1
	if got := removals(); !strings.Contains(got, leaves) {
		t.Error(got)
	}
	_, err := w.remove(t.Context())
	w.fails(err, allowsNone)
	w.has(map[string]int{"verified": 1})
	w.limit = 0
	w.dies("removed a")
	w.has(map[string]int{"removing": 1})
	w.limit = 1
	if got := removals(); strings.Contains(got, leaves) {
		t.Error(got)
	}
	if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 {
		t.Errorf("%+v, %v", res, err)
	}
	w.has(map[string]int{"done": 1})
}

func TestMemory_CopyBack(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	record := r.recorded()
	r.limit = 1
	r.config("[memory]\nlimit = '1 B'")
	b := r.back(r.lookup)
	if b.codes() != BackMemory || b.Code != "" || !strings.HasSuffix(b.Obstacles[0].Reason,
		"/0\" can't be copied back under the memory limit: 2 files at once are too many"+allowsNone+".") {
		t.Errorf("%+v", b.Obstacles)
	}
	if b, err := r.copyBack(t.Context()); !errors.Is(err, errRefused) || b.codes() != BackMemory {
		t.Errorf("%+v, %v", b.Obstacles, err)
	}
	r.nothing()
	if r.recorded() != record {
		t.Error("the record changed")
	}

	r.limit = room(2)
	r.stops("copied")
	r.limit = 1
	if b := r.back(r.lookup); b.codes() != "" || b.Next != RunCopy {
		t.Errorf("%+v", b)
	}
	if _, err := r.copyBack(t.Context()); err != nil {
		t.Error(err)
	}
	r.isBack()
}
