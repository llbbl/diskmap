package apply

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// audit checks that an audit changes and creates nothing. The locks and journals of the runs before it go first, or
// else it wouldn't show if the audit made them.
func (w *world) audit(ctx context.Context, change func(*AuditRequest)) (AuditResult, error) {
	w.t.Helper()
	for _, dir := range []string{w.data, w.base + "/conf"} {
		for _, name := range []string{"/moves.lock", "/moves.db-journal"} {
			if err := os.Remove(dir + name); err != nil && !errors.Is(err, os.ErrNotExist) {
				w.t.Fatal(err)
			}
		}
	}
	req := AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup}
	if change != nil {
		change(&req)
	}
	before := snapshot(w.t, w.base)
	res, err := Audit(ctx, req)
	equal(w.t, "files before the audit", before, snapshot(w.t, w.base))
	return res, err
}

// audited returns what an audit without notes says about the only move.
func (w *world) audited() Audited {
	w.t.Helper()
	res, err := w.audit(w.t.Context(), nil)
	must(w.t, err)
	if len(res.Moves) != 1 || len(res.Away) != 0 || len(res.Notes) != 0 {
		w.t.Fatalf("%+v", res)
	}
	return res.Moves[0]
}

// found leaves out what is empty.
func (a Audited) found() string {
	s := fmt.Sprint("intact ", a.Intact)
	for _, c := range []struct {
		name  string
		paths []string
	}{{"missing", a.Missing}, {"changed", a.Changed}, {"elsewhere", a.Elsewhere}, {"retimed", a.Retimed}} {
		if len(c.paths) > 0 {
			s += fmt.Sprint(", ", c.name, " ", c.paths)
		}
	}
	for _, u := range a.Unreadable {
		s += fmt.Sprint(", unreadable ", u.Path)
	}
	return s
}

func (w *world) sql(path, query string) {
	w.t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	must(w.t, err)
	_, err = db.Exec(query)
	must(w.t, err, db.Close())
}

func (w *world) change(id string, states ...moves.State) {
	w.t.Helper()
	r, err := moves.Open(w.data, w.base+"/conf/config.toml")
	must(w.t, err)
	for _, s := range states {
		must(w.t, r.Change(id, s))
	}
	must(w.t, r.Close())
}

// relink makes a link with the time of the one it replaces.
func relink(t *testing.T, path, target string) {
	t.Helper()
	at := unix.NsecToTimespec(must1(os.Lstat(path)).ModTime().UnixNano())
	must(t, os.Remove(path), os.Symlink(target, path), unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW))
}

func later(t *testing.T, path string, by time.Duration) {
	t.Helper()
	at := must1(os.Stat(path)).ModTime().Add(by)
	must(t, os.Chtimes(path, at, at))
}

func TestAudit_Files(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind   plan.Kind
		change func(t *testing.T, copy string)
		want   string
	}{
		"nothing": {plan.Folder, func(*testing.T, string) {}, "intact 2"},
		"file missing": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Remove(copy+"/sub/b"))
		}, "intact 1, missing [sub/b]"},
		"target of a link missing": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Remove(copy+"/a"))
		}, "intact 1, missing [a]"},
		"all missing": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.RemoveAll(copy))
		}, "intact 0, missing [. a link sub sub/b]"},
		"other size": {plan.Folder, func(t *testing.T, copy string) {
			at := must1(os.Stat(copy + "/a")).ModTime()
			must(t, os.WriteFile(copy+"/a", []byte("xx"), 0o600), os.Chtimes(copy+"/a", at, at))
		}, "intact 1, changed [a]"},
		"other time": {plan.Folder, func(t *testing.T, copy string) {
			later(t, copy+"/a", transfer.Tolerance+time.Second)
		}, "intact 1, changed [a]"},
		"time within the tolerance": {plan.Folder, func(t *testing.T, copy string) {
			later(t, copy+"/a", transfer.Tolerance/2)
		}, "intact 2"},
		"not opened": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Chmod(copy+"/a", 0))
		}, "intact 2"},
		"link missing": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Remove(copy+"/link"))
		}, "intact 2, missing [link]"},
		"link to another file": {plan.Folder, func(t *testing.T, copy string) {
			relink(t, copy+"/link", "sub/b")
		}, "intact 2, elsewhere [link]"},
		"link to nothing": {plan.Folder, func(t *testing.T, copy string) {
			relink(t, copy+"/link", "/mnt/archive/gone")
		}, "intact 2, elsewhere [link]"},
		"link with another time": {plan.Folder, func(t *testing.T, copy string) {
			at := []unix.Timespec{{Sec: 1}, {Sec: 1}}
			must(t, unix.UtimesNanoAt(unix.AT_FDCWD, copy+"/link", at, unix.AT_SYMLINK_NOFOLLOW))
		}, "intact 2, changed [link]"},
		"file for a link": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Remove(copy+"/link"), os.WriteFile(copy+"/link", []byte("a"), 0o600))
		}, "intact 2, changed [link]"},
		"link to a folder that matches": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Rename(copy+"/sub", copy+"/moved"), os.Symlink("moved", copy+"/sub"))
		}, "intact 1, changed [sub sub/b]"},
		"single files": {plan.Files, func(*testing.T, string) {}, "intact 3"},
		"Finder file missing": {plan.Files, func(t *testing.T, copy string) {
			must(t, os.Remove(copy+"/.DS_Store"))
		}, "intact 2"},
		"single files behind a link": {plan.Files, func(t *testing.T, copy string) {
			must(t, os.Rename(copy, copy+"moved"), os.Symlink(filepath.Base(copy)+"moved", copy))
		}, "intact 0, changed [.DS_Store a b]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, tc.kind)
			_, target := w.entry(0)
			tc.change(t, target)
			a := w.audited()
			if got := a.found(); got != tc.want || a.NoList != nil || a.Staging != "" || a.Away || a.Unproven {
				t.Errorf("got %q, want %q: %+v", got, tc.want, a)
			}
		})
	}
}

