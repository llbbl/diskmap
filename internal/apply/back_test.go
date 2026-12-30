package apply

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// back checks the only move, and that this changes nothing. The locks of the runs before it go first, or else it
// wouldn't show if the check made them.
func (w *world) back(volume func(string) (mount.Volume, error)) Back {
	w.t.Helper()
	for _, dir := range []string{w.data, w.base + "/conf"} {
		if err := os.Remove(dir + "/moves.lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
			w.t.Fatal(err)
		}
	}
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	id := must1(moves.Read(w.data, cfg.Path)).Moves[0].ID
	before := snapshot(w.t, w.base)
	b, err := CheckBack(w.t.Context(), cfg, volume, id)
	must(w.t, err)
	equal(w.t, "files before the check", before, snapshot(w.t, w.base))
	return b
}

func (b Back) codes() string { return codesOf(b.Obstacles) }

func codesOf(list []Obstacle) string {
	var codes []string
	for _, o := range list {
		codes = append(codes, o.Code)
	}
	return strings.Join(codes, " ")
}

func TestBack(t *testing.T) {
	t.Parallel()
	const protect = "one_filesystem = true\n[protect]\npaths = "
	type change func(w *world, id, source, copy string)
	done := func(w *world, id, source, _ string) {
		w.change(id, moves.Removing, moves.Done)
		must(w.t, os.RemoveAll(source))
	}
	files := func(w *world, id, source, _ string) { // like a removal, which leaves the folder and what isn't recorded
		w.change(id, moves.Removing, moves.Done)
		must(w.t, os.Remove(source+"/a"), os.Remove(source+"/b"), os.Remove(source+"/.DS_Store"))
	}
	for name, tc := range map[string]struct {
		kind  plan.Kind
		do    []change
		codes string
		says  []string
	}{
		"folder":                               {plan.Folder, []change{done}, "", nil},
		"files":                                {plan.Files, []change{files}, "", nil},
		"extra files in the archive":           {plan.Folder, []change{done, func(w *world, _, _, copy string) { w.file(copy+"/extra", 1, 1) }}, "", nil},
		"verified, and the originals are gone": {plan.Folder, []change{func(w *world, _, source, _ string) { must(w.t, os.RemoveAll(source)) }}, "", nil},
		"removing, and the folder is gone": {plan.Folder, []change{func(w *world, id, source, _ string) {
			w.change(id, moves.Removing)
			must(w.t, os.RemoveAll(source))
		}}, "", nil},

		"failed":                                   {plan.Folder, []change{func(w *world, id, _, _ string) { w.change(id, moves.Failed) }}, BackNotCopied, []string{`state is "failed"`}},
		"verified, and the originals are there":    {plan.Folder, nil, BackTaken, []string{"/home/0\" is there already", "hasn't removed the originals"}},
		"verified, and the single files are there": {plan.Files, nil, BackTaken, []string{"/home/0/.DS_Store\" is there already", "hasn't removed the originals"}},
		"partly removed": {plan.Folder, []change{func(w *world, id, source, _ string) {
			w.change(id, moves.Removing)
			must(w.t, os.Remove(source+"/a"))
		}}, BackTaken, []string{"The removal of the originals began", "again with --remove and that code"}},
		"partly removed, and the copy misses a file": {plan.Folder, []change{func(w *world, id, source, copy string) {
			w.change(id, moves.Removing)
			must(w.t, os.Remove(source+"/a"), os.Remove(copy+"/a"))
		}}, BackDiffers + " " + BackTaken, []string{"Keep them, because the archived copy can't be relied on now"}},
		"something else is there": {plan.Folder, []change{done, func(w *world, _, source, _ string) { must(w.t, os.Mkdir(source, 0o755)) }},
			BackTaken, []string{"/home/0\" is there already", "Rename or move what is there"}},
		"a link that leads nowhere is there": {plan.Folder, []change{done, func(w *world, _, source, _ string) { must(w.t, os.Symlink("gone", source)) }},
			BackTaken, nil},
		"one file has the name of a recorded one in another case": {plan.Files, []change{files, func(w *world, _, source, _ string) { w.file(source+"/B", 1, 1) }},
			BackTaken, []string{`" is there already`}},
		"parent missing": {plan.Folder, []change{done, func(w *world, _, _, _ string) { must(w.t, os.Rename(w.home, w.base+"/away")) }},
			BackNoParent, []string{"/home\", which the originals were in, isn't there", "on a drive that isn't connected", "never makes this folder"}},
		"folder of single files missing": {plan.Files, []change{done}, BackNoParent, []string{"/home/0\", which", "you can make an empty one there yourself"}},
		"parent is a link": {plan.Folder, []change{done, func(w *world, _, _, _ string) {
			must(w.t, os.Rename(w.home, w.base+"/away"), os.Symlink("away", w.home))
		}}, BackNoParent, []string{"is now a link or a file"}},
		"link higher up": {plan.Files, []change{files, func(w *world, _, _, _ string) {
			must(w.t, os.Rename(w.home, w.base+"/away"), os.Symlink("away", w.home))
		}}, BackNoParent, []string{"/home\", on the way to the original place, is now a link"}},
		"parent read-only": {plan.Folder, []change{done, func(w *world, _, _, _ string) { must(w.t, os.Chmod(w.home, 0o555)) }},
			BackReadOnly, []string{"/home\" can't be written to: permission denied"}},
		"folder of single files read-only": {plan.Files, []change{files, func(w *world, _, source, _ string) { must(w.t, os.Chmod(source, 0o555)) }},
			BackReadOnly, []string{"/home/0\" can't be written to"}},
		"folder above that of single files read-only": {plan.Files, []change{files, func(w *world, _, _, _ string) { must(w.t, os.Chmod(w.home, 0o555)) }},
			BackReadOnly, []string{"/home\" can't be written to"}},
		"record files contradict each other": {plan.Folder, []change{done, func(w *world, _, _, _ string) {
			w.sql(w.base+"/conf/moves.db", "UPDATE moves SET verified_at = verified_at + 1")
		}}, BackRecord, []string{"contradict each other"}},

		"no drive":      {plan.Folder, []change{done, func(w *world, _, _, _ string) { w.volume.Mounted = false }}, BackDrive, []string{"no drive is mounted"}},
		"another drive": {plan.Folder, []change{done, func(w *world, _, _, _ string) { w.volume.UUID = "U-2" }}, BackDrive, []string{"another drive is mounted"}},
		"unknown drive": {plan.Folder, []change{done, func(w *world, _, _, _ string) { w.volume.UUIDUnknown = true }}, BackDrive, []string{"can't tell which drive is mounted", "Connecting a drive again doesn't change that"}},
		"copy missing": {plan.Folder, []change{done, func(w *world, _, _, copy string) { must(w.t, os.RemoveAll(copy)) }}, BackNoCopy,
			[]string{"None of the recorded files is in", "renamed or moved"}},
		"file missing": {plan.Folder, []change{done, func(w *world, _, _, copy string) { must(w.t, os.Remove(copy+"/a")) }}, BackDiffers,
			[]string{`missing: "a".`, "run: diskmap audit "}},
		"other size": {plan.Files, []change{files, func(w *world, _, _, copy string) { must(w.t, os.Truncate(copy+"/a", 5)) }}, BackDiffers, []string{`changed: "a".`}},
		"other time": {plan.Folder, []change{done, func(w *world, _, _, copy string) { later(w.t, copy+"/sub/b", 1e12) }}, BackDiffers,
			[]string{`changed: "sub/b".`, "If only times differ, diskmap audit --full ", "copied back by hand"}},
		"other kind": {plan.Folder, []change{done, func(w *world, _, _, copy string) {
			must(w.t, os.RemoveAll(copy+"/sub"), os.WriteFile(copy+"/sub", nil, 0o600), os.Remove(copy+"/link"), os.Symlink("sub", copy+"/link"))
		}}, BackDiffers, []string{`changed: "sub", "sub/b"; link points elsewhere: "link".`}},
		"copy interrupted": {plan.Folder, []change{func(w *world, id, source, copy string) {
			must(w.t, os.RemoveAll(source), os.RemoveAll(copy), os.MkdirAll(w.drive+"/.diskmap-staging/"+id, 0o700))
		}}, BackNoCopy, []string{"so keep that folder", "Run diskmap apply on its plan and approve it"}},
		"staging folder after a removal": {plan.Folder, []change{done, func(w *world, id, _, copy string) {
			must(w.t, os.RemoveAll(copy), os.MkdirAll(w.drive+"/.diskmap-staging/"+id, 0o700))
		}}, BackNoCopy, []string{"so keep that folder", "can't finish it after a removal or a copy back began"}},

		"not enough room": {plan.Folder, []change{done, func(w *world, _, _, _ string) { w.volume.Free = plan.Margin + 1 }}, BackNoRoom,
			[]string{"it needs at least 3 B, and 1.0 GiB must be left"}},
		"just enough room": {plan.Folder, []change{done, func(w *world, _, _, _ string) { w.volume.Free = plan.Margin + 3 }}, "", nil},
		"original place protected": {plan.Folder, []change{done, func(w *world, _, source, _ string) { w.config(protect + `["` + source + `/sub"]`) }},
			BackProtected, []string{"the config protects"}},
		"staging folder protected": {plan.Files, []change{files, func(w *world, _, _, _ string) { w.config(protect + `["` + w.home + `/.diskmap-staging"]`) }},
			BackProtected, []string{"copies are made in"}},
		"everything at once": {plan.Folder, []change{func(w *world, _, _, copy string) {
			must(w.t, os.Remove(copy+"/a"))
			w.volume.Free = 0
		}}, "copy-differs original-place-taken not-enough-room", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, tc.kind)
			w.volume.Free, w.volume.MountPoint = 100<<30, "/mnt/home"
			id := must1(moves.Read(w.data, w.base+"/conf/config.toml")).Moves[0].ID
			source, copy := w.entry(0)
			for _, do := range tc.do {
				do(w, id, source, copy)
			}
			t.Cleanup(func() { _, _ = os.Chmod(w.home, 0o700), os.Chmod(source, 0o700) })
			b := w.back(w.lookup)
			if got := b.codes(); got != tc.codes {
				t.Fatalf("got %q, want %q: %+v", got, tc.codes, b.Obstacles)
			}
			said := ""
			for _, l := range b.Lines(w.home) {
				said += l.Text + "\n"
			}
			for _, want := range tc.says {
				if !strings.Contains(said, want) {
					t.Errorf("%q is not in\n%s", want, said)
				}
			}
			if !strings.HasSuffix(said, "\nThis check changed nothing.\n") || strings.Contains(said, "\nApproval code: "+b.Code+"\n") != (tc.codes == "") {
				t.Errorf("said\n%s", said)
			}
			if (len(b.Code) == 12 && b.Next == RunCopy) != (tc.codes == "") || tc.codes != "" && b.Next+b.Code != "" {
				t.Errorf("next %q, code %q", b.Next, b.Code)
			}
		})
	}
}

