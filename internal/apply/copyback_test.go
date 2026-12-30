package apply

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// returning is a copied world of one entry whose originals were removed. want is what a copy back has to bring.
type returning struct {
	*world
	id, code, source, target string
	want, archive            map[string]string
}

func removed(t *testing.T, kind plan.Kind) *returning {
	t.Helper()
	w := copied(t, kind)
	w.volume.Free = 100 << 30
	source, target := w.entry(0)
	r := &returning{world: w, source: source, target: target, id: w.moveOf("e0").ID, want: portrait(t, source)}
	if kind == plan.Folder {
		must(t, os.RemoveAll(source))
	} else {
		must(t, os.Remove(source+"/a"), os.Remove(source+"/b"), os.Remove(source+"/.DS_Store"))
	}
	w.change(r.id, moves.Removing, moves.Done)
	r.archive = snapshot(t, w.drive)
	r.code = w.back(w.lookup).Code
	return r
}

// portrait has what a copy back restores, by the path below root. The time of a folder of single files isn't part of it.
func portrait(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	must(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err = errors.Join(err, unix.Lstat(path, &st)); err != nil {
			return err
		}
		content := ""
		if d.Type().IsRegular() {
			content = string(must1(os.ReadFile(path)))
		} else if d.Type() == fs.ModeSymlink {
			content = must1(os.Readlink(path))
		}
		if rel := must1(filepath.Rel(root, path)); rel != "." {
			got[rel] = fmt.Sprintf("%o %d %d %q", st.Mode, st.Nlink, st.Mtim.Nano(), content)
		}
		return nil
	}))
	return got
}

func (r *returning) copyBack(ctx context.Context) (Back, error) {
	r.t.Helper()
	b, err := CopyBack(ctx, r.request(), r.id, r.code)
	if r.at != "" {
		r.t.Fatalf("step %q never came, but %q", r.at, r.steps)
	}
	return b, err
}

// stops copies back until a step and stops there, like a process that is killed.
func (r *returning) stops(step string) {
	r.t.Helper()
	r.on(step, func() { panic(crash{}) })
	defer func() {
		if got := recover(); got != (crash{}) {
			r.t.Fatalf("no crash at %q: %v, but %q", step, got, r.steps)
		}
		r.unchanged()
	}()
	_, err := r.copyBack(r.t.Context())
	r.t.Fatalf("the run ended: %v", err)
}

func (r *returning) unchanged() {
	r.t.Helper()
	equal(r.t, "archive", r.archive, snapshot(r.t, r.drive))
}

// isBack checks that everything is back and recorded, and that nothing is left over.
func (r *returning) isBack() {
	r.t.Helper()
	equal(r.t, "originals", r.want, portrait(r.t, r.source))
	r.unchanged()
	r.has(map[string]int{"returned": 1})
	if exists(r.home + "/.diskmap-staging") {
		r.t.Error("the staging folder is still there")
	}
}

// nothing checks that there is nothing new at the original place.
func (r *returning) nothing() {
	r.t.Helper()
	r.unchanged()
	if exists(r.source+"/a") || exists(r.home+"/.diskmap-staging") {
		r.t.Errorf("something is there: %v", portrait(r.t, r.home))
	}
}

func TestBack_Copies(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind plan.Kind
		do   func(r *returning)
	}{
		"folder":             {plan.Folder, func(*returning) {}},
		"single files":       {plan.Files, func(*returning) {}},
		"extra in a folder":  {plan.Folder, func(r *returning) { r.file(r.target+"/sub/extra", 1, 1) }},
		"extra single files": {plan.Files, func(r *returning) { r.file(r.target+"/extra", 1, 1) }},
		"other files are there": {plan.Files, func(r *returning) {
			r.file(r.source+"/other", 3, 1)
			r.want = portrait(r.t, r.source)
			for name, f := range portrait(r.t, r.target) {
				r.want[name] = f
			}
		}},
		"root of the archive is a link": {plan.Folder, func(r *returning) {
			must(r.t, os.Rename(r.drive, r.base+"/real"), os.Symlink("real", r.drive))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := removed(t, tc.kind)
			tc.do(r)
			r.archive = snapshot(t, r.drive)
			var phases []Phase
			r.progress = func(p Progress) {
				if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
					phases = append(phases, p.Phase)
				}
			}
			b, err := r.copyBack(t.Context())
			must(t, err)
			r.isBack()
			if !slices.Equal(phases, []Phase{Started, Copying, Reading, Copied}) || len(b.Notes)+len(b.Lost) != 0 || r.tests != 0 {
				t.Errorf("phases %v, %+v, %d tests", phases, b, r.tests)
			}
			home := snapshot(t, r.home)
			if b, err := r.copyBack(t.Context()); !errors.Is(err, errRefused) || b.codes() != BackAlready {
				t.Errorf("once more: %+v, %v", b, err)
			}
			equal(t, "home", home, snapshot(t, r.home))
		})
	}
}

