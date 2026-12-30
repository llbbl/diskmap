package apply

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// copied is a world with one copied entry of each kind, from home/0, home/1 and so on to the same names on the
// drive. Without a scan it is much faster than newWorld, but nothing is left that the check of a plan accepts.
func copied(t *testing.T, kinds ...plan.Kind) *world {
	t.Helper()
	base := must1(filepath.EvalSymlinks(t.TempDir()))
	w := &world{t: t, base: base, home: base + "/home", drive: base + "/archive", data: base + "/data", path: base + "/plan.json", kinds: kinds,
		volume: mount.Volume{Mounted: true, Local: true, UUID: "U-1"}}
	must(t, os.Mkdir(w.drive, 0o755), os.Mkdir(base+"/conf", 0o755))
	w.file(w.data+"/index", 1, 1) // the record refuses an empty data_dir
	w.config("")

	saved := plan.Plan{Format: 2}
	for i, kind := range kinds {
		source, target := w.entry(i)
		w.file(source+"/a", 1, 700)
		w.file(source+"/sub/b", 1, 700)
		if kind == plan.Folder {
			must(t, os.Symlink("a", source+"/link"))
		} else {
			w.file(source+"/b", 1, 700)
			w.file(source+"/.DS_Store", 1, 700)
		}
		saved.Entries = append(saved.Entries, plan.Entry{ID: fmt.Sprint("e", i), Source: source, DestinationName: "nas", Destination: target, Kind: kind})
	}
	must(t, os.WriteFile(w.path, must1(json.Marshal(saved)), 0o600))
	req := w.request()
	file := req.File
	record := must1(moves.Open(w.data, w.base+"/conf/config.toml"))
	var st unix.Stat_t
	must(t, unix.Lstat(w.drive, &st))
	for _, e := range file.Entries() {
		m := moves.Move{Plan: file.Hash, Entry: e.ID, Source: e.Source, DestinationName: "nas", Root: w.drive, Destination: e.Destination,
			VolumeUUID: "U-1", Kind: e.Kind, Files: 2, Bytes: 2}
		if m.Bytes++; e.Kind == plan.Files { // the link of a folder has a size, but isn't a file
			m.Files++
		}
		m.ID = must1(record.Begin(m))
		job := req.jobOf(m, uint64(st.Dev), st.Ino)
		files, err := transfer.Copy(t.Context(), job)
		must(t, err, record.Verify(m.ID, files), transfer.Publish(job), transfer.Discard(job))
	}
	must(t, record.Close())
	w.steps = nil
	return w
}

func (w *world) entry(i int) (source, target string) {
	return fmt.Sprint(w.home, "/", i), fmt.Sprint(w.drive, "/", i)
}