// moved records and copies a folder with these files, and makes those that are missing with one byte. It returns the ID
// of the move and where the copy is.
func (w *world) moved(target, uuid string, files ...string) (id, copy string) {
	w.t.Helper()
	source, copy, bytes := w.home+"/x", w.drive+"/"+target, int64(0)
	for _, f := range files {
		if !exists(source + "/" + f) {
			w.file(source+"/"+f, 1, 700)
		}
		bytes += must1(os.Lstat(source + "/" + f)).Size()
	}
	must(w.t, os.MkdirAll(filepath.Dir(copy), 0o755))
	r := must1(moves.Open(w.data, w.base+"/conf/config.toml"))
	m := moves.Move{Plan: "p", Entry: "x", Source: source, DestinationName: "nas", Root: w.drive, Destination: copy,
		VolumeUUID: uuid, Kind: plan.Folder, Files: int64(len(files)), Bytes: bytes}
	m.ID = must1(r.Begin(m))
	var st unix.Stat_t
	must(w.t, unix.Lstat(w.drive, &st))
	job := w.request().jobOf(m, uint64(st.Dev), st.Ino)
	list, err := transfer.Copy(w.t.Context(), job)
	must(w.t, err, r.Verify(m.ID, list), transfer.Publish(job), transfer.Discard(job), r.Close())
	return m.ID, copy
}

// one audits a single move of several.
func (w *world) one(id string) Audited {
	w.t.Helper()
	res, err := w.audit(w.t.Context(), func(req *AuditRequest) { req.Move = id })
	must(w.t, err)
	if len(res.Moves) != 1 || len(res.Away) != 0 {
		w.t.Fatalf("%+v", res)
	}
	return res.Moves[0]
}

func TestAudit_FolderReplaced(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	id, copy := w.moved("x", "U-1", "(1) photo", "#", "+", "z") // the first three sort before "."
	if got := w.one(id).found(); got != "intact 4" {
		t.Fatal(got)
	}
	must(t, os.Rename(copy, w.drive+"/renamed"))
	for name, put := range map[string]func() error{
		"link to the renamed folder": func() error { return os.Symlink("renamed", copy) },
		"link that leaves the drive": func() error { return os.Symlink(w.home+"/x", copy) },
		"file":                       func() error { return os.WriteFile(copy, nil, 0o600) },
	} {
		must(t, put())
		if got := w.one(id).found(); got != "intact 0, changed [# (1) photo + . z]" {
			t.Errorf("%s: %s", name, got)
		}
		must(t, os.Remove(copy))
	}
}

func TestAudit_BelowAReplacedFolder(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	id, copy := w.moved("x", "U-1", "sub/deep/z")
	must(t, os.Rename(copy+"/sub", copy+"/renamed"), os.Symlink("renamed", copy+"/sub"))
	if got := w.one(id).found(); got != "intact 0, changed [sub sub/deep sub/deep/z]" {
		t.Error(got)
	}
}

func TestAudit_Unreadable(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ dir, want string }{
		"folder of the copy": {"/up/x/sub", "intact 1, unreadable sub/b"},
		"parent":             {"/up", "intact 0, unreadable ., unreadable a, unreadable sub, unreadable sub/b"},
		"root":               {"", "intact 0, unreadable ., unreadable a, unreadable sub, unreadable sub/b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			id, _ := w.moved("up/x", "U-1", "a", "sub/b")
			dir := w.drive + tc.dir
			before := snapshot(t, w.base)
			must(t, os.Chmod(dir, 0)) // the snapshot can't read it either
			res, err := Audit(t.Context(), AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup, Move: id})
			must(t, os.Chmod(dir, 0o755), err)
			after := snapshot(t, w.base)
			delete(before, dir)
			delete(after, dir)
			equal(t, "files before the audit", before, after)
			if a := res.Moves[0]; a.found() != tc.want || !errors.Is(a.Unreadable[0].Err, os.ErrPermission) || len(res.Away) != 0 {
				t.Errorf("%+v", res)
			}
		})
	}
}