func TestBack_CopiesInEachState(t *testing.T) {
	t.Parallel()
	for name, states := range map[string][]moves.State{"verified": nil, "removing": {moves.Removing}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			w.volume.Free = 100 << 30
			source, target := w.entry(0)
			r := &returning{world: w, source: source, target: target, id: w.moveOf("e0").ID, want: portrait(t, source), archive: snapshot(t, w.drive)}
			w.change(r.id, states...)
			r.code = backCode(w.moveOf("e0"), false)
			if _, err := r.copyBack(t.Context()); !errors.Is(err, errRefused) {
				t.Errorf("with the originals there: %v", err)
			}
			must(t, os.RemoveAll(source))
			_, err := r.copyBack(t.Context())
			must(t, err)
			r.isBack()
		})
	}
}

func TestBack_WrongCode(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.returnsNothing("", "the code doesn't approve copying this back")
	r.returnsNothing(strings.ToUpper(r.code), "the code doesn't approve")
	r.returnsNothing(r.world.code(), "the code doesn't approve") // the one for a removal
	first := r.code
	r.recordAs(func(m *moves.Move, _ *moves.File) { m.Source += "x" })
	r.id = r.moves()[0].ID
	r.returnsNothing(first, "the code doesn't approve")
	if _, err := CopyBack(t.Context(), r.request(), "OTHER", first); err == nil || !strings.HasPrefix(err.Error(), `the record has no move "OTHER"`) {
		t.Errorf("err = %v", err)
	}
}

// returnsNothing checks that a code is refused before anything is written, also in the record.
func (r *returning) returnsNothing(code string, want string) {
	r.t.Helper()
	before := snapshot(r.t, r.base)
	_, err := CopyBack(r.t.Context(), r.request(), r.id, code)
	r.fails(err, want)
	equal(r.t, "files", before, snapshot(r.t, r.base))
}

// The code of a check that didn't warn about the volume.
func TestBack_VolumeChangedSinceTheCheck(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.recordAs(func(_ *moves.Move, f *moves.File) { f.Dev++ })
	r.id = r.moves()[0].ID
	now := r.back(r.lookup).Code
	r.code = backCode(r.moves()[0], false)
	if now == r.code {
		t.Fatal("the warning didn't change the code")
	}
	_, err := r.copyBack(t.Context())
	r.fails(err, "the code doesn't approve copying this back as it is now")
	r.nothing()
	if r.moves()[0].Returning() {
		t.Error("the record has a copy back")
	}
	r.code = now
	_, err = r.copyBack(t.Context())
	must(t, err)
	equal(t, "originals", r.want, portrait(t, r.source))
}

func TestBack_ChangedSinceTheCheck(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	var home map[string]string
	r.on("approved", func() {
		r.file(r.source+"/mine", 1, 1)
		home = snapshot(t, r.home)
	})
	b, err := r.copyBack(t.Context())
	if !errors.Is(err, errRefused) || b.codes() != BackTaken || r.moveOf("e0").Returning() {
		t.Errorf("%+v, %v", b, err)
	}
	equal(t, "home", home, snapshot(t, r.home))
	if said := texts(b.Outcome(err)); said[0] != "This can't be copied back now:" || said[len(said)-1] != "This run copied nothing back." {
		t.Errorf("said %q", said)
	}
}