func (w *world) code() string {
	w.t.Helper()
	list, err := moves.Read(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	_, code := removal(w.request().File.Hash, list.Moves)
	return code
}

func (w *world) remove(ctx context.Context) (Removal, error) {
	w.t.Helper()
	res, err := Remove(ctx, w.request(), w.code())
	if w.at != "" {
		w.t.Fatalf("step %q never came, but %q", w.at, w.steps)
	}
	return res, err
}

// dies removes until a step and stops there, like a process that is killed.
func (w *world) dies(step string) {
	w.t.Helper()
	w.on(step, func() { panic(crash{}) })
	defer func() {
		if got := recover(); got != (crash{}) {
			w.t.Fatalf("no crash at %q: %v", step, got)
		}
	}()
	_, err := w.remove(w.t.Context())
	w.t.Fatalf("the run ended: %v", err)
}

func (w *world) has(want map[string]int) {
	w.t.Helper()
	if got := w.states(); !maps.Equal(got, want) {
		w.t.Errorf("the record has %v, want %v", got, want)
	}
}

// left has the names of all files and links that are still in the source of an entry.
func (w *world) left(i int) string {
	w.t.Helper()
	source, _ := w.entry(i)
	var found []string
	if exists(source) {
		for path := range snapshot(w.t, source) {
			if st := must1(os.Lstat(path)); !st.IsDir() {
				found = append(found, strings.TrimPrefix(path, source+"/"))
			}
		}
	}
	slices.Sort(found)
	return strings.Join(found, " ")
}

func (w *world) remains(want ...string) {
	w.t.Helper()
	for i, names := range want {
		if got := w.left(i); got != names {
			w.t.Errorf("source %d still has %q, want %q", i, got, names)
		}
	}
}

const allOfFolder = "a link sub/b"

func TestRemove_BothKinds(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Files)
	source, _ := w.entry(0)
	w.file(source+"/sub/new", 3, 0)
	checked, err := w.check()
	must(t, err)
	if len(checked.Before) != 2 || checked.Plan != nil || len(checked.RemovalCode) != 12 || checked.RemovalCode == w.request().File.Code {
		t.Fatalf("%+v", checked)
	}
	drive := snapshot(t, w.drive)
	w.on("removed a", func() {
		w.has(map[string]int{"removing": 1, "verified": 1})
	})
	res, err := Remove(t.Context(), w.request(), checked.RemovalCode)
	if err != nil || len(res.Gone) != 2 || len(res.Before)+len(res.Left) != 0 || res.Gone[0].Move.Entry != "e0" {
		t.Fatalf("%+v, %v", res, err)
	}
	stayed := res.Gone[0].Removed.Stayed
	if slices.Sort(stayed); !slices.Equal(stayed, []string{".", "sub"}) || res.Gone[0].Removed.Files != 3 || len(res.Gone[1].Removed.Stayed) != 0 {
		t.Errorf("%+v", res.Gone)
	}
	w.remains("sub/new", "sub/b")
	w.has(map[string]int{"done": 2})
	equal(t, "copies", drive, snapshot(t, w.drive))

	if checked, err = w.check(); err != nil || len(checked.Before) != 2 || checked.RemovalCode != "" {
		t.Errorf("check after: %+v, %v", checked, err)
	}
	if res, err = w.remove(t.Context()); err != nil || len(res.Before) != 2 || len(res.Gone)+len(res.Left) != 0 {
		t.Errorf("again: %+v, %v", res, err)
	}

	_, target := w.entry(0)
	must(t, os.Remove(target+"/a"))
	if checked, err = w.check(); err != nil || len(checked.Notes) != 0 {
		t.Errorf("an archive that is used after the removal: %+v, %v", checked, err)
	}

	w.other() // which has to copy the same entries itself
	if checked, err = w.check(); err == nil || len(checked.Before) != 0 {
		t.Errorf("check of another plan: %+v, %v", checked, err)
	}
	if copied, err := Run(t.Context(), w.request(), w.request().File.Code); err == nil || len(copied.Before) != 0 {
		t.Errorf("run of another plan: %+v, %v", copied, err)
	}
}

func TestRemove_WrongCodeWritesNothing(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	must(t, os.Remove(w.data+"/moves.lock")) // opening the record would make it
	code := w.code()
	before := snapshot(t, w.base)
	for _, wrong := range []string{"", code[:11], code + "0", strings.ToUpper(code) + " ", w.request().File.Code} {
		_, err := Remove(t.Context(), w.request(), wrong)
		w.fails(err, "the code doesn't approve removing")
	}
	equal(t, "files", before, snapshot(t, w.base))
	w.other()
	_, err := Remove(t.Context(), w.request(), code)
	w.fails(err, "nothing was copied with this file as it is now")
	w.remains(allOfFolder)
	if exists(w.data + "/moves.lock") {
		t.Error("the record was opened")
	}
}

// another records one more verified move of the plan, to another destination or the same.
func (w *world) another(root string) {
	w.t.Helper()
	r := must1(moves.Open(w.data, w.base+"/conf/config.toml"))
	id := must1(r.Begin(moves.Move{Plan: w.request().File.Hash, Entry: "e1", Source: "/home/me/x", DestinationName: "nas", Root: root,
		Destination: root + "/x", Kind: plan.Folder, Files: 1}))
	must(w.t, r.Verify(id, []moves.File{{Path: "a", Kind: moves.Regular, SHA256: sha256.Sum256(nil)}}), r.Close())
}