func TestAudit_DriveWithoutUUID(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		uuid     string
		change   func(w *world, id, copy string)
		unproven bool
	}{
		"nothing missing": {"", func(*world, string, string) {}, false},
		"another drive":   {"", func(w *world, _, copy string) { must(w.t, os.RemoveAll(copy)) }, true},
		"another drive with the same folder": {"", func(w *world, _, copy string) {
			must(w.t, os.Remove(copy+"/a"), os.Remove(copy+"/b"))
		}, true}, // and a file of Finder
		"another file is there": {"", func(w *world, _, copy string) { must(w.t, os.Remove(copy+"/a")) }, false},
		"staging folder of the move": {"", func(w *world, id, copy string) {
			must(w.t, os.RemoveAll(copy), os.MkdirAll(w.drive+"/.diskmap-staging/"+id, 0o700))
		}, false},
		"UUID": {"U-1", func(w *world, _, copy string) { must(w.t, os.RemoveAll(copy)) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			w.volume.UUID = tc.uuid
			id, copy := w.moved("x", tc.uuid, "a", "b", ".DS_Store")
			tc.change(w, id, copy)
			if a := w.one(id); a.Unproven != tc.unproven {
				t.Errorf("%+v", a)
			}
		})
	}
}

func TestAudit_NoStaging(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(w *world, staging string){
		"file in place of the folder": func(w *world, staging string) {
			must(w.t, os.RemoveAll(staging), os.WriteFile(staging, nil, 0o600))
		},
		"file in place of all of them": func(w *world, staging string) {
			must(w.t, os.RemoveAll(filepath.Dir(staging)), os.WriteFile(filepath.Dir(staging), nil, 0o600))
		},
		"link that leaves the drive": func(w *world, staging string) {
			must(w.t, os.Rename(filepath.Dir(staging), w.base+"/other"), os.Symlink(w.base+"/other", filepath.Dir(staging)))
		},
		"unreadable": func(w *world, staging string) { must(w.t, os.Chmod(filepath.Dir(staging), 0)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			staging := w.begin(w.drive, "U-1", "p", "x")
			id := filepath.Base(staging)
			if a := w.one(id); a.Staging != staging {
				t.Fatalf("%+v", a)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(staging), 0o700) })
			change(w, staging)
			res, err := Audit(t.Context(), AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup, Move: id})
			must(t, err)
			if a := res.Moves[0]; a.Staging != "" || a.Away {
				t.Errorf("%+v", a)
			}
		})
	}
}

func TestAudit_IDThatLeadsOut(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	id := filepath.Base(w.begin(w.drive, "U-1", "p", "x"))
	must(t, os.Mkdir(w.drive+"/mine", 0o755))
	for _, bad := range []string{"../../home", "../mine", "."} {
		for _, dir := range []string{w.data, w.base + "/conf"} {
			w.sql(dir+"/moves.db", fmt.Sprintf("UPDATE moves SET id = '%s' WHERE id = '%s'", bad, id))
		}
		id = bad
		a := w.one(id)
		if a.Staging != "" {
			t.Errorf("%q: %+v", bad, a)
		}
		w.fails(a.NoList, "can't be the ID")
	}
}

func TestAudit_States(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		states []moves.State
		want   string
	}{
		"verified": {nil, "intact 1, missing [a]"},
		"removing": {[]moves.State{moves.Removing}, "intact 1, missing [a]"},
		"done":     {[]moves.State{moves.Removing, moves.Done}, "intact 1, missing [a]"},
		"failed":   {[]moves.State{moves.Failed}, "intact 0"}, // its copy was given up, so nothing is missing
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			_, target := w.entry(0)
			must(t, os.Remove(target+"/a"))
			w.change(w.audited().Move.ID, tc.states...)
			if a := w.audited(); a.found() != tc.want || a.Move.State.String() != name || a.NoList != nil {
				t.Errorf("%+v", a)
			}
		})
	}
}

// source is like found, for the originals.
func (a Audited) source() string {
	s := fmt.Sprint("kept ", a.Kept)
	for _, c := range []struct {
		name  string
		paths []string
	}{{"gone", a.Gone}, {"altered", a.Altered}, {"lost", a.Lost()}} {
		if len(c.paths) > 0 {
			s += fmt.Sprint(", ", c.name, " ", c.paths)
		}
	}
	for _, u := range a.Unseen {
		s += fmt.Sprint(", unseen ", u.Path)
	}
	return s
}