func TestBack_StoppedAtEachStep(t *testing.T) {
	t.Parallel()
	for kind, steps := range map[plan.Kind]map[string]string{ // what the next run does
		plan.Folder: {"approved": RunCopy, "rechecked": RunCopy, "begun": RunCopy, "cleared": RunCopy, "listed ": RunCopy, "copied a": RunCopy, "checked ": RunCopy,
			"copied": RunCopy, "compared": RunCopy, "publish 0": RunCopy, "published 0": RunFinish, "published": RunFinish, "returned": RunCleanUp,
			"removed marker": RunCleanUp, "discarded": ""},
		plan.Files: {"copied a": RunCopy, "compared": RunCopy, "publish .DS_Store": RunCopy, "published .DS_Store": RunFinish, "published a": RunFinish, "published b": RunFinish,
			"published": RunFinish, "returned": RunCleanUp, "removed marker": RunCleanUp, "discarded": ""},
	} {
		for step, next := range steps {
			t.Run(string(kind)+", "+step, func(t *testing.T) {
				sample(t, step, "copied a", "compared", "published 0", "published a", "returned")
				t.Parallel()
				r := removed(t, kind)
				r.stops(step)
				if next == "" {
					r.isBack()
					return
				}
				b := r.back(r.lookup)
				if b.Next != next || b.Code != r.code {
					t.Fatalf("next %q with %q, but %q with %q: %+v", b.Next, b.Code, next, r.code, b.Obstacles)
				}
				if next == RunFinish || next == RunCleanUp { // which don't need the archive
					r.volume.UUID = "U-2"
					if away := r.back(r.lookup); away.Next != next {
						t.Errorf("without the drive: %+v", away)
					}
				}
				r.steps = nil
				b, err := r.copyBack(t.Context())
				must(t, err)
				r.isBack()
				if again := slices.Contains(r.steps, "copied"); again != (next == RunCopy) || len(b.Outcome(nil)) == 0 {
					t.Errorf("copied again: %t, steps %q, said %q", again, r.steps, texts(b.Outcome(nil)))
				}
			})
		}
	}
}

func TestBack_NotRecordedAsReturned(t *testing.T) {
	t.Parallel()
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		r := removed(t, kind)
		db := r.base + "/conf/moves.db"
		r.on("published", func() { must(t, os.Rename(db, db+".away")) })
		b, err := r.copyBack(t.Context())
		r.fails(err, "the files are back in ", "but that isn't recorded: ", "To finish it, run the same command again")
		if len(b.Outcome(err)) != 0 {
			t.Errorf("said %q", texts(b.Outcome(err)))
		}
		equal(t, "originals", r.want, portrait(t, r.source))
		must(t, os.Rename(db+".away", db))
		if b := r.back(r.lookup); b.Next != RunFinish {
			t.Errorf("%+v", b)
		}
		r.steps = nil
		_, err = r.copyBack(t.Context())
		must(t, err)
		if r.isBack(); slices.Contains(r.steps, "copied") {
			t.Error("it was copied again")
		}
	}
}

// Both files of the record come from a backup that was made before the copy back.
func TestBack_RecordFromBefore(t *testing.T) {
	t.Parallel()
	for step, codes := range map[string]string{"published": BackTaken, "compared": ""} {
		r := removed(t, plan.Folder)
		dbs := []string{r.base + "/conf/moves.db", r.data + "/moves.db"}
		old := [][]byte{must1(os.ReadFile(dbs[0])), must1(os.ReadFile(dbs[1]))}
		r.stops(step)
		for i, db := range dbs {
			must(t, os.WriteFile(db, old[i], 0o600))
		}
		home := snapshot(t, r.home)
		if b := r.back(r.lookup); b.codes() != codes {
			t.Fatalf("%s: %+v", step, b.Obstacles)
		}
		_, err := r.copyBack(t.Context())
		if codes == "" {
			must(t, err)
			r.isBack()
			continue
		}
		if !errors.Is(err, errRefused) {
			t.Errorf("%s: err = %v", step, err)
		}
		equal(t, "home", home, snapshot(t, r.home))
		r.unchanged()
	}
}