// The code covers what the rest of the check leaves out, so the check has to name it.
func TestRemove_CheckNamesAllThatTheCodeCovers(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.another(w.base + "/other drive")
	_, target := w.entry(0)
	for _, damaged := range []bool{false, true} {
		if damaged {
			must(t, os.Remove(target+"/a"))
		}
		checked, err := w.check()
		if (err != nil) != damaged || damaged == (len(checked.Before) == 1) {
			t.Errorf("%+v, %v", checked, err)
		}
		if len(checked.Removable) != 2 || checked.RemovalCode != w.code() {
			t.Errorf("the check names %+v for %q", checked.Removable, checked.RemovalCode)
		}
	}
}

// Another run can copy an entry between the first look at the record and the lock.
func TestRemove_CodeCheckedAgainWithTheLock(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.on("approved", func() {
		w.another(w.drive)
	})
	_, err := w.remove(t.Context())
	w.fails(err, "the code doesn't approve removing")
	w.remains(allOfFolder)
	w.has(map[string]int{"verified": 2})

	list := must1(moves.Read(w.data, w.base+"/conf/config.toml")).Moves
	list[0].Manifest[0]++
	if _, code := removal(list[0].Plan, list); code == w.code() {
		t.Error("the code doesn't cover the recorded files")
	}
	list[0].State, list[1].At[moves.Verified] = moves.Failed, 0
	if copied, _ := removal(list[0].Plan, list); len(copied) != 0 {
		t.Errorf("a failed or unverified move counts: %+v", copied)
	}
	_, one := removal("a", nil)
	if _, other := removal("b", nil); one == other {
		t.Error("the code doesn't cover the plan")
	}
}

// Each of these blocks one entry before anything of it is removed. The one without a change still goes.
func TestRemove_Blocked(t *testing.T) {
	t.Parallel()
	var w *world
	var paths []string
	protect := func(path string) {
		paths = append(paths, fmt.Sprintf("%q", path))
		w.config("[protect]\npaths = [" + strings.Join(paths, ", ") + "]")
	}
	cases := []struct {
		kind   plan.Kind
		change func(source, target string)
		want   string
	}{
		{plan.Files, func(source, _ string) {
			next, _ := w.entry(1)
			w.on("reread b", func() { // only this entry has b
				protect(source)
				protect(next)
			})
		}, "nothing was removed: the config protects"},
		{plan.Folder, func(string, string) {}, "stay: the config protects"},
		{plan.Folder, func(source, _ string) { rewrite(t, source+"/a") }, "another change time than when it was copied"},
		{plan.Folder, func(source, _ string) { must(t, os.Remove(source+"/sub/b")) }, "no such file"},
		{plan.Folder, func(_, target string) { rewrite(t, target+"/a") }, "another content than the original"},
		{plan.Folder, func(source, _ string) {
			for _, m := range must1(moves.Read(w.data, w.base+"/conf/config.toml")).Moves {
				if m.Source == source {
					must(t, os.MkdirAll(w.drive+"/.diskmap-staging/"+m.ID, 0o700))
				}
			}
		}, "Approve the plan again to finish the copy first"},
		{plan.Folder, func(source, _ string) { protect(source) }, "stay: the config protects"},
		{plan.Folder, func(source, _ string) { protect(source + "/sub") }, "stay: the config protects"},
		{plan.Files, func(source, _ string) {
			must(t, os.Symlink(source, w.base+"/way"))
			protect(w.base + "/way")
		}, "stay: the config protects"},
		{plan.Files, func(source, _ string) { protect(source + "/a") }, "stay: the config protects"},
		{plan.Folder, func(string, string) {}, ""},
	}
	var kinds []plan.Kind
	for _, c := range cases {
		kinds = append(kinds, c.kind)
	}
	w = copied(t, kinds...)
	last := len(cases) - 1
	for i, c := range cases {
		c.change(w.entry(i))
	}
	before := snapshot(t, w.home)
	res, err := w.remove(t.Context())
	if err == nil || len(res.Gone) != 1 || res.Gone[0].Move.Entry != fmt.Sprint("e", last) || len(res.Left) != last {
		t.Fatalf("%+v, %v", res, err)
	}
	_, text, _ := strings.Cut(err.Error(), fmt.Sprintf("%q", w.home+"/0"))
	for i, c := range cases[:last] {
		source, _ := w.entry(i + 1)
		var why string
		if why, text, _ = strings.Cut(text, fmt.Sprintf("originals in %q", source)); !strings.Contains(why, c.want) {
			t.Errorf("entry %d: %q, want %q", i, why, c.want)
		}
		if res.Left[i].Removed.Files != 0 || res.Left[i].Begun || !strings.Contains(fmt.Sprint(res.Left[i].Err), c.want) {
			t.Errorf("entry %d: %+v", i, res.Left[i])
		}
	}
	gone, _ := w.entry(last)
	maps.DeleteFunc(before, func(path, _ string) bool { return path == w.home || path == gone || strings.HasPrefix(path, gone+"/") })
	after := snapshot(t, w.home)
	delete(after, w.home) // its time changed
	equal(t, "originals", before, after)
	w.has(map[string]int{"verified": last, "done": 1})
}