func TestBack_CopyNotFinished(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.begin(w.drive, "U-1", "p", "x")
	if b := w.back(w.lookup); b.codes() != BackNotCopied || b.Move.State != moves.Copying {
		t.Errorf("%+v", b)
	}
}

func TestBack_AnotherDriveWithoutUUID(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.UUID, w.volume.Free = "", 100<<30
	_, copy := w.moved("x", "", "a")
	must(t, os.RemoveAll(w.home+"/x"), os.RemoveAll(copy))
	if b := w.back(w.lookup); b.codes() != BackNoCopy || !strings.HasPrefix(b.Obstacles[0].Advice, "The drive has no UUID") {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_ListUnusable(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Files)
	w.volume.Free = 100 << 30
	for _, path := range []string{w.data, w.base + "/conf"} {
		w.sql(path+"/moves.db", "DELETE FROM files")
	}
	if b := w.back(w.lookup); b.codes() != BackRecord {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_OriginalPlaceUnreadable(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.Free = 100 << 30
	source, _ := w.entry(0)
	must(t, os.RemoveAll(source), os.Chmod(w.home, 0))
	t.Cleanup(func() { _ = os.Chmod(w.home, 0o700) })
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	id := must1(moves.Read(w.data, cfg.Path)).Moves[0].ID
	b, err := CheckBack(t.Context(), cfg, w.lookup, id)
	if must(t, err); !strings.Contains(b.codes(), BackUnchecked) {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_FolderInTheCopyUnreadable(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.Free = 100 << 30
	source, copy := w.entry(0)
	must(t, os.RemoveAll(source), os.Chmod(copy+"/sub", 0))
	t.Cleanup(func() { _ = os.Chmod(copy+"/sub", 0o700) })
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	b, err := CheckBack(t.Context(), cfg, w.lookup, must1(moves.Read(w.data, cfg.Path)).Moves[0].ID)
	if must(t, err); b.codes() != BackDiffers || !strings.Contains(b.Obstacles[0].Reason, `can't be read: "sub/b"`) {
		t.Errorf("%+v", b.Obstacles)
	}
}

func TestBack_FinderFileLeftByARemoval(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Files)
	w.volume.Free = 100 << 30
	source, _ := w.entry(0)
	w.file(source+"/.DS_Store", 9, 0)
	_, err := w.remove(t.Context())
	must(t, err)
	if w.has(map[string]int{"done": 1}); !exists(source + "/.DS_Store") {
		t.Fatal("the removal didn't leave the file of Finder")
	}
	b := w.back(w.lookup)
	if b.codes() != "" || codesOf(b.Warnings) != BackFinder || !strings.HasPrefix(b.Warnings[0].Reason, strconv.Quote(source+"/.DS_Store")+" is there already") {
		t.Errorf("%+v", b)
	}
}

// recordAs records the only move once more, as if its originals had been elsewhere.
func (w *world) recordAs(change func(m *moves.Move, f *moves.File)) {
	w.t.Helper()
	conf := w.base + "/conf/config.toml"
	m := must1(moves.Read(w.data, conf)).Moves[0]
	files := must1(moves.ReadFiles(w.data, conf, m))
	for i := range files {
		change(&m, &files[i])
	}
	r := must1(moves.Open(w.data, conf))
	id := must1(r.Begin(m))
	must(w.t, r.Verify(id, files), r.Close())
}

func TestBack_OriginalsOnAnotherVolume(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.Free = 100 << 30
	source, _ := w.entry(0)
	must(t, os.RemoveAll(source))
	w.recordAs(func(_ *moves.Move, f *moves.File) { f.Dev++ })
	b := w.back(w.lookup)
	if b.codes() != "" || codesOf(b.Warnings) != BackVolume {
		t.Fatalf("%+v", b)
	}
	said := ""
	for _, l := range b.Lines(w.home) {
		said += l.Text + "\n"
	}
	if !strings.Contains(said, "\nWarning: "+strconv.Quote(w.home)+" isn't on the volume") || !strings.Contains(said, "\nApart from that warning about the volume, nothing is") {
		t.Errorf("said\n%s", said)
	}
}

// /dev is on another volume than /, on each system. It is only looked at.
func TestBack_TopFolderOfAVolume(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Files)
	w.recordAs(func(m *moves.Move, _ *moves.File) { m.Source = "/dev" })
	if b := w.back(w.lookup); b.codes() != BackTop {
		t.Errorf("%+v", b.Obstacles)
	}
}

// It replaces what the parallel tests use too, so it isn't parallel.
func TestBack_InTheCloud(t *testing.T) {
	for name, kind := range map[string]plan.Kind{"home": plan.Files, "home/0": plan.Folder} {
		w := copied(t, kind)
		cloud := must1(os.Lstat(w.base + "/" + name)).Sys().(*syscall.Stat_t).Ino
		replace(t, &placeholder, func(st *unix.Stat_t) bool { return st.Ino == cloud })
		looked := false
		b := w.back(func(root string) (mount.Volume, error) {
			looked = true
			return w.lookup(root)
		})
		if b.codes() != BackUnchecked || looked || !strings.Contains(b.Obstacles[0].Reason, "/"+name+`" is in the cloud`) {
			t.Errorf("%s: %+v, went on: %t", name, b.Obstacles, looked)
		}
	}
}

func TestBack_UnknownIDAndStop(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	cfg := must1(config.LoadFile(w.base + "/conf/config.toml"))
	for _, id := range []string{"", "OTHER"} {
		_, err := CheckBack(t.Context(), cfg, w.lookup, id)
		w.fails(err, `the record has no move "`+id+`". To list the moves with their IDs, run: diskmap moves`)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := CheckBack(ctx, cfg, w.lookup, must1(moves.Read(w.data, cfg.Path)).Moves[0].ID); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestBack_NotKept(t *testing.T) {
	t.Parallel()
	got := notKept([]moves.File{{Lost: "org.example.b, permissions"}, {}, {Lost: "owner, creation time, flags 0x2"}, {Lost: "ACL, org.example.b"}})
	if want := []string{"ACL", "flags 0x2", "org.example.b"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