func TestBack_FailsBeforeAnythingIsInPlace(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind plan.Kind
		step string
		do   func(r *returning)
		want string
		next string // "" if something is in the way now
	}{
		"contents changed": {plan.Folder, "approved", func(r *returning) { rewrite(r.t, r.target+"/a") },
			`"a" in the archived copy has other contents than when it was moved, so nothing was copied back`, RunCopy},
		"contents of a single file changed": {plan.Files, "approved", func(r *returning) { rewrite(r.t, r.target+"/b") }, `"b" in the archived copy has other contents`, RunCopy},
		"file goes missing":                 {plan.Folder, "begun", func(r *returning) { must(r.t, os.Remove(r.target+"/a")) }, "but it is missing", ""},
		"place taken": {plan.Folder, "compared", func(r *returning) {
			must(r.t, os.Mkdir(r.source, 0o755), os.WriteFile(r.source+"/mine", nil, 0o600))
		}, "the destination of this copy: ", ""},
		"place taken by one file, in another case": {plan.Files, "compared", func(r *returning) { r.file(r.source+"/B", 1, 1) }, "the destination of this copy: ", ""},
		"folder of single files vanishes": {plan.Files, "compared", func(r *returning) { must(r.t, os.RemoveAll(r.source)) },
			"the destination of this copy: ", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := removed(t, tc.kind)
			var home map[string]string
			r.on(tc.step, func() {
				tc.do(r)
				r.archive = snapshot(t, r.drive)
				home = portrait(t, r.home)
				delete(home, ".diskmap-staging")
			})
			b, err := r.copyBack(t.Context())
			r.fails(err, tc.want)
			for path := range home {
				if strings.HasPrefix(path, ".diskmap-staging/") {
					delete(home, path)
				}
			}
			equal(t, "home", home, portrait(t, r.home))
			r.nothing()
			if len(b.Outcome(err)) != 0 || !r.moveOf("e0").Returning() {
				t.Errorf("said %q, the record has %+v", texts(b.Outcome(err)), r.moveOf("e0"))
			}
			if now := r.back(r.lookup); now.Next != tc.next {
				t.Errorf("then %+v", now)
			}
		})
	}
}

// A stop leaves nothing, and the next run does all of it.
func TestBack_Cancelled(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"begun", "copied a", "copied", "compared"} {
		r := removed(t, plan.Folder)
		ctx, cancel := context.WithCancel(t.Context())
		r.on(step, cancel)
		_, err := r.copyBack(ctx)
		if step == "compared" { // from here on it is quick
			must(t, err)
			r.isBack()
			continue
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: err = %v", step, err)
		}
		r.nothing()
		_, err = r.copyBack(t.Context())
		must(t, err)
		r.isBack()
	}
}

func TestBack_KeepsTheLastGoodCopy(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.stops("compared")
	rewrite(t, r.target+"/a")
	r.archive = snapshot(t, r.drive)
	home := snapshot(t, r.home)
	_, err := r.copyBack(t.Context())
	r.fails(err, "left files in ", "Keep both, and compare them by hand")
	equal(t, "home", home, snapshot(t, r.home))
	r.unchanged()
}

func TestBack_StagedFileChanged(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Files)
	r.stops("published .DS_Store")
	staged := r.home + "/.diskmap-staging/" + r.id + "/data/b"
	rewrite(t, staged)
	home := snapshot(t, r.home)
	_, err := r.copyBack(t.Context())
	r.fails(err, "it has other contents than the record", "It isn't put in place")
	equal(t, "home", home, snapshot(t, r.home))
	r.unchanged()
}

// Someone works with what is there already before the rest of the run.
func TestBack_FinishedAfterAChange(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.stops("published 0")
	r.file(r.source+"/mine", 1, 1)
	must(t, os.Remove(r.source+"/a"))
	home := portrait(t, r.source)
	b, err := r.copyBack(t.Context())
	r.fails(err, `"a" is missing from the copy`, "so keep both", "rename what is at the original place")
	equal(t, "home", home, portrait(t, r.source))
	if len(b.Outcome(err)) != 0 || !r.moveOf("e0").Returning() {
		t.Errorf("said %q", texts(b.Outcome(err)))
	}
	must(t, os.Rename(r.source, r.home+"/mine"))
	_, err = r.copyBack(t.Context())
	must(t, err)
	r.isBack()
}