func (w *world) protect(path string) {
	w.t.Helper()
	w.config(fmt.Sprintf("[protect]\npaths = [%q]", path))
}

// What is protected beside the files of an entry doesn't concern it.
func TestRemove_ProtectedBeside(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Files)
	source, _ := w.entry(0)
	w.protect(source + "/sub")
	if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 {
		t.Errorf("%+v, %v", res, err)
	}
	w.remains("sub/b")
}

// These concern every entry, so nothing goes.
func TestRemove_NothingGoes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(w *world)
		want   string
		once   bool // the run stops at the first entry
	}{
		"not mounted":    {func(w *world) { w.volume.Mounted = false }, "no drive is mounted at", false},
		"other volume":   {func(w *world) { w.volume.UUID = "U-2" }, `with the UUID "U-1", but the one at`, false},
		"drive replaced": {func(w *world) { must(w.t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755)) }, "the copy", false},
		"data_dir": {func(w *world) {
			w.on("reread a", func() {
				data := w.data
				w.data += "2"
				w.config("")
				w.data = data
			})
		}, "data_dir in the config changed", true},
		"record": {func(w *world) {
			w.on("reread sub/b", func() { must(w.t, os.Rename(w.data+"/moves.db", w.data+"/x")) })
		}, "/moves.db", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder, plan.Folder)
			tc.change(w)
			res, err := w.remove(t.Context())
			w.fails(err, tc.want)
			if len(res.Gone) != 0 || len(res.Left) != 2 || res.Left[0].Begun {
				t.Errorf("%+v", res)
			}
			if second, _ := w.entry(1); tc.once != (strings.Count(fmt.Sprint(err), tc.want) == 1) || tc.once == strings.Contains(err.Error(), second) {
				t.Errorf("the second entry: %v", err)
			}
			w.remains(allOfFolder, allOfFolder)
			if name == "record" {
				must(t, os.Rename(w.data+"/x", w.data+"/moves.db"))
			}
			w.has(map[string]int{"verified": 2})
		})
	}
}