func TestAudit_Originals(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind   plan.Kind
		change func(t *testing.T, source, copy string)
		want   string
	}{
		"intact":       {plan.Folder, func(*testing.T, string, string) {}, "kept 3"},
		"single files": {plan.Files, func(*testing.T, string, string) {}, "kept 2"},
		"added": {plan.Folder, func(t *testing.T, source, _ string) {
			must(t, os.WriteFile(source+"/mine", nil, 0o600), os.WriteFile(source+"/sub/mine", nil, 0o600))
		}, "kept 3"},
		"other contents with the old time": {plan.Folder, func(t *testing.T, source, _ string) { rewrite(t, source+"/a") }, "kept 2, altered [a]"},
		"replaced by its twin":             {plan.Folder, func(t *testing.T, source, _ string) { swap(t, source+"/a") }, "kept 2, altered [a]"},
		"other permissions":                {plan.Folder, func(t *testing.T, source, _ string) { must(t, os.Chmod(source+"/a", 0)) }, "kept 2, altered [a]"},
		"link to another file":             {plan.Folder, func(t *testing.T, source, _ string) { relink(t, source+"/link", "sub/b") }, "kept 2, altered [link]"},
		"part gone": {plan.Folder, func(t *testing.T, source, _ string) {
			must(t, os.Remove(source+"/a"), os.Remove(source+"/link"))
		}, "kept 1, gone [a link]"},
		"all gone":              {plan.Folder, func(t *testing.T, source, _ string) { must(t, os.RemoveAll(source)) }, "kept 0, gone [a link sub/b]"},
		"all single files gone": {plan.Files, func(t *testing.T, source, _ string) { must(t, os.RemoveAll(source)) }, "kept 0, gone [a b]"},
		"behind a link": {plan.Folder, func(t *testing.T, source, _ string) {
			must(t, os.Rename(source+"/sub", source+"/moved"), os.Symlink("moved", source+"/sub"))
		}, "kept 2, gone [sub/b]"},
		"below a file": {plan.Folder, func(t *testing.T, source, _ string) {
			must(t, os.RemoveAll(source+"/sub"), os.WriteFile(source+"/sub", nil, 0o600))
		}, "kept 2, gone [sub/b]"},
		"gone, and the copy misses one": {plan.Folder, func(t *testing.T, source, copy string) {
			must(t, os.RemoveAll(source), os.Remove(copy+"/a"))
		}, "kept 0, gone [a link sub/b], lost [a]"},
		"gone, and the copy changed": {plan.Folder, func(t *testing.T, source, copy string) {
			must(t, os.RemoveAll(source), os.Truncate(copy+"/sub/b", 0))
			relink(t, copy+"/link", "sub/b")
		}, "kept 0, gone [a link sub/b], lost [link sub/b]"},
		"another one is missing in the copy": {plan.Folder, func(t *testing.T, source, copy string) {
			must(t, os.Remove(source+"/a"), os.Remove(copy+"/sub/b"))
		}, "kept 2, gone [a]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, tc.kind)
			source, target := w.entry(0)
			tc.change(t, source, target)
			if got := w.audited().source(); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// After a removal that stopped, the names that are left of a hard link have another change time.
func TestAudit_OriginalsWithHardLinks(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.file(w.home+"/x/a", 1, 700)
	must(t, os.Link(w.home+"/x/a", w.home+"/x/b"), os.Link(w.home+"/x/a", w.home+"/x/c"))
	id, _ := w.moved("x", "U-1", "a", "b", "c")
	w.change(id, moves.Removing)
	must(t, os.Remove(w.home+"/x/a"))
	if got := w.one(id).source(); got != "kept 2, gone [a]" {
		t.Error(got)
	}
	must(t, os.Link(w.home+"/x/b", w.home+"/x/other"))
	if got := w.one(id).source(); got != "kept 0, gone [a], altered [b c]" {
		t.Errorf("with another name: %s", got)
	}
}

func TestAudit_OriginalsUnseen(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	source, target := w.entry(0)
	must(t, os.Remove(target+"/sub/b"), os.Chmod(source+"/sub", 0)) // the snapshot can't read it either
	res, err := Audit(t.Context(), AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup})
	must(t, os.Chmod(source+"/sub", 0o755), err)
	if a := res.Moves[0]; a.source() != "kept 2, unseen sub/b" || !errors.Is(a.Unseen[0].Err, os.ErrPermission) || !a.Wrong() {
		t.Errorf("%+v", a)
	}
}

func TestAudit_LostBehindAnUnreadableCopy(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	source, target := w.entry(0)
	must(t, os.RemoveAll(source), os.Chmod(target+"/sub", 0)) // the snapshot can't read it either
	res, err := Audit(t.Context(), AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup})
	must(t, os.Chmod(target+"/sub", 0o755), err)
	if got := res.Moves[0].source(); got != "kept 0, gone [a link sub/b], lost [sub/b]" {
		t.Error(got)
	}
}