func TestBack_NameTakenAfterAPart(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Files)
	r.on("publish b", func() { r.file(r.source+"/b", 7, 1) })
	_, err := r.copyBack(t.Context())
	r.fails(err, "Files can be there already, and the rest is in ", "run the same command again")
	if st := must1(os.Stat(r.source + "/b")); st.Size() != 7 || !exists(r.source+"/a") {
		t.Errorf("home has %v", portrait(t, r.home))
	}
	must(t, os.Rename(r.source+"/b", r.home+"/b"))
	_, err = r.copyBack(t.Context())
	must(t, err)
	r.isBack()
}

func TestBack_UnknownFileInTheStagingFolder(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"compared", "returned"} {
		r := removed(t, plan.Folder)
		r.stops(step)
		r.file(r.home+"/.diskmap-staging/"+r.id+"/mine", 1, 1)
		home := snapshot(t, r.home)
		if b := r.back(r.lookup); b.codes() != BackInterrupted || b.Next != "" || !strings.Contains(b.Obstacles[0].Reason, `"mine" doesn't belong to the move`) {
			t.Errorf("%s: %+v", step, b.Obstacles)
		}
		if _, err := r.copyBack(t.Context()); !errors.Is(err, errRefused) {
			t.Errorf("%s: err = %v", step, err)
		}
		equal(t, "home", home, snapshot(t, r.home))
	}
}

// Following the advice must not lose the file that is only staged.
func TestBack_UnknownFileBesideTheRest(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Files)
	r.stops("published a")
	mine := r.home + "/.diskmap-staging/" + r.id + "/mine"
	r.file(mine, 1, 1)
	b := r.back(r.lookup)
	if !strings.HasPrefix(b.codes(), BackInterrupted) {
		t.Fatalf("%+v", b.Obstacles)
	}
	first := b.Obstacles[0]
	if first.Advice != keepStaging+" Keep the archived copy too." || !strings.Contains(first.Reason, `"mine" doesn't belong to the move`) ||
		strings.Contains(first.Reason, "delete") {
		t.Errorf("%+v", first)
	}
	must(t, os.Rename(mine, r.base+"/mine"))
	if b := r.back(r.lookup); b.Next != RunFinish {
		t.Errorf("%+v", b)
	}
	_, err := r.copyBack(t.Context())
	must(t, err)
	r.isBack()
}

func TestBack_UnknownFileDuringARun(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	mine := r.home + "/.diskmap-staging/" + r.id + "/mine"
	ctx, cancel := context.WithCancel(t.Context())
	r.on("copied", func() { r.file(mine, 1, 1); cancel() })
	_, err := r.copyBack(ctx)
	r.fails(err, `"mine" doesn't belong to the move`, "so don't delete it")
	if strings.Contains(err.Error(), "You can delete") || !exists(mine) {
		t.Errorf("err = %v", err)
	}
}

func TestBack_CleanUpWithoutAVolume(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.stops("returned")
	if b := r.back(func(string) (mount.Volume, error) { return mount.Volume{}, errors.New("no answer") }); b.codes() != BackUnchecked {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_WithoutTheFinderFile(t *testing.T) {
	t.Parallel()
	for name, do := range map[string]func(r *returning){
		"gone from the archive": func(r *returning) {
			must(r.t, os.Remove(r.target+"/.DS_Store"))
			delete(r.want, ".DS_Store")
		},
		"there already": func(r *returning) {
			r.file(r.source+"/.DS_Store", 9, 0)
			r.want[".DS_Store"] = portrait(r.t, r.source)[".DS_Store"]
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := removed(t, plan.Files)
			do(r)
			r.archive = snapshot(t, r.drive)
			r.stops("published a")
			_, err := r.copyBack(t.Context())
			must(t, err)
			r.isBack()
		})
	}
}

func TestBack_OnlyFinderFiles(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Files)
	conf := r.base + "/conf/config.toml"
	m := r.moveOf("e0")
	files := slices.DeleteFunc(must1(moves.ReadFiles(r.data, conf, m)), func(f moves.File) bool { return !finder(f) })
	m.Files, m.Bytes = 1, 1
	record := must1(moves.Open(r.data, conf))
	id := must1(record.Begin(m))
	must(t, record.Verify(id, files), record.Close())
	r.file(r.source+"/.DS_Store", 9, 0)
	if b := r.back(r.lookup); b.Move.ID != id || b.codes() != BackNoCopy {
		t.Errorf("%+v", b)
	}
}