// After a run that was killed during the removal, neither a check nor another copy touches the entry.
func TestRemove_Resumed(t *testing.T) {
	t.Parallel()
	for step, left := range map[string]string{"removing": allOfFolder, "removed a": "link sub/b", "removed link": "sub/b"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			code := w.code()
			w.dies(step)
			w.remains(left)
			w.originals = snapshot(t, w.home)
			_, target := w.entry(0)
			must(t, os.Rename(target+"/a", w.base+"/aside"))
			if checked, err := w.check(); err != nil || len(checked.Notes) != 1 || !strings.Contains(checked.Notes[0], "isn't all as it was recorded") {
				t.Errorf("check of a damaged copy: %+v, %v", checked, err)
			}
			w.volume.Mounted = false // which must not make it look as if it was never copied
			checked, err := w.check()
			if err != nil || len(checked.Notes) != 0 || len(checked.Before) != 1 || checked.Before[0].State != moves.Removing || checked.Plan != nil || checked.RemovalCode != code {
				t.Errorf("check: %+v, %v", checked, err)
			}
			res, err := w.run(t.Context())
			if err != nil || len(res.Before) != 1 || len(res.Copied)+len(res.Left) != 0 {
				t.Errorf("copy: %+v, %v", res, err)
			}
			w.volume.Mounted = true
			must(t, os.Rename(w.base+"/aside", target+"/a"))
			if checked, err = w.check(); err != nil || len(checked.Notes) != 0 {
				t.Errorf("check with the copy intact: %+v, %v", checked, err)
			}
			stopped, cancel := context.WithCancel(t.Context())
			cancel()
			if checked, err = Check(stopped, w.request()); !errors.Is(err, context.Canceled) || len(checked.Notes) != 0 {
				t.Errorf("cancelled check: %+v, %v", checked, err)
			}
			must(t, os.Chmod(target, 0))
			checked, err = Check(t.Context(), w.request())
			must(t, os.Chmod(target, 0o755))
			if err != nil || len(checked.Notes) != 1 || !strings.Contains(checked.Notes[0], "can't be compared now") {
				t.Errorf("check of an unreadable copy: %+v, %v", checked, err)
			}
			w.has(map[string]int{"removing": 1})
			gone, err := Remove(t.Context(), w.request(), code)
			if err != nil || len(gone.Gone) != 1 {
				t.Errorf("%+v, %v", gone, err)
			}
			w.remains("")
			w.has(map[string]int{"done": 1})
		})
	}
}

func TestRemove_ResumedWithNothingThere(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(w *world){
		"all removed": func(w *world) { w.dies("cleared") },
		"not mounted": func(w *world) {
			w.dies("removed a")
			source, _ := w.entry(0)
			must(w.t, os.Rename(source, w.base+"/away"), os.Mkdir(source, 0o755))
			w.file(source+"/.DS_Store", 6, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Files, plan.Folder)
			source, _ := w.entry(0)
			prepare(w)
			res, err := w.remove(t.Context())
			w.fails(err, "or their drive isn't mounted", source)
			if len(res.Gone) != 1 || len(res.Left) != 1 || res.Left[0].Move.Entry != "e0" || !res.Left[0].Begun || !errors.Is(res.Left[0].Err, ErrNoneThere) {
				t.Errorf("%+v", res)
			}
			w.has(map[string]int{"removing": 1, "done": 1})
		})
	}
}

// The recorded source folder shows that the drive is there, even without any original in it.
func TestRemove_ResumedWithOnlyTheFolder(t *testing.T) {
	t.Parallel()
	t.Run("killed", func(t *testing.T) {
		t.Parallel()
		w := copied(t, plan.Folder)
		source, _ := w.entry(0)
		w.dies("removed sub/b")
		must(t, os.Rename(source, w.base+"/away"))
		_, err := w.remove(t.Context())
		w.fails(err, "or their drive isn't mounted")
		must(t, os.Mkdir(source, 0o755))
		_, err = w.remove(t.Context())
		w.fails(err, "it was replaced")
		w.has(map[string]int{"removing": 1})
		must(t, os.Remove(source), os.Rename(w.base+"/away", source))
		if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 || exists(source) {
			t.Errorf("%+v, %v", res, err)
		}
		w.has(map[string]int{"done": 1})
	})
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		w := copied(t, plan.Folder)
		ctx, cancel := context.WithCancel(t.Context())
		w.on("removed sub/b", cancel)
		if _, err := w.remove(ctx); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		w.has(map[string]int{"removing": 1})
		if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 {
			t.Errorf("%+v, %v", res, err)
		}
		w.has(map[string]int{"done": 1})
	})
	t.Run("done not recorded", func(t *testing.T) {
		t.Parallel()
		w := copied(t, plan.Folder)
		source, _ := w.entry(0)
		w.file(source+"/new", 1, 0) // keeps the folder
		record := w.base + "/conf/moves.db"
		w.on("cleared", func() { must(t, os.Rename(record, record+"2")) })
		_, err := w.remove(t.Context())
		w.fails(err, "moves.db")
		must(t, os.Rename(record+"2", record))
		w.has(map[string]int{"removing": 1})
		if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 || !slices.Equal(res.Gone[0].Removed.Stayed, []string{"."}) {
			t.Errorf("%+v, %v", res, err)
		}
		w.remains("new")
		w.has(map[string]int{"done": 1})
	})
}