func TestAudit_OriginalsWithoutTheDrive(t *testing.T) {
	t.Parallel()
	for name, leaves := range map[string]bool{"away": false, "leaves meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder, plan.Folder)
			source, _ := w.entry(0)
			must(t, os.RemoveAll(source))
			w.volume.Mounted = leaves
			ctx := &during{Context: t.Context(), do: func() { must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755)) }}
			if leaves {
				ctx.at = 6
			}
			res, err := Audit(ctx, AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup})
			must(t, err)
			if len(res.Away) != 1 || res.Away[0].Left != leaves || res.Away[0].Moves != 2 || res.Away[0].Alone != 1 {
				t.Fatalf("%+v", res.Away)
			}
			for _, a := range res.Moves {
				want, wrong := "kept 3", false
				if a.Move.Source == source {
					want, wrong = "kept 0, gone [a link sub/b]", true
				}
				if a.source() != want || a.Wrong() != wrong || !a.Away || a.found() != "intact 0" {
					t.Errorf("%+v", a)
				}
			}
		})
	}
}

func TestAudit_DriveAway(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(w *world)
		want   string
	}{
		"not mounted":     {func(w *world) { w.volume.Mounted = false }, "no drive is mounted"},
		"no folder":       {func(w *world) { must(w.t, os.Remove(w.drive)) }, "no such file"},
		"another drive":   {func(w *world) { w.volume.UUID = "U-2" }, "another drive is mounted"},
		"no UUID anymore": {func(w *world) { w.volume.UUID = "" }, "another drive is mounted"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder, plan.Files)
			must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755))
			tc.change(w)
			lookups := 0
			res, err := w.audit(t.Context(), func(req *AuditRequest) {
				req.Volume = func(root string) (mount.Volume, error) {
					lookups++
					return w.lookup(root)
				}
			})
			must(t, err)
			if len(res.Away) != 1 || res.Away[0].Left || lookups != 1 {
				t.Fatalf("%d lookups, %+v", lookups, res.Away)
			}
			w.fails(res.Away[0].Err, tc.want)
			if a := res.Away[0]; a.Root != w.drive || a.Moves != 2 || a.Files != 5 {
				t.Errorf("%+v", a)
			}
			for _, a := range res.Moves {
				if !a.Away || a.found() != "intact 0" {
					t.Errorf("%+v", a)
				}
			}
		})
	}
}

// during runs do at one of the calls of Err, which Audit makes before each move, original and file.
type during struct {
	context.Context
	at, calls int
	do        func()
}

func (d *during) Err() error {
	if d.calls++; d.calls == d.at {
		d.do()
	}
	return d.Context.Err()
}

func TestAudit_DriveLeavesMeanwhile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ at, away int }{
		"while files are compared": {6, 2},
		"between two moves":        {11, 1}, // after one call for the move, three for its originals, five for its files and one at its end
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder, plan.Folder)
			req := AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup}
			res, err := Audit(&during{Context: t.Context(), at: tc.at, do: func() {
				must(t, os.Rename(w.drive, w.drive+"2"), os.Mkdir(w.drive, 0o755))
			}}, req)
			must(t, err)
			if len(res.Away) != 1 || !res.Away[0].Left || res.Away[0].Moves != tc.away || len(res.Moves) != 2 {
				t.Fatalf("%+v", res)
			}
			w.fails(res.Away[0].Err, "another folder or drive came to")
			for i, a := range res.Moves {
				away, want := i >= 2-tc.away, "intact 2"
				if away {
					want = "intact 0"
				}
				if a.Away != away || a.found() != want {
					t.Errorf("%+v", a)
				}
			}
		})
	}
}

// The next drive at the same root can have the same device and inode, so only its UUID tells it apart.
func TestAudit_OnlyTheUUIDChangesMeanwhile(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Folder)
	res, err := Audit(&during{Context: t.Context(), at: 11, do: func() { // between the two moves
		must(t, os.Rename(w.drive+"/0", w.base+"/0"), os.Rename(w.drive+"/1", w.base+"/1"))
		w.volume.UUID = "U-2"
	}}, AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup})
	must(t, err)
	if len(res.Moves) != 2 || res.Moves[0].Away || res.Moves[0].found() != "intact 2" || !res.Moves[1].Away || res.Moves[1].found() != "intact 0" ||
		len(res.Away) != 1 || res.Away[0].Moves != 1 {
		t.Errorf("%+v", res)
	}
}