func TestBack_InsideEachOther(t *testing.T) {
	t.Parallel()
	for name, source := range map[string]string{"archive below": "/0", "archive above": "/archive/0/sub/0"} {
		r := removed(t, plan.Folder)
		r.recordAs(func(m *moves.Move, _ *moves.File) { m.Source = r.base + source })
		if b := r.back(r.lookup); b.codes() != BackNested || b.Code != "" {
			t.Errorf("%s: %+v", name, b.Obstacles)
		}
	}
}

func TestBack_OriginalPlaceWithLimits(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Files)
	r.volume.Local, r.limits = false, noRename
	home := snapshot(t, r.home)
	_, err := r.copyBack(t.Context()) // only the test of it shows this
	r.fails(err, "the destination of this copy: ", "no safe way to put single files in place")
	equal(t, "home", home, snapshot(t, r.home))
	if r.tests != 1 || r.moveOf("e0").Returning() {
		t.Errorf("%d tests, %+v", r.tests, r.moveOf("e0"))
	}
	r.volume.NoRenameExcl = true
	if b := r.back(r.lookup); b.codes() != BackUnsupported {
		t.Errorf("%+v", b.Obstacles)
	}

	links := []moves.File{{Size: 1, Dev: 1, Ino: 1}, {Size: 1, Dev: 1, Ino: 1}}
	b := Back{To: &mount.Volume{Free: 100 << 30, NoHardLinks: true}, Move: moves.Move{Kind: plan.Folder}}
	if b.room(t.Context(), links[:1]); b.codes() != "" {
		t.Errorf("one name: %+v", b.Obstacles)
	}
	if b.room(t.Context(), links); b.codes() != BackUnsupported {
		t.Errorf("two names: %+v", b.Obstacles)
	}
	b.Obstacles, b.To.Local = nil, true
	if b.room(t.Context(), links); b.codes() != BackUnsupported {
		t.Errorf("two names on a local volume: %+v", b.Obstacles)
	}
}

func TestBack_WithoutAnExclusiveRename(t *testing.T) {
	t.Parallel()
	for step, next := range map[string]string{"": "", "compared": RunCopy, "held 0": RunCopy, "published 0": RunFinish, "returned": RunCleanUp} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			r := removed(t, plan.Folder)
			r.volume.Local, r.volume.NoRenameExcl, r.limits = false, true, noRename
			if step != "" {
				if r.stops(step); r.back(r.lookup).Next != next {
					t.Fatalf("%+v", r.back(r.lookup))
				}
			}
			_, err := r.copyBack(t.Context())
			must(t, err)
			r.isBack()
		})
	}
}

func TestBack_TestOfTheOriginalPlaceFails(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.volume.Local, r.broken = false, errors.New("no answer")
	_, err := r.copyBack(t.Context())
	r.fails(err, r.home, "the destination of this copy: no answer")
	if r.nothing(); r.moveOf("e0").Returning() {
		t.Error("the record has a copy back")
	}
}

