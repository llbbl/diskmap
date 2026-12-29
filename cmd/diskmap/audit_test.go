package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// audit returns what the command prints, with BASE and ID for what differs between two runs of the test. It also
// checks that nothing changes and that the output is safe to print.
func (a *archive) audit(args ...string) (string, error) {
	a.t.Helper()
	list, err := moves.Read(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	before := tree(a.t, a.base)
	var out strings.Builder
	err = auditMoves(a.t.Context(), args, a.volume, &out)
	if after := tree(a.t, a.base); !maps.Equal(before, after) {
		a.t.Errorf("before %v\nafter  %v", before, after)
	}
	if all := out.String() + fmt.Sprint(err); strings.ContainsAny(all, "\x1b\u202e") {
		a.t.Errorf("printed %q", all)
	}
	shown := strings.ReplaceAll(out.String(), a.base, "BASE")
	for _, m := range list.Moves {
		shown = strings.ReplaceAll(shown, m.ID, "ID")
	}
	return shown, err
}

func (a *archive) change(states ...moves.State) {
	a.t.Helper()
	record, err := moves.Open(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	all, err := record.All()
	a.must(err)
	for _, s := range states {
		a.must(record.Change(all[0].ID, s))
	}
	a.must(record.Close())
}

const (
	auditVerified = "              diskmap hasn't removed the originals yet.\n"
	auditQuick    = " there with the recorded size and time. Contents were\n              not read; use --full.\n"
	auditLost     = "              This move has neither the original nor a copy as recorded: BASE/home/old/a\n              With --full, contents are compared. Without it, a copy that only\n              has another time is listed here too.\n"
)

func TestAudit(t *testing.T) {
	full := []string{"--full"}
	for name, tc := range map[string]struct {
		args   []string
		change func(a *archive, copy string)
		state  string
		want   string
		wrong  bool
	}{
		"intact": {nil, func(*archive, string) {}, "verified", auditVerified + "              3 files are" + auditQuick, false},
		"intact in full": {full, func(*archive, string) {}, "verified",
			auditVerified + "              Contents match for 3 files.\n", false},
		"removing": {full, func(a *archive, _ string) { a.change(moves.Removing) }, "removing", "              Removal of the originals was interrupted, unless it is still\n              running. Some may be gone; keep both places. Run diskmap apply on\n              its plan; it prints the command that goes on with the removal.\n              Contents match for 3 files.\n", true},
		"failed":   {nil, func(a *archive, _ string) { a.change(moves.Failed) }, "failed", "              The copy was given up, so none of it is expected there.\n", false},
		"leftover": {nil, func(a *archive, copy string) {
			list, err := moves.Read(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
			a.must(err, os.MkdirAll(a.base+"/drive/.diskmap-staging/"+list.Moves[0].ID, 0o700), os.Remove(copy+"/a"))
		}, "verified", "              Copy interrupted (state verified), unless it is still running. Run\n              diskmap apply on its plan; it finishes or cleans up.\n              Leftover: BASE/drive/.diskmap-staging/ID\n              What is missing below can still be in there, so keep it.\n" + "              2 files are" + auditQuick + "              Missing: BASE/drive/old/a\n", true},
		"missing and changed": {nil, func(a *archive, copy string) {
			a.must(os.Remove(copy+"/a"), os.Truncate(copy+"/sub/b", 1))
		}, "verified", auditVerified + "              1 file is there with the recorded size and time. Contents were not\n              read; use --full.\n              Missing: BASE/drive/old/a\n              Changed (other size, time or kind, or its folder was replaced): BASE/drive/old/sub/b\n", true},
		"other contents": {full, func(a *archive, copy string) {
			st, err := os.Stat(copy + "/a")
			a.must(err, os.WriteFile(copy+"/a", []byte(strings.Repeat("y", 1<<10)), 0o600), os.Chtimes(copy+"/a", st.ModTime(), st.ModTime()))
		}, "verified", auditVerified + "              Contents match for 2 files.\n              Changed (same size, other content): BASE/drive/old/a\n", true},
		"all other contents": {full, func(a *archive, copy string) {
			for _, name := range []string{"/.DS_Store", "/a", "/sub/b"} {
				a.must(os.WriteFile(copy+name, []byte(strings.Repeat("y", 1<<10)), 0o600))
			}
		}, "verified", auditVerified + "              Changed (same size, other content): BASE/drive/old/a\n              Changed (same size, other content): BASE/drive/old/sub/b\n", true},
		"other time": {full, func(a *archive, copy string) {
			a.must(os.Chtimes(copy+"/a", time.Unix(1, 0), time.Unix(1, 0)))
		}, "verified", auditVerified + "              Contents match for 3 files.\n              Content matches, time differs: BASE/drive/old/a\n", false},
		"unreadable": {full, func(a *archive, copy string) { a.must(os.Chmod(copy+"/a", 0)) }, "verified", auditVerified + "              Contents match for 2 files.\n              Can't be read: BASE/drive/old/a: openat old/a: permission denied\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			a := archived(t, "old")
			tc.change(a, a.base+"/drive/old")
			out, err := a.audit(tc.args...)
			want := "     3.0 KiB  ~/old\n              to BASE/drive/old\n              move ID, " + tc.state + "\n" + tc.want + "\nThis audit changed nothing.\n"
			if out != want {
				t.Errorf("printed\n%s\nwant\n%s", out, want)
			}
			if (err != nil) != tc.wrong || err != nil && err.Error() != "the audit found problems" {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestAudit_Originals(t *testing.T) {
	const (
		done     = "              2 files are" + auditQuick
		three    = "              3 files are" + auditQuick
		removing = "              Removal of the originals was interrupted, unless it is still\n              running. Some may be gone; keep both places. Run diskmap apply on\n              its plan; it prints the command that goes on with the removal.\n"
	)
	for name, tc := range map[string]struct {
		change func(a *archive, source, copy string)
		state  string
		want   string
		wrong  bool
	}{
		"verified and changed": {func(a *archive, source, _ string) { a.must(os.Truncate(source+"/a", 1)) }, "verified",
			auditVerified + three + "              Original changed or replaced since it was copied: BASE/home/old/a\n", false},
		"verified and one added": {func(a *archive, _, _ string) { a.write("home/old/mine", "x") }, "verified", auditVerified + three, false},
		"verified and part gone": {func(a *archive, source, _ string) { a.must(os.Remove(source + "/a")) }, "verified",
			auditVerified + "              Originals gone: 1 of 2.\n" + three, false},
		"verified and all gone": {func(a *archive, source, _ string) { a.must(os.RemoveAll(source)) }, "verified",
			auditVerified + "              None of the originals is at its source now. They can be gone,\n              behind a link, or on a drive that isn't connected.\n" + three, false},
		"done": {func(a *archive, source, _ string) { a.change(moves.Removing, moves.Done); a.must(os.RemoveAll(source)) }, "done", three, false},
		"done and one still there": {func(a *archive, source, _ string) {
			a.change(moves.Removing, moves.Done)
			a.must(os.Remove(source + "/a"))
		}, "done", "              Recorded as removed, but 1 original is still at BASE/home/old\n" + three, true},
		"done and the copy misses one": {func(a *archive, source, copy string) {
			a.change(moves.Removing, moves.Done)
			a.must(os.RemoveAll(source), os.Remove(copy+"/a"))
		}, "done", done + auditLost + "              Missing: BASE/drive/old/a\n", true},
		"done, the copy misses one, and another file has its name": {func(a *archive, source, copy string) {
			a.change(moves.Removing, moves.Done)
			a.must(os.RemoveAll(source), os.Remove(copy+"/a"))
			a.write("home/old/a", "unrelated")
		}, "done", done + auditLost + "              Missing: BASE/drive/old/a\n              Original changed or replaced since it was copied: BASE/home/old/a\n", true},
		"removing and part gone": {func(a *archive, source, _ string) {
			a.change(moves.Removing)
			a.must(os.Remove(source + "/a"))
		}, "removing", removing + "              Originals gone: 1 of 2.\n" + three, true},
		"removing and the copy misses one": {func(a *archive, source, copy string) {
			a.change(moves.Removing)
			a.must(os.Remove(source+"/a"), os.Remove(copy+"/a"))
		}, "removing", removing + "              Originals gone: 1 of 2.\n" + done +
			auditLost + "              Missing: BASE/drive/old/a\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			a := archived(t, "old")
			tc.change(a, a.base+"/home/old", a.base+"/drive/old")
			out, err := a.audit()
			want := "     3.0 KiB  ~/old\n              to BASE/drive/old\n              move ID, " + tc.state + "\n" + tc.want + "\nThis audit changed nothing.\n"
			if out != want {
				t.Errorf("printed\n%s\nwant\n%s", out, want)
			}
			if (err != nil) != tc.wrong || err != nil && err.Error() != "the audit found problems" {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestAudit_OriginalsUnseen(t *testing.T) {
	a := archived(t, "old")
	dir := a.base + "/home/old/sub"
	a.must(os.Chmod(dir, 0))
	var out strings.Builder // audit can't list that folder
	err := auditMoves(t.Context(), nil, a.volume, &out)
	a.must(os.Chmod(dir, 0o755))
	if want := "              Original can't be looked at: " + dir + "/b: open \"sub\": permission denied\n"; err == nil || !strings.Contains(out.String(), want) {
		t.Errorf("err = %v, printed\n%s\nwant\n%s", err, out.String(), want)
	}
}

func TestAudit_OriginalsGoneAndDriveAway(t *testing.T) {
	a := archived(t, "old")
	a.volume = missing
	a.must(os.RemoveAll(a.base + "/home/old"))
	away := "The drive for BASE/drive isn't connected, or another one is there.\n  Reason: file does not exist\n  Not checked: 1 move with 3 files.\n" +
		"  Originals of 1 move are not at their source as they were copied, so the only\n  copy may be the one on this drive.\n\n"
	out, err := a.audit()
	want := away + "     3.0 KiB  ~/old\n              to BASE/drive/old\n              move ID, verified\n" + auditVerified +
		"              None of the originals is at its source now. They can be gone,\n              behind a link, or on a drive that isn't connected. Their copies\n              were not checked, so keep that drive.\n" +
		"\nThis audit changed nothing.\n"
	if err == nil || out != want {
		t.Errorf("err = %v, printed\n%s\nwant\n%s", err, out, want)
	}
	a.change(moves.Removing, moves.Done)
	if out, err := a.audit(); err != nil || out != away+"This audit changed nothing.\n" {
		t.Errorf("done: err = %v, printed\n%s", err, out)
	}
}

func TestAudit_OriginalsAlteredAndDriveAway(t *testing.T) {
	want := func(state, more string) string {
		return "The drive for BASE/drive isn't connected, or another one is there.\n  Reason: file does not exist\n  Not checked: 1 move with 3 files.\n" +
			"  Originals of 1 move are not at their source as they were copied, so the only\n  copy may be the one on this drive.\n\n" +
			"     3.0 KiB  ~/old\n              to BASE/drive/old\n              move ID, " + state + "\n" + more +
			"              Original changed or replaced since it was copied: BASE/home/old/a\n" +
			"              Original changed or replaced since it was copied: BASE/home/old/sub/b\n\nThis audit changed nothing.\n"
	}
	a := archived(t, "old")
	a.volume = missing
	source := a.base + "/home/old"
	a.must(os.Truncate(source+"/a", 0), os.Truncate(source+"/sub/b", 0))
	if out, err := a.audit(); err != nil || out != want("verified", auditVerified) {
		t.Errorf("verified: err = %v, printed\n%s", err, out)
	}
	a.change(moves.Removing, moves.Done)
	a.must(os.RemoveAll(source))
	a.write("home/old/a", "new")
	a.write("home/old/sub/b", "new")
	if out, err := a.audit(); err != nil || out != want("done", "") {
		t.Errorf("done: err = %v, printed\n%s", err, out)
	}
}

func TestAudit_LostInFull(t *testing.T) {
	a := archived(t, "old")
	a.must(os.RemoveAll(a.base+"/home/old"), os.Remove(a.base+"/drive/old/a"), os.Chtimes(a.base+"/drive/old/sub/b", time.Unix(1, 0), time.Unix(1, 0)))
	const lost = "neither the original nor a copy as recorded: BASE/home/old/"
	if out, err := a.audit(); err == nil || strings.Count(out, lost) != 2 || strings.Count(out, "is listed here too") != 1 {
		t.Errorf("quick: err = %v, printed\n%s", err, out)
	}
	if out, err := a.audit("--full"); err == nil || strings.Count(out, lost) != 1 || !strings.Contains(out, lost+"a\n") || strings.Contains(out, "--full") {
		t.Errorf("full: err = %v, printed\n%s", err, out)
	}
}

func TestAudit_NotConnected(t *testing.T) {
	a := archived(t, "old", "photos/*")
	a.volume = missing
	away := "The drive for BASE/drive isn't connected, or another one is there.\n  Reason: file does not exist\n"
	out, err := a.audit("--full")
	if want := away + "  Not checked: 2 moves with 5 files.\n\nThis audit changed nothing.\n"; err != nil || out != want {
		t.Errorf("err = %v, printed\n%s\nwant\n%s", err, out, want)
	}
	interrupted(t, a.base, "p", plan.Entry{ID: "e", Source: a.base + "/home/new\x1b[2J\u202e", Destination: a.base + "/drive/new\x1b", Kind: plan.Folder})
	out, err = a.audit()
	want := away + "  Not checked: 2 moves with 5 files.\n\n" +
		"         1 B  ~/new\\x1b[2J\\u202e\n              to BASE/drive/new\\x1b\n              move ID, copying\n" +
		"              Copy interrupted (state copying), unless it is still running. Run\n              diskmap apply on its plan; it finishes or cleans up.\n" +
		"              Nothing can be compared: no list of files was recorded, because the copy was never finished\n" +
		"\nThis audit changed nothing.\n"
	if err == nil || out != want {
		t.Errorf("err = %v, printed\n%s\nwant\n%s", err, out, want)
	}
}

func TestAudit_DriveLeavesMeanwhile(t *testing.T) {
	a := archived(t, "old", "photos/*")
	a.must(os.Remove(a.base + "/drive/photos/a")) // after a finding, the drive is looked up again
	there, lookups := a.volume, 0
	a.volume = func(root string) (mount.Volume, error) {
		if lookups++; lookups > 1 {
			return missing(root)
		}
		return there(root)
	}
	out, err := a.audit()
	want := "The drive for BASE/drive left during the audit, or another one came there.\n  Reason: file does not exist\n" +
		"  Not fully checked: 2 moves with 5 files.\n\nThis audit changed nothing.\n"
	if err == nil || err.Error() != "the audit found problems" || out != want {
		t.Errorf("err = %v, printed\n%s\nwant\n%s", err, out, want)
	}
}

func TestAudit_ManyWithOddNames(t *testing.T) {
	a := archived(t, "x\x1b[2J\u202e")
	a.must(os.RemoveAll(a.base + "/drive/x\x1b[2J\u202e"))
	list, err := moves.Read(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	record, err := moves.Open(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	m := list.Moves[0]
	m.Destination, m.VolumeUUID, m.Files, m.Bytes = a.base+"/drive/many", "", 12, 13
	a.volume = func(string) (mount.Volume, error) { return mount.Volume{Mounted: true}, nil }
	a.must(os.Mkdir(m.Destination, 0o755), os.Symlink("b", m.Destination+"/link"))
	id, err := record.Begin(m)
	a.must(err)
	files := []moves.File{{Path: "link", Kind: moves.Link, Size: 1, Target: "a"}}
	for i := range 12 {
		files = append(files, moves.File{Path: fmt.Sprintf("%02d\x1b", i), Kind: moves.Regular, Size: 1, SHA256: [32]byte{1}})
	}
	a.must(record.Verify(id, files), record.Close())
	out, err := a.audit(id)
	if err == nil || strings.Count(out, "Missing: BASE/drive/many/") != topRows || !strings.Contains(out, "/09\\x1b\n              and 2 more\n") || strings.Contains(out, "to BASE/drive/x") ||
		!strings.Contains(out, "\n              The drive has no UUID, and nothing on it shows that it is the") || !strings.Contains(out, "\n              Link points elsewhere: BASE/drive/many/link\n") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
}

func TestAudit_Fails(t *testing.T) {
	a := archived(t, "old")
	if out, err := a.audit("OTHER"); err == nil || err.Error() != `the record has no move "OTHER"` || out != "" {
		t.Errorf("err = %v, printed %q", err, out)
	}
	if _, err := a.audit("a", "b"); err == nil || err.Error() != "usage: "+usageAudit {
		t.Errorf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	if err := auditMoves(ctx, nil, a.volume, &out); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "the audit was stopped") || out.Len() != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
	a.must(os.Remove(a.base + "/conf/moves.db"))
	if out, err := a.audit(); err == nil || !strings.HasPrefix(out, "Warning: Only ") || !strings.Contains(out, "3 files are there") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	a.must(os.Remove(a.base + "/data/moves.db"))
	if out, err := a.audit(); err != nil || out != "Nothing was moved yet. Moves of rust-targets are not in this list.\n" {
		t.Errorf("err = %v, printed %q", err, out)
	}
}