func TestAudit_Cancelled(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Folder)
	for at := 1; ; at++ {
		ctx, cancel := context.WithCancel(t.Context())
		d := &during{Context: ctx, at: at, do: cancel}
		res, err := w.audit(d, nil)
		cancel()
		if d.calls < at {
			if must(t, err); at < 10 || len(res.Moves) != 2 {
				t.Errorf("only %d calls, %+v", d.calls, res)
			}
			return
		}
		if !errors.Is(err, context.Canceled) || len(res.Moves) > 1 || len(res.Away) != 0 {
			t.Errorf("cancelled at %d: %v, %+v", at, err, res)
		}
		if d.calls > at+2 { // both are where Audit itself returns
			t.Errorf("cancelled at %d, but it went on until %d", at, d.calls)
		}
		for _, a := range res.Moves {
			if a.found() != "intact 2" {
				t.Errorf("cancelled at %d: %+v", at, a)
			}
		}
	}
}

func TestAudit_Interrupted(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		state moves.State
		list  bool
		want  string
	}{
		"copied":    {moves.Copying, false, "intact 0"},
		"verified":  {moves.Verified, true, "intact 0, missing [. film link sub sub/film again sub/small]"},
		"published": {moves.Verified, true, "intact 4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, staging, _ := stopped(t, plan.Folder, name)
			a := w.audited()
			if a.Move.State != tc.state || a.Staging != staging || (a.NoList == nil) != tc.list || a.found() != tc.want {
				t.Errorf("%+v", a)
			}
			if tc.state != moves.Copying {
				return
			}
			w.volume.Mounted = false
			res, err := w.audit(t.Context(), nil)
			must(t, err)
			if a := res.Moves[0]; !a.Away || a.Staging != "" || a.NoList == nil || len(res.Away) != 1 || res.Away[0].Moves != 0 || res.Away[0].Files != 0 {
				t.Errorf("without the drive: %+v", res)
			}
			w.volume.Mounted = true
			w.change(a.Move.ID, moves.Failed)
			must(t, os.RemoveAll(staging))
			if a := w.audited(); a.Move.State != moves.Failed || a.Staging != "" || a.NoList == nil || a.found() != tc.want {
				t.Errorf("given up: %+v", a)
			}
		})
	}
}

func TestAudit_ListOfFilesGone(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	for _, dir := range []string{w.data, w.base + "/conf"} {
		w.sql(dir+"/moves.db", "DELETE FROM files")
	}
	a := w.audited()
	w.fails(a.NoList, "can't be read")
	if a.found() != "intact 0" {
		t.Errorf("%+v", a)
	}
}

func TestAudit_RecordFilesDisagree(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(w *world, second string)
		want   string
	}{
		"contradiction": {func(w *world, second string) { w.sql(second, "UPDATE moves SET verified_at = verified_at + 1") }, "contradict each other"},
		"behind":        {func(w *world, second string) { w.sql(second, "DELETE FROM files; DELETE FROM moves") }, "differ about 1 move"},
		"missing":       {func(w *world, second string) { must(w.t, os.Remove(second)) }, "is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			tc.change(w, w.base+"/conf/moves.db")
			res, err := w.audit(t.Context(), nil)
			must(t, err)
			if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], tc.want) || len(res.Moves) != 1 || res.Moves[0].found() != "intact 2" {
				t.Errorf("%+v", res)
			}
		})
	}
}

func TestAudit_OneMove(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder, plan.Files)
	all, err := w.audit(t.Context(), nil)
	must(t, err)
	if len(all.Moves) != 2 || !slices.IsSortedFunc(all.Moves, func(a, b Audited) int { return int(b.Move.At[moves.Copying] - a.Move.At[moves.Copying]) }) {
		t.Fatalf("%+v", all)
	}
	id := all.Moves[1].Move.ID
	res, err := w.audit(t.Context(), func(req *AuditRequest) { req.Move = id })
	if err != nil || len(res.Moves) != 1 || res.Moves[0].Move.ID != id {
		t.Errorf("%v, %+v", err, res)
	}
	_, err = w.audit(t.Context(), func(req *AuditRequest) { req.Move = "OTHER" })
	w.fails(err, `no move "OTHER"`)
}