func TestBack_TakenAfterAnInterruption(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.returns(false, r.id)
	r.file(r.source+"/mine", 1, 1)
	b := r.back(r.lookup)
	if b.codes() != BackTaken || !strings.HasPrefix(b.Obstacles[0].Advice, "An earlier copy back was interrupted, and nothing shows whether that put it there") {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_LeftoverCountsAsRoom(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.stops("compared")
	staging := r.home + "/.diskmap-staging/" + r.id
	freed := taken(t.Context(), staging)
	if freed == 0 {
		t.Fatal("the staged copy takes no room")
	}
	r.volume.Free = uint64(plan.Margin + 3 - freed)
	if b := r.back(r.lookup); b.codes() != "" {
		t.Errorf("%+v", b.Obstacles)
	}
	r.volume.Free--
	if b := r.back(r.lookup); b.codes() != BackNoRoom {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_AsRecorded(t *testing.T) {
	t.Parallel()
	f := moves.File{Path: "a", Kind: moves.Regular, Size: 1, SHA256: [32]byte{1}}
	other := func(change func(*moves.File)) []moves.File {
		g := f
		change(&g)
		return []moves.File{g}
	}
	for name, copied := range map[string][]moves.File{
		"size":    other(func(g *moves.File) { g.Size++ }),
		"sum":     other(func(g *moves.File) { g.SHA256[0]++ }),
		"kind":    other(func(g *moves.File) { g.Kind = moves.Folder }),
		"path":    other(func(g *moves.File) { g.Path = "b" }),
		"nothing": nil,
		"more":    {f, f},
	} {
		if asRecorded(copied, []moves.File{f}) == nil {
			t.Errorf("%s: no error", name)
		}
	}
	must(t, asRecorded([]moves.File{f}, []moves.File{f}))
}

// What is copied back is no less than what was there before: a new plan takes it, and a removal accepts it.
func TestBack_NewPlanAfterwards(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	must1(w.run(t.Context()))
	_, err := w.remove(t.Context())
	must(t, err)
	drive := snapshot(t, w.drive)
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	for _, m := range w.moves() {
		b := must1(CheckBack(t.Context(), cfg, w.lookup, m.ID))
		_, err := CopyBack(t.Context(), w.request(), m.ID, b.Code)
		must(t, err)
	}
	equal(t, "archive", drive, snapshot(t, w.drive))
	w.has(map[string]int{"returned": 2})
	w.path = must1(w.again().Save(t.Context(), w.data))
	w.originals = snapshot(t, w.home)
	res, err := w.run(t.Context())
	if err != nil || len(res.Adopted) != 2 {
		t.Fatalf("%+v, %v", res, err)
	}
	if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 2 {
		t.Errorf("%+v, %v", res, err)
	}
	w.has(map[string]int{"returned": 2, "done": 2})
}

func TestBack_UnfinishedOneIsLeftOutOfPlans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entry     string
		entryKind plan.Kind
		move      string
		moveKind  plan.Kind
		want      bool
	}{
		{"/home/me/a", plan.Folder, "/home/me/a", plan.Folder, true},
		{"/home/me/a", plan.Files, "/home/me/a", plan.Files, true},
		{"/home/me/A", plan.Folder, "/home/me/a", plan.Files, true},
		{"/home/me", plan.Folder, "/home/me/a", plan.Files, true},
		{"/home/me", plan.Files, "/home/me/a", plan.Folder, false},
		{"/home/me/a/b", plan.Files, "/home/me/a", plan.Folder, true},
		{"/home/me/a/b", plan.Folder, "/home/me/a", plan.Files, false},
		{"/home/me/ab", plan.Folder, "/home/me/a", plan.Folder, false},
	} {
		if got := overlap(plan.Entry{Source: tc.entry, Kind: tc.entryKind}, moves.Move{Source: tc.move, Kind: tc.moveKind}); got != tc.want {
			t.Errorf("%+v: %t", tc, got)
		}
	}

	w := present(t) // with entries to copy only, so none of them is a recorded copy
	m := w.entries()[0]
	record := must1(moves.Open(w.data, w.base+"/conf/config.toml"))
	id := must1(record.Begin(moves.Move{Plan: "p", Entry: "x", Source: m.Source, DestinationName: "nas", Root: w.drive, Destination: w.drive + "/x", Kind: m.Kind, Files: 1, Bytes: 1}))
	must(t, record.Verify(id, []moves.File{{Path: "a", Kind: moves.Regular, Size: 1, SHA256: [32]byte{1}}}), record.Close())
	w.began(w.moves()[0])
	made := w.planned(nil)
	if len(made.All()) != 1 || made.All()[0].Source == m.Source || made.RecordNote != "Left out, because a copy back there isn't finished. Finish it first with diskmap back "+id+": "+m.Source+"." {
		t.Errorf("entries %+v, note %q", made.All(), made.RecordNote)
	}
	must(t, os.Remove(backStaging(w.moves()[0])))
	if made := w.planned(nil); len(made.All()) != 2 || made.RecordNote != "" {
		t.Errorf("without its staging folder: entries %+v, note %q", made.All(), made.RecordNote)
	}
}

// The archive isn't looked at to finish a copy back, so what is staged can be the last good copy.
func TestBack_FailedFinishKeepsWhatIsStaged(t *testing.T) {
	t.Parallel()
	for name, do := range map[string]func(r *returning){
		"folder renamed": func(r *returning) { must(r.t, os.Rename(r.source, r.home+"/renamed")) },
		"files replaced": func(r *returning) {
			for _, name := range []string{"a", ".DS_Store"} {
				r.file(r.source+"/new", 7, 1)
				must(r.t, os.Rename(r.source+"/new", r.source+"/"+name))
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := removed(t, plan.Files)
			r.stops("published a")
			r.volume.UUID = "U-2"
			staged := r.home + "/.diskmap-staging/" + r.id + "/data/b"
			before := must1(os.ReadFile(staged))
			r.on("begun", func() { do(r) })
			_, err := r.copyBack(t.Context())
			r.fails(err, "the destination of this copy: ", "so keep both")
			if after, err := os.ReadFile(staged); err != nil || string(after) != string(before) {
				t.Errorf("staged: %q, %v", after, err)
			}
			r.unchanged()
		})
	}
}

// A local volume shows what it can't do only at its top folder.
func TestBack_LocalVolumeWithLimits(t *testing.T) {
	t.Parallel()
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		r := removed(t, kind)
		r.volume.Local, r.volume.MountPoint = true, r.base
		limited := func(root string) (mount.Volume, error) {
			v, err := r.lookup(root)
			v.NoRenameExcl = root == r.base
			return v, err
		}
		if b := r.back(limited); b.codes() != BackUnsupported || b.Code != "" {
			t.Errorf("%s: %+v", kind, b)
		}
		req := r.request()
		req.Volume = limited
		if _, err := CopyBack(t.Context(), req, r.id, r.code); !errors.Is(err, errRefused) || r.moveOf("e0").Returning() {
			t.Errorf("%s: err = %v, %+v", kind, err, r.moveOf("e0"))
		}
		r.nothing()
	}
}

func TestBack_FolderTakenInAnotherCase(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	r.source = r.home + "/old"
	r.recordAs(func(m *moves.Move, _ *moves.File) { m.Source = r.source })
	r.id = r.moves()[0].ID
	r.code = r.back(r.lookup).Code
	r.on("compared", func() { r.file(r.home+"/OLD/mine", 1, 1) })
	_, err := r.copyBack(t.Context())
	r.fails(err, "the destination of this copy: ")
	r.nothing()
	if got := portrait(t, r.home+"/OLD"); len(got) != 1 || got["mine"] == "" {
		t.Errorf("the other folder has %v", got)
	}
}

func TestBack_RecordLostBeforeTheMark(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	db := r.base + "/conf/moves.db"
	r.on("rechecked", func() { must(t, os.Rename(db, db+".away")) })
	if _, err := r.copyBack(t.Context()); err == nil {
		t.Error("no error")
	}
	r.nothing()
	must(t, os.Rename(db+".away", db))
	_, err := r.copyBack(t.Context())
	must(t, err)
	r.isBack()
}

func TestBack_StagingPlaceIsALink(t *testing.T) {
	t.Parallel()
	r := removed(t, plan.Folder)
	elsewhere, link := r.base+"/elsewhere", r.home+"/.diskmap-staging"
	must(t, os.Mkdir(elsewhere, 0o755), os.Symlink(elsewhere, link))
	if _, err := r.copyBack(t.Context()); err == nil {
		t.Error("no error")
	}
	if to := must1(os.Readlink(link)); to != elsewhere || len(must1(os.ReadDir(elsewhere))) != 0 || exists(r.source) {
		t.Errorf("the link leads to %q, home has %v", to, portrait(t, r.home))
	}
	r.unchanged()
}