func TestRemove_ResumedWithoutItsRecord(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.dies("removed a")
	for _, path := range []string{w.data + "/moves.db", w.base + "/conf/moves.db", w.data + "/moves.lock", w.base + "/conf/moves.lock"} {
		w.on("reread sub/b", func() { must(t, os.Rename(path, path+"2")) })
		res, err := w.remove(t.Context())
		w.fails(err, "nothing was removed", path)
		if len(res.Left) != 1 || !res.Left[0].Begun {
			t.Errorf("the earlier run is forgotten: %+v", res)
		}
		w.remains("link sub/b")
		must(t, os.Rename(path+"2", path))
	}
	if _, err := w.remove(t.Context()); err != nil {
		t.Error(err)
	}
	w.has(map[string]int{"done": 1})
}

func TestRemove_StopsOnceBegun(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Folder)
	source, _ := w.entry(0)
	w.on("removed a", func() { rewrite(t, source+"/sub/b") })
	res, err := w.remove(t.Context())
	w.fails(err, "stopped after 2 of 3 files", "sub/b")
	if len(res.Gone) != 0 || len(res.Left) != 2 || res.Left[0].Removed.Files != 2 || !res.Left[0].Begun || res.Left[1].Begun || res.Left[1].Err != nil {
		t.Errorf("%+v", res)
	}
	w.remains("sub/b", allOfFolder)
	w.has(map[string]int{"removing": 1, "verified": 1})
	// The same is found before the removal goes on, so the other entry isn't held up.
	if res, err = w.remove(t.Context()); err == nil || len(res.Gone) != 1 {
		t.Errorf("again: %+v, %v", res, err)
	}
	w.remains("sub/b", "")
	w.has(map[string]int{"removing": 1, "done": 1})
}

func TestRemove_DoneNotRecorded(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Folder)
	record := w.base + "/conf/moves.db"
	w.on("cleared", func() { must(t, os.Rename(record, record+"2")) })
	res, err := w.remove(t.Context())
	w.fails(err, "moves.db")
	if second, _ := w.entry(1); len(res.Gone) != 0 || len(res.Left) != 2 || res.Left[0].Removed.Files != 3 || strings.Contains(err.Error(), second) {
		t.Errorf("%+v, %v", res, err)
	}
	must(t, os.Rename(record+"2", record))
	w.remains("", allOfFolder)
	w.has(map[string]int{"removing": 1, "verified": 1})
	_, err = w.remove(t.Context())
	w.fails(err, "or their drive isn't mounted")
	w.has(map[string]int{"removing": 1, "done": 1})
}

func TestRemove_DataDirChangesBetweenEntries(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Files, plan.Files, plan.Files)
	data := w.data
	w.on("cleared", func() {
		w.data += "2"
		w.config("")
		w.data = data
	})
	res, err := Remove(t.Context(), w.request(), w.code())
	w.fails(err, "data_dir in the config changed")
	if len(res.Gone) != 1 || len(res.Left) != 2 || strings.Count(err.Error(), "data_dir") != 1 {
		t.Errorf("%+v, %v", res, err)
	}
}