func TestAudit_Full(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind        plan.Kind
		change      func(t *testing.T, copy string)
		quick, full string
		rewritten   int
	}{
		"nothing": {plan.Folder, func(*testing.T, string) {}, "intact 2", "intact 2", 0},
		"other contents": {plan.Folder, func(t *testing.T, copy string) { rewrite(t, copy+"/a") },
			"intact 2", "intact 1, changed [a]", 1},
		"other time": {plan.Folder, func(t *testing.T, copy string) { later(t, copy+"/a", time.Hour) },
			"intact 1, changed [a]", "intact 2, retimed [a]", 0},
		"other time and contents": {plan.Folder, func(t *testing.T, copy string) {
			rewrite(t, copy+"/a")
			later(t, copy+"/a", time.Hour)
		}, "intact 1, changed [a]", "intact 1, changed [a]", 1},
		"other size": {plan.Folder, func(t *testing.T, copy string) { must(t, os.Truncate(copy+"/a", 2)) },
			"intact 1, changed [a]", "intact 1, changed [a]", 0},
		"folder in place of a file": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Remove(copy+"/a"), os.Mkdir(copy+"/a", 0o755))
		}, "intact 1, changed [a]", "intact 1, changed [a]", 0},
		"unreadable": {plan.Folder, func(t *testing.T, copy string) { must(t, os.Chmod(copy+"/a", 0)) },
			"intact 2", "intact 1, unreadable a", 0},
		"link with another time": {plan.Folder, func(t *testing.T, copy string) {
			at := []unix.Timespec{{Sec: 1}, {Sec: 1}}
			must(t, unix.UtimesNanoAt(unix.AT_FDCWD, copy+"/link", at, unix.AT_SYMLINK_NOFOLLOW))
		}, "intact 2, changed [link]", "intact 2, retimed [link]", 0},
		"link to another file": {plan.Folder, func(t *testing.T, copy string) { relink(t, copy+"/link", "sub/b") },
			"intact 2, elsewhere [link]", "intact 2, elsewhere [link]", 0},
		"behind a link": {plan.Folder, func(t *testing.T, copy string) {
			must(t, os.Rename(copy+"/sub", copy+"/moved"), os.Symlink("moved", copy+"/sub"))
		}, "intact 1, changed [sub sub/b]", "intact 1, changed [sub sub/b]", 0},
		"Finder file": {plan.Files, func(t *testing.T, copy string) { rewrite(t, copy+"/.DS_Store") }, "intact 3", "intact 2", 0},
		"Finder file with another time": {plan.Files, func(t *testing.T, copy string) { later(t, copy+"/.DS_Store", time.Hour) },
			"intact 2", "intact 3", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, tc.kind)
			_, target := w.entry(0)
			tc.change(t, target)
			if got := w.audited().found(); got != tc.quick {
				t.Errorf("quick: got %q, want %q", got, tc.quick)
			}
			res, err := w.audit(t.Context(), func(req *AuditRequest) { req.Full = true })
			must(t, err)
			a := res.Moves[0]
			if a.found() != tc.full || len(a.Rewritten) != tc.rewritten || a.Unproven {
				t.Errorf("full: want %q, got %q, %+v", tc.full, a.found(), a)
			}
			for _, u := range a.Unreadable {
				if !errors.Is(u.Err, os.ErrPermission) {
					t.Error(u.Err)
				}
			}
		})
	}
}

func TestAudit_FullStopsInTheMiddleOfAFile(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.file(w.home+"/x/clip", 8<<20, 700)
	id, _ := w.moved("x", "U-1", "clip")
	full := func(at int) (AuditResult, int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d := &during{Context: ctx, at: at, do: cancel}
		res, err := w.audit(d, func(req *AuditRequest) { req.Move, req.Full = id, true })
		return res, d.calls, err
	}
	if res, calls, err := full(0); err != nil || calls < 100 || res.Moves[0].found() != "intact 1" {
		t.Fatalf("%d calls, %v, %+v", calls, err, res)
	}
	if res, calls, err := full(50); !errors.Is(err, context.Canceled) || calls > 55 || len(res.Moves) != 0 {
		t.Errorf("%d calls, %v, %+v", calls, err, res)
	}
}

func TestAudit_ChangedWhileRead(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, path string){
		"replaced": func(t *testing.T, path string) {
			must(t, os.WriteFile(path+"2", []byte("q"), 0o600), os.Rename(path+"2", path))
		},
		"replaced by one with the same size and time": swap,
		"start overwritten": func(t *testing.T, path string) {
			f := must1(os.OpenFile(path, os.O_WRONLY, 0))
			_, err := f.WriteAt([]byte("q"), 0)
			must(t, err, f.Close())
		},
		"gone": func(t *testing.T, path string) { must(t, os.Remove(path)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := copied(t, plan.Folder)
			w.file(w.home+"/x/clip", 8<<20, 700)
			id, copy := w.moved("x", "U-1", "clip")
			d := &during{Context: t.Context(), at: 50, do: func() { change(t, copy+"/clip") }}
			res, err := Audit(d, AuditRequest{DataDir: w.data, Config: w.base + "/conf/config.toml", Volume: w.lookup, Move: id, Full: true})
			must(t, err)
			if a := res.Moves[0]; a.found() != "intact 0, unreadable clip" || !a.Wrong() || d.calls < 100 {
				t.Errorf("%d calls, %+v", d.calls, a)
			}
		})
	}
}

// It replaces what the parallel tests use too, so it isn't parallel.
func TestAudit_ReadsWhatIsStored(t *testing.T) {
	w := copied(t, plan.Folder)
	_, target := w.entry(0)
	var read []string
	real := transferNoCache
	replace(t, &transferNoCache, func(f *os.File) error {
		read = append(read, strings.TrimPrefix(f.Name(), target+"/"))
		return real(f)
	})
	for full, want := range map[bool][]string{false: nil, true: {"a", "sub/b"}} {
		read = nil
		_, err := w.audit(t.Context(), func(req *AuditRequest) { req.Full = full })
		if must(t, err); !slices.Equal(read, want) {
			t.Errorf("full %t: read %q without the cache, want %q", full, read, want)
		}
	}
}

func TestAudit_MatchingContentsProveTheDrive(t *testing.T) {
	t.Parallel()
	w := copied(t, plan.Folder)
	w.volume.UUID = ""
	id, copy := w.moved("x", "", "a", "b", "c")
	later(t, copy+"/a", time.Hour)
	later(t, copy+"/b", time.Hour)
	must(t, os.Remove(copy+"/c"))
	if a := w.one(id); !a.Unproven {
		t.Errorf("quick: %+v", a)
	}
	res, err := w.audit(t.Context(), func(req *AuditRequest) { req.Move, req.Full = id, true })
	must(t, err)
	if a := res.Moves[0]; a.found() != "intact 2, missing [c], retimed [a b]" || a.Unproven {
		t.Errorf("full: %+v", a)
	}
}

func TestAudited_Wrong(t *testing.T) {
	t.Parallel()
	verified, returned := moves.Move{State: moves.Verified}, moves.Move{State: moves.Returned}
	for name, tc := range map[string]struct {
		a    Audited
		want bool
	}{
		"missing":             {Audited{Move: verified, Missing: []string{"a"}}, true},
		"changed":             {Audited{Move: verified, Changed: []string{"a"}}, true},
		"rewritten":           {Audited{Move: verified, Changed: []string{"a"}, Rewritten: map[string]bool{"a": true}}, true},
		"elsewhere":           {Audited{Move: verified, Elsewhere: []string{"a"}}, true},
		"unreadable":          {Audited{Move: verified, Unreadable: []Unreadable{{"a", os.ErrPermission}}}, true},
		"staging":             {Audited{Move: verified, Staging: "/mnt/archive/staging"}, true},
		"list can't be read":  {Audited{Move: verified, NoList: os.ErrPermission}, true},
		"copying":             {Audited{Move: moves.Move{State: moves.Copying}}, true},
		"removing":            {Audited{Move: moves.Move{State: moves.Removing}}, true},
		"intact":              {Audited{Move: verified, Intact: 1}, false},
		"done":                {Audited{Move: moves.Move{State: moves.Done}}, false},
		"failed":              {Audited{Move: moves.Move{State: moves.Failed}}, false},
		"retimed":             {Audited{Move: verified, Retimed: []string{"a"}}, false},
		"never had a list":    {Audited{Move: moves.Move{State: moves.Failed}, NoList: ErrNoList}, false},
		"away from the start": {Audited{Move: verified, Away: true}, false},

		"copy back interrupted":                    {Audited{Move: moves.Move{State: moves.Verified, ReturningAt: 1}}, true},
		"copy back of a finished move interrupted": {Audited{Move: moves.Move{State: moves.Done, ReturningAt: 1}, Away: true}, true},
		"returned":                         {Audited{Move: returned}, false},
		"returned, staging left":           {Audited{Move: returned, BackStaging: "/home/me/staging", Staging: "/mnt/archive/staging"}, false},
		"returned, missing and unreadable": {Audited{Move: returned, Missing: []string{"a"}, Unreadable: []Unreadable{{"b", os.ErrPermission}}}, false},
		"returned, and list can't be read": {Audited{Move: returned, NoList: os.ErrPermission}, true},

		"original can't be looked at":             {Audited{Move: verified, Unseen: []Unreadable{{"a", os.ErrPermission}}}, true},
		"originals there":                         {Audited{Move: verified, Kept: 1}, false},
		"originals altered":                       {Audited{Move: verified, Altered: []string{"a"}}, false},
		"originals gone":                          {Audited{Move: verified, Gone: []string{"a"}}, false},
		"originals gone, away":                    {Audited{Move: verified, Gone: []string{"a"}, Away: true}, true},
		"done and originals there":                {Audited{Move: moves.Move{State: moves.Done}, Kept: 1}, true},
		"done and others in place of originals":   {Audited{Move: moves.Move{State: moves.Done}, Altered: []string{"a"}}, false},
		"done and originals gone":                 {Audited{Move: moves.Move{State: moves.Done}, Gone: []string{"a"}}, false},
		"done and originals gone, away":           {Audited{Move: moves.Move{State: moves.Done}, Gone: []string{"a"}, Away: true}, false},
		"done and original gone, copy unreadable": {Audited{Move: moves.Move{State: moves.Done}, Gone: []string{"a"}, Unreadable: []Unreadable{{"a", os.ErrPermission}}}, true},
	} {
		if got := tc.a.Wrong(); got != tc.want {
			t.Errorf("%s: got %t", name, got)
		}
	}
}