func TestRemove_Progress(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Files, plan.Files)
	source, _ := w.entry(1)
	rewrite(t, source+"/a")
	var got []string
	w.progress = func(p Progress) {
		if p.Bytes > 0 || p.Phase == Started { // the end of each file adds nothing
			got = append(got, fmt.Sprint(filepath.Base(p.Entry.Source), " ", p.Entry.Logical, " ", p.Phase, " ", p.Bytes))
		}
	}
	if res, err := w.remove(t.Context()); err == nil || len(res.Gone) != 2 {
		t.Errorf("%+v, %v", res, err)
	}
	got = slices.Compact(got)
	// The link of the folder counts in its size, but isn't read.
	want := []string{"0 3 0 0", "0 3 2 1", "0 3 2 2", "0 3 4 1", "0 3 4 2", "0 3 5 3", "1 3 0 0",
		"2 3 0 0", "2 3 2 1", "2 3 2 2", "2 3 2 3", "2 3 4 1", "2 3 4 2", "2 3 4 3", "2 3 5 3"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestRemove_Cancelled(t *testing.T) {
	t.Parallel()
	for step, states := range map[string]map[string]int{"reread a": {"verified": 2}, "removing": {"removing": 1, "verified": 1}, "cleared": {"done": 1, "verified": 1}} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder, plan.Folder)
			ctx, cancel := context.WithCancel(t.Context())
			w.on(step, cancel)
			res, err := w.remove(ctx)
			if !errors.Is(err, context.Canceled) || len(res.Gone)+len(res.Left) != 2 || strings.Count(err.Error(), "canceled") != 1 || res.Left[0].Begun != (step == "removing") {
				t.Errorf("%+v, %v", res, err)
			}
			w.has(states)
		})
	}
}

// An entry whose originals are going or gone doesn't keep the rest of its plan from being copied.
func TestRemove_OtherEntryIsCopiedLater(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	folder := slices.IndexFunc(w.request().File.Entries(), func(e plan.Entry) bool { return e.Kind == plan.Folder })
	w.skip = w.request().File.Entries()[folder].ID
	if _, err := w.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.skip = ""
	w.dies("removed clip")
	w.originals = snapshot(t, w.home)
	checked, err := w.check()
	if err != nil || len(checked.Before) != 1 || len(checked.Plan.Entries) != 1 {
		t.Fatalf("%+v, %v", checked, err)
	}
	res, err := w.run(t.Context())
	if err != nil || len(res.Before) != 1 || len(res.Copied) != 1 || res.Copied[0].Kind != plan.Folder {
		t.Errorf("%+v, %v", res, err)
	}
	w.has(map[string]int{"removing": 1, "verified": 1})
	if w.code() == checked.RemovalCode {
		t.Error("the removal code didn't change with another copy")
	}
}

// Two empty UUIDs are only equal for a drive that reports none, not if the system can't read them.
func TestUnknownUUID_IsNotTheSameDrive(t *testing.T) {
	t.Parallel()
	const want = "can't tell which drive"
	w := newWorld(t, plan.Folder)
	w.noUUID()
	must1(w.run(t.Context()))
	w.volume.UUIDUnknown = true

	res, err := w.remove(t.Context())
	w.fails(err, want)
	if len(res.Gone) != 0 || len(res.Left) != 1 || res.Left[0].Begun || !exists(w.old+"/film") {
		t.Errorf("%+v", res)
	}
	audited := must1(w.audit(t.Context(), nil))
	if len(audited.Away) != 1 {
		t.Fatalf("%+v", audited)
	}
	w.fails(audited.Away[0].Err, want)
	removable := func() string {
		return fmt.Sprint(Checked{Removable: []moves.Move{audited.Moves[0].Move}}.Removals(w.home, w.lookup))
	}
	if lines := removable(); !strings.Contains(lines, want) || strings.Contains(lines, "The drive with this copy isn't") {
		t.Error(lines)
	}

	w.volume.UUIDUnknown = false
	if lines := removable(); strings.Contains(lines, want) || strings.Contains(lines, "The drive with this copy isn't") {
		t.Error(lines)
	}
	if res, err := w.remove(t.Context()); err != nil || len(res.Gone) != 1 || exists(w.old+"/film") {
		t.Errorf("%+v, %v", res, err)
	}
}
