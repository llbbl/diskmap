package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// returning stands for the mark that a copy back began, which is no state.
const returning moves.State = 100

// recorded has a move in each state and one with that mark, and returns them with the newest first. Nothing was really copied.
func recorded(t *testing.T) []moves.Move {
	t.Helper()
	base := t.TempDir()
	data, conf := base+"/data", base+"/conf/config.toml"
	t.Setenv("DISKMAP_CONFIG", conf)
	t.Setenv("HOME", "/home/me")
	if err := errors.Join(os.Mkdir(data, 0o755), os.Mkdir(base+"/conf", 0o755), os.WriteFile(data+"/index", nil, 0o600), os.WriteFile(conf, fmt.Appendf(nil, "data_dir = %q\n", data), 0o600)); err != nil {
		t.Fatal(err)
	}
	r, err := moves.Open(data, conf)
	if err != nil {
		t.Fatal(err)
	}
	for i, states := range [][]moves.State{{}, {moves.Verified}, {moves.Failed}, {moves.Verified, moves.Removing}, {moves.Verified, moves.Removing, moves.Done},
		{moves.Verified, returning}, {moves.Verified, moves.Removing, moves.Done, returning, moves.Returned}} {
		m := moves.Move{Plan: "p", Entry: "e", Source: fmt.Sprintf("/home/me/old%d", i), DestinationName: "nas", Root: "/mnt/archive",
			Destination: fmt.Sprintf("/mnt/archive/me/copy%d", i), Kind: plan.Folder, Files: 1, Bytes: int64(i+1) << 20}
		if i == 1 {
			m.Kind = plan.Files
		}
		id, err := r.Begin(m)
		for _, state := range states {
			switch state {
			case moves.Verified:
				err = errors.Join(err, r.Verify(id, []moves.File{{Path: "a", Kind: moves.Regular, Size: m.Bytes, SHA256: [32]byte{1}}}))
			case returning:
				err = errors.Join(err, r.BeginReturn(id))
			default:
				err = errors.Join(err, r.Change(id, state))
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond) // the order is by time
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	list, err := moves.Read(data, conf)
	if err != nil || len(list.Moves) != 7 {
		t.Fatalf("err = %v, moves %v", err, list.Moves)
	}
	return list.Moves
}

func TestMoves_Text(t *testing.T) {
	inUTC(t)
	var want strings.Builder
	all := recorded(t)
	for i, row := range []string{
		"returned     7.0 MiB  ID  ~/old6 to /mnt/archive/me/copy6",
		"verified     6.0 MiB  ID  copy back not finished  ~/old5 to /mnt/archive/me/copy5",
		"done         5.0 MiB  ID  ~/old4 to /mnt/archive/me/copy4",
		"removing     4.0 MiB  ID  ~/old3 to /mnt/archive/me/copy3",
		"failed       3.0 MiB  ID  ~/old2 to /mnt/archive/me/copy2",
		"verified     2.0 MiB  ID  ~/old1 (only the files directly in it) to /mnt/archive/me/copy1",
		"copying      1.0 MiB  ID  ~/old0 to /mnt/archive/me/copy0",
	} {
		want.WriteString(time.Unix(0, all[i].At[moves.Copying]).UTC().Format("2006-01-02 15:04") + "  " + strings.Replace(row, "ID", all[i].ID, 1) + "\n")
	}
	want.WriteString("To compare the copies with this record, run: diskmap audit\n")
	var out strings.Builder
	if err := listMoves(nil, &out); err != nil || out.String() != want.String() {
		t.Errorf("err = %v, printed\n%swant\n%s", err, &out, &want)
	}
}

// everyFinding has all that an audit can find. It is more than one audit of so few moves would.
func everyFinding() apply.AuditResult {
	at := func(id string, state moves.State, size int64) moves.Move {
		return moves.Move{ID: id, Source: "/home/me/" + id, Destination: "/mnt/archive/me/" + id, Root: "/mnt/archive", Kind: plan.Folder, Bytes: size << 20, State: state}
	}
	worst := apply.Audited{Move: at("A", moves.Removing, 5), Staging: "/mnt/archive/.diskmap-staging/A", Unproven: true, Intact: 7,
		Changed: []string{"b", "sub"}, Rewritten: map[string]bool{"b": true}, Retimed: []string{"c"}, Elsewhere: []string{"link"},
		Unreadable: []apply.Unreadable{{Path: "d", Err: errors.New("permission denied")}},
		Kept:       6, Gone: []string{"m00", "x", "y"}, Altered: []string{"b", "e"}, Unseen: []apply.Unreadable{{Path: "f", Err: errors.New("input/output error")}}}
	for i := range 12 {
		worst.Missing = append(worst.Missing, fmt.Sprintf("m%02d", i))
	}
	kept := apply.Audited{Move: at("B", moves.Done, 4), Intact: 9, Kept: 3}
	kept.Move.Kind = plan.Files
	return apply.AuditResult{
		Notes: []string{"Only one file could be read."},
		Away: []apply.Away{
			{Root: "/mnt/archive", Err: errors.New("no drive is mounted"), Moves: 2, Files: 8, Alone: 1},
			{Root: "/mnt/other", Err: errors.New("another drive came"), Left: true, Moves: 3, Files: 11},
		},
		Moves: []apply.Audited{
			worst, kept,
			{Move: at("C", moves.Verified, 3), Away: true, Gone: []string{"a", "b"}},
			{Move: at("D", moves.Verified, 2), NoList: errors.New("the list can't be read")},
			{Move: at("E", moves.Failed, 1)},
			{Move: at("F", moves.Done, 6), Away: true, Gone: []string{"a"}}, // has nothing to say
			{Move: at("G", moves.Copying, 7), NoList: apply.ErrNoList},
		},
	}
}

const auditText = `The drive for /mnt/archive isn't connected, or another one is there.
  Reason: no drive is mounted
  Not checked: 2 moves with 8 files.
  Originals of 1 move are not at their source as they were copied, so the only
  copy may be the one on this drive.

The drive for /mnt/other left during the audit, or another one came there.
  Reason: another drive came
  Not fully checked: 3 moves with 11 files.

     5.0 MiB  ~/A
              to /mnt/archive/me/A
              move A, removing
              Copy interrupted (state removing), unless it is still running. Run
              diskmap apply on its plan; it finishes or cleans up.
              Leftover: /mnt/archive/.diskmap-staging/A
              What is missing below can still be in there, so keep it.
              Removal of the originals was interrupted, unless it is still
              running. Some may be gone; keep both places. Run diskmap apply on
              its plan; it prints the command that goes on with the removal.
              Originals gone: 3 of 12.
              Contents match for 7 files.
              The drive has no UUID, and nothing on it shows that it is the
              recorded one. So diskmap can't tell whether this is the same
              drive, and what is missing may not be lost.
              This move has neither the original nor a copy as recorded: /home/me/A/m00
              This move has neither the original nor a copy as recorded: /home/me/A/b
              Missing: /mnt/archive/me/A/m00
              Missing: /mnt/archive/me/A/m01
              Missing: /mnt/archive/me/A/m02
              Missing: /mnt/archive/me/A/m03
              Missing: /mnt/archive/me/A/m04
              Missing: /mnt/archive/me/A/m05
              Missing: /mnt/archive/me/A/m06
              Missing: /mnt/archive/me/A/m07
              Missing: /mnt/archive/me/A/m08
              Missing: /mnt/archive/me/A/m09
              and 2 more
              Changed (same size, other content): /mnt/archive/me/A/b
              Changed (other size, time or kind, or its folder was replaced): /mnt/archive/me/A/sub
              Content matches, time differs: /mnt/archive/me/A/c
              Link points elsewhere: /mnt/archive/me/A/link
              Can't be read: /mnt/archive/me/A/d: permission denied
              Original changed or replaced since it was copied: /home/me/A/b
              Original changed or replaced since it was copied: /home/me/A/e
              Original can't be looked at: /home/me/A/f: input/output error

     4.0 MiB  ~/B (only the files directly in it)
              to /mnt/archive/me/B
              move B, done
              Recorded as removed, but 3 originals are still at /home/me/B
              Contents match for 9 files.

     3.0 MiB  ~/C
              to /mnt/archive/me/C
              move C, verified
              diskmap hasn't removed the originals yet.
              None of the originals is at its source now. They can be gone,
              behind a link, or on a drive that isn't connected. Their copies
              were not checked, so keep that drive.

     2.0 MiB  ~/D
              to /mnt/archive/me/D
              move D, verified
              diskmap hasn't removed the originals yet.
              Nothing can be compared: the list can't be read

     1.0 MiB  ~/E
              to /mnt/archive/me/E
              move E, failed
              The copy was given up, so none of it is expected there.

`

func TestAudit_Text(t *testing.T) {
	quick := strings.NewReplacer(
		"              Contents match for 7 files.\n", "              7 files are"+auditQuick,
		"              Contents match for 9 files.\n", "              9 files are"+auditQuick,
		"recorded: /home/me/A/b\n", "recorded: /home/me/A/b\n              With --full, contents are compared. Without it, a copy that only\n              has another time is listed here too.\n",
	).Replace(auditText)
	for full, want := range map[bool]string{true: auditText, false: quick} {
		p := printer{home: "/home/me"}
		res := everyFinding()
		for _, a := range res.Away {
			p.away(a)
		}
		for _, a := range res.Moves[:5] {
			p.audited(a, full)
		}
		equal(t, p.String(), want)
	}
}

func TestJSON_Moves(t *testing.T) {
	t.Setenv("TZ", "Asia/Tokyo") // for the program that diskmap starts
	all := recorded(t)
	rows := []string{
		`"state":"returned","original":{"path":"/home/me/old6"},"files_only":false,"copy":{"path":"/mnt/archive/me/copy6"},"size_bytes":7340032,"adopted":false`,
		`"state":"verified","original":{"path":"/home/me/old5"},"files_only":false,"copy":{"path":"/mnt/archive/me/copy5"},"size_bytes":6291456,"adopted":false`,
		`"state":"done","original":{"path":"/home/me/old4"},"files_only":false,"copy":{"path":"/mnt/archive/me/copy4"},"size_bytes":5242880,"adopted":false`,
		`"state":"removing","original":{"path":"/home/me/old3"},"files_only":false,"copy":{"path":"/mnt/archive/me/copy3"},"size_bytes":4194304,"adopted":false`,
		`"state":"failed","original":{"path":"/home/me/old2"},"files_only":false,"copy":{"path":"/mnt/archive/me/copy2"},"size_bytes":3145728,"adopted":false`,
		`"state":"verified","original":{"path":"/home/me/old1"},"files_only":true,"copy":{"path":"/mnt/archive/me/copy1"},"size_bytes":2097152,"adopted":false`,
		`"state":"copying","original":{"path":"/home/me/old0"},"files_only":false,"copy":{"path":"/mnt/archive/me/copy0"},"size_bytes":1048576,"adopted":false`,
	}
	at := func(nano int64) string {
		if nano == 0 {
			return "null"
		}
		return time.Unix(0, nano).UTC().Format(`"2006-01-02T15:04:05Z"`)
	}
	for i, row := range rows {
		m := all[i]
		if (m.ReturningAt != 0) != (i < 2) || (m.At[moves.Returned] != 0) != (i < 1) {
			t.Errorf("move %+v", m)
		}
		rows[i] = `{"id":"` + m.ID + `",` + row + `,"started_at":` + at(m.At[moves.Copying]) + `,"returning_at":` + at(m.ReturningAt) + `,"returned_at":` + at(m.At[moves.Returned]) + `}`
	}
	want := `{"schema":1,"command":"moves","status":"ok","data":{"moves":[` + strings.Join(rows, ",") + `]},"warnings":[],"error":null}` + "\n"
	out, stderr, code := diskmap(t, "moves", "--json")
	if out != want || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, want)
	}
	decoded(t, out)
}

func TestJSON_WithoutMoves(t *testing.T) {
	a := archived(t, "old")
	a.must(os.Remove(a.base+"/data/moves.db"), os.Remove(a.base+"/conf/moves.db"))
	check := func(command, status, data, warnings, stderr string, code int) {
		t.Helper()
		want := `{"schema":1,"command":"` + command + `","status":"` + status + `","data":` + data + `,"warnings":[` + warnings + `],"error":null}` + "\n"
		out, errs, exit := diskmap(t, command, "--json")
		if out != want || errs != stderr || exit != code {
			t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", exit, errs, out, want)
		}
		decoded(t, out)
	}
	const none = `{"compared_by":"size-and-time","unavailable_drives":[],"moves":[]}`
	check("moves", "ok", `{"moves":[]}`, "", "", 0)
	check("audit", "ok", none, "", "", 0)

	record, err := moves.Open(a.base+"/data", a.base+"/conf/config.toml")
	a.must(err, record.Close(), os.Remove(a.base+"/data/moves.db"))
	note := `{"code":"record-problem","message":` + quoted(t, "Only "+a.base+"/conf/moves.db could be read: "+a.base+"/data/moves.db is missing. The other file can be further ahead.") + `}`
	check("moves", "ok", `{"moves":[]}`, note, "", 0)
	check("audit", "problems", none, note, "diskmap: the audit found problems\n", 1)
}

func TestJSON_AuditFindings(t *testing.T) {
	const drives = `"unavailable_drives":[` +
		`{"path":"/mnt/archive","left_during_audit":false,"move_count":2,"file_count":8,"maybe_only_copy_count":1,"message":"no drive is mounted"},` +
		`{"path":"/mnt/other","left_during_audit":true,"move_count":3,"file_count":11,"maybe_only_copy_count":0,"message":"another drive came"}]`
	move := func(id, state string, size int, there, matches, findings string) string {
		return fmt.Sprintf(`{"id":%q,"state":%q,"original":{"path":"/home/me/%s"},"files_only":%t,"copy":{"path":"/mnt/archive/me/%s"},"size_bytes":%d,"adopted":false,"drive_available":%s,"match_count":%s,"findings":[%s]}`,
			id, state, id, id == "B", id, size<<20, there, matches, findings)
	}
	about := func(kind, level, message string, count int, of string, rows ...string) string {
		return fmt.Sprintf(`{"kind":%q,"level":%q,"message":%q,"total_count":%d,"original_count":%s,"truncated":%t,"rows":[%s]}`,
			kind, level, message, count, of, count > len(rows), strings.Join(rows, ","))
	}
	row := func(path, change, message string) string {
		return fmt.Sprintf(`{"path":%q,"change":%s,"message":%q}`, path, change, message)
	}
	plain := func(paths ...string) (rows []string) {
		for _, path := range paths {
			rows = append(rows, row(path, "null", ""))
		}
		return rows
	}
	var gone []string
	for i := range 10 {
		gone = append(gone, fmt.Sprintf("/mnt/archive/me/A/m%02d", i))
	}
	const running = "), unless it is still running. Run diskmap apply on its plan; it finishes or cleans up."
	rows := []string{
		move("A", "removing", 5, "true", "7", strings.Join([]string{
			about("copy-interrupted", "fail", "Copy interrupted (state removing"+running, 1, "null", plain("/mnt/archive/.diskmap-staging/A")...),
			about("removal-interrupted", "fail", "Removal of the originals was interrupted, unless it is still running. Some may be gone; keep both places. Run diskmap apply on its plan; it prints the command that goes on with the removal.", 0, "null"),
			about("original-not-found", "warn", "Originals gone: 3 of 12.", 3, "12"),
			about("drive-not-identified", "warn", "The drive has no UUID, and nothing on it shows that it is the recorded one. So diskmap can't tell whether this is the same drive, and what is missing may not be lost.", 0, "null"),
			about("neither-intact", "fail", "This move has neither the original nor a copy as recorded", 2, "null", plain("/home/me/A/m00", "/home/me/A/b")...),
			about("missing", "fail", "Missing", 12, "null", plain(gone...)...),
			about("changed", "fail", "Changed", 2, "null", row("/mnt/archive/me/A/b", `"contents"`, "same size, other content"),
				row("/mnt/archive/me/A/sub", `"size-time-or-kind"`, "other size, time or kind, or its folder was replaced")),
			about("time-changed", "warn", "Content matches, time differs", 1, "null", plain("/mnt/archive/me/A/c")...),
			about("other-link-target", "fail", "Link points elsewhere", 1, "null", plain("/mnt/archive/me/A/link")...),
			about("unreadable", "fail", "Can't be read", 1, "null", row("/mnt/archive/me/A/d", "null", "permission denied")),
			about("original-changed", "warn", "Original changed or replaced since it was copied", 2, "null", plain("/home/me/A/b", "/home/me/A/e")...),
			about("original-unreadable", "fail", "Original can't be looked at", 1, "null", row("/home/me/A/f", "null", "input/output error")),
		}, ",")),
		move("B", "done", 4, "true", "9", about("original-still-there", "fail", "Recorded as removed, but 3 originals are still at /home/me/B", 3, "null")),
		move("C", "verified", 3, "false", "null", about("original-not-found", "fail",
			"None of the originals is at its source now. They can be gone, behind a link, or on a drive that isn't connected. Their copies were not checked, so keep that drive.", 2, "2")),
		move("D", "verified", 2, "true", "null", about("record-unusable", "fail", "Nothing can be compared: the list can't be read", 0, "null")),
		move("E", "failed", 1, "true", "null", ""),
		move("G", "copying", 7, "true", "null", about("copy-interrupted", "fail", "Copy interrupted (state copying"+running, 0, "null")),
	}
	for full, by := range map[bool]string{true: "contents", false: "size-and-time"} {
		var out strings.Builder
		if err := writeJSON(&out, auditJSON(everyFinding(), full)); err != nil {
			t.Fatal(err)
		}
		want := `{"schema":1,"command":"audit","status":"ok","data":{"compared_by":"` + by + `",` + drives + `,"moves":[` + strings.Join(rows, ",") +
			`]},"warnings":[{"code":"record-problem","message":"Only one file could be read."},` +
			`{"code":"drive-unavailable","message":"The drive for /mnt/archive isn't connected, or another one is there."},` +
			`{"code":"drive-unavailable","message":"The drive for /mnt/other left during the audit, or another one came there."}],"error":null}` + "\n"
		equal(t, out.String(), want)
		decoded(t, out.String())
	}
}

// Scripts are told that an audit without a finding that fails found no problem with the move.
func TestJSON_AuditFailsLikeWrong(t *testing.T) {
	bad := []apply.Unreadable{{Path: "a", Err: errors.New("bad")}}
	one := []string{"a"}
	for state := moves.Copying; state <= moves.Returned; state++ {
		for _, away := range []bool{false, true} {
			for i, a := range []apply.Audited{
				{}, {Unproven: true, Missing: one}, {Staging: "/mnt/archive/.diskmap-staging/A"}, {NoList: errors.New("bad")}, {NoList: apply.ErrNoList},
				{Missing: one}, {Changed: one}, {Retimed: one}, {Elsewhere: one}, {Unreadable: bad}, {Kept: 1}, {Gone: one}, {Altered: one}, {Unseen: bad},
				{Missing: one, Gone: one}, {Missing: one, Altered: one}, {BackStaging: "/home/me/.diskmap-staging/A", Move: moves.Move{ReturningAt: 1}},
				{Move: moves.Move{ReturningAt: 1}},
			} {
				a.Move.State, a.Away = state, away
				fails := slices.ContainsFunc(findingsJSON(a), func(f jsonAuditFinding) bool { return f.Level == "fail" })
				if fails != a.Wrong() {
					t.Errorf("%s, away %t, case %d: a finding fails: %t, wrong: %t", state, away, i, fails, a.Wrong())
				}
			}
		}
	}
}

// auditJSON runs the command like main does. It also checks that nothing changes.
func (a *archive) auditJSON(ctx context.Context, args ...string) (string, error) {
	a.t.Helper()
	before := tree(a.t, a.base)
	var out strings.Builder
	args = append([]string{"--json"}, args...)
	err := withJSONError(&out, "audit", args, auditMoves(ctx, args, a.volume, &out))
	if after := tree(a.t, a.base); !maps.Equal(before, after) {
		a.t.Errorf("before %v\nafter  %v", before, after)
	}
	decoded(a.t, out.String())
	return out.String(), err
}

func (a *archive) newest() moves.Move {
	a.t.Helper()
	list, err := moves.Read(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	return list.Moves[0]
}

func TestJSON_Audit(t *testing.T) {
	a := archived(t, "photos/*", "old")
	id := a.newest().ID
	want := func(status, by, matches, findings string) string {
		return `{"schema":1,"command":"audit","status":"` + status + `","data":{"compared_by":"` + by + `","unavailable_drives":[],"moves":[{"id":"` + id +
			`","state":"verified","original":{"path":` + quoted(t, a.base+"/home/old") + `},"files_only":false,"copy":{"path":` + quoted(t, a.base+"/drive/old") +
			`},"size_bytes":3072,"adopted":false,"drive_available":true,"match_count":` + matches + `,"findings":[` + findings + `]}]},"warnings":[],"error":null}` + "\n"
	}
	out, err := a.auditJSON(t.Context(), id)
	if err != nil {
		t.Error(err)
	}
	equal(t, out, want("ok", "size-and-time", "3", ""))
	out, err = a.auditJSON(t.Context(), "--full", id)
	if err != nil {
		t.Error(err)
	}
	equal(t, out, want("ok", "contents", "3", ""))
	if out, err := a.auditJSON(t.Context()); err != nil || strings.Count(out, `"match_count":`) != 2 {
		t.Errorf("err = %v, printed\n%s", err, out)
	}

	a.must(os.Remove(a.base + "/drive/old/a"))
	out, err = a.auditJSON(t.Context(), "--full", id)
	if err == nil || err.Error() != "the audit found problems" {
		t.Errorf("err = %v", err)
	}
	equal(t, out, want("problems", "contents", "2", `{"kind":"missing","level":"fail","message":"Missing","total_count":1,"original_count":null,"truncated":false,"rows":[{"path":`+
		quoted(t, a.base+"/drive/old/a")+`,"change":null,"message":""}]}`))
}

func TestJSON_AuditStopped(t *testing.T) {
	a := archived(t, "photos/*", "old")
	a.must(os.Remove(a.base + "/drive/old/a")) // after a finding, the drive is looked up again
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	there, lookups := a.volume, 0
	a.volume = func(root string) (mount.Volume, error) {
		if lookups++; lookups > 1 {
			cancel()
		}
		return there(root)
	}
	out, err := a.auditJSON(ctx)
	if !errors.Is(err, context.Canceled) || lookups != 2 {
		t.Errorf("err = %v after %d lookups", err, lookups)
	}
	equal(t, out, `{"schema":1,"command":"audit","status":"error","data":null,"warnings":[],"error":{"code":"interrupted","message":"the audit was stopped: context canceled"}}`+"\n")
}

func TestJSON_AuditOnlyCopyIsAway(t *testing.T) {
	a := archived(t, "old")
	a.change(moves.Removing, moves.Done)
	a.must(os.RemoveAll(a.base + "/home/old"))
	a.volume = missing
	out, err := a.auditJSON(t.Context())
	if err != nil {
		t.Error(err)
	}
	equal(t, out, `{"schema":1,"command":"audit","status":"ok","data":{"compared_by":"size-and-time","unavailable_drives":[{"path":`+quoted(t, a.base+"/drive")+
		`,"left_during_audit":false,"move_count":1,"file_count":3,"maybe_only_copy_count":1,"message":"file does not exist"}],"moves":[]},"warnings":[{"code":"drive-unavailable","message":`+
		quoted(t, "The drive for "+a.base+"/drive isn't connected, or another one is there.")+`}],"error":null}`+"\n")
}

func TestJSON_AuditDrives(t *testing.T) {
	a := archived(t, "old", "photos/*")
	a.volume = missing
	drive := `"unavailable_drives":[{"path":` + quoted(t, a.base+"/drive")
	out, err := a.auditJSON(t.Context())
	if err != nil {
		t.Error(err)
	}
	has(t, out, `"status":"ok"`, drive+`,"left_during_audit":false,"move_count":2,"file_count":5,"maybe_only_copy_count":0,"message":"file does not exist"}],"moves":[]}`)

	a.must(os.RemoveAll(a.base + "/home/old"))
	out, err = a.auditJSON(t.Context())
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `"maybe_only_copy_count":1,`, `"drive_available":false,"match_count":null,"findings":[{"kind":"original-not-found","level":"fail",`)
	// In the program itself nothing is mounted there either, and it prints the same.
	text, stderr, code := diskmap(t, "audit", "--json")
	if stderr != "diskmap: the audit found problems\n" || code != 1 {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	has(t, text, `"status":"problems"`, drive, `"kind":"original-not-found"`)
}

func TestJSON_AuditDriveLeavesMeanwhile(t *testing.T) {
	a := archived(t, "photos/*")
	a.must(os.Remove(a.base + "/drive/photos/a"))
	there, lookups := a.volume, 0
	a.volume = func(root string) (mount.Volume, error) {
		if lookups++; lookups > 1 {
			return missing(root)
		}
		return there(root)
	}
	out, err := a.auditJSON(t.Context())
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `"left_during_audit":true,"move_count":1,"file_count":2,`, `"moves":[]`)
}

func TestJSON_MovesAndAuditErrors(t *testing.T) {
	a := archived(t, "old")
	unreadable := func() string {
		t.Helper()
		a.write("data/moves.db", "garbage")
		a.write("conf/moves.db", "garbage")
		_, err := moves.Read(a.base+"/data", a.base+"/conf/config.toml")
		if err == nil {
			t.Fatal("the record can be read")
		}
		return err.Error()
	}
	for _, tc := range []struct{ args, code, message string }{
		{"audit --json OTHER", "failed", `the record has no move "OTHER"`},
		{"audit --json a b", "usage", "usage: " + usageAudit},
		{"audit a --json", "usage", "usage: " + usageAudit},
		{"audit --wrong --json", "usage", "flag provided but not defined: -wrong"},
		{"moves --json a", "usage", "usage: " + usageMoves},
		{"moves --wrong --json", "usage", "flag provided but not defined: -wrong"},
		{"moves --json", "failed", ""},
		{"audit --json", "failed", ""},
	} {
		if tc.message == "" {
			tc.message = unreadable()
		}
		args := strings.Fields(tc.args)
		want := `{"schema":1,"command":"` + args[0] + `","status":"error","data":null,"warnings":[],"error":{"code":"` + tc.code + `","message":` + quoted(t, tc.message) + "}}\n"
		out, stderr, code := diskmap(t, args...)
		if out != want || code != 1 || !strings.HasSuffix(stderr, "diskmap: "+tc.message+"\n") {
			t.Errorf("%s: exit code %d, stderr %q, printed\n%swant\n%s", tc.args, code, stderr, out, want)
		}
		decoded(t, out)
	}
}

func TestJSON_AuditFailedWrite(t *testing.T) {
	a := archived(t, "old")
	args := []string{"--json"}
	if err := withJSONError(broken{}, "audit", args, auditMoves(t.Context(), args, a.volume, broken{})); err == nil {
		t.Error("no error")
	}
}

func TestJSON_MovedNamesThatAreNotUTF8(t *testing.T) {
	m := moves.Move{ID: "A", Source: "/home/me/caf\xe9", Destination: "/mnt/archive/caf\xe8", Root: "/mnt/\xe7", State: moves.Verified}
	field := func(name, shown, raw string) string {
		return `"` + name + `":{"path":"` + shown + `","path_base64":"` + base64.StdEncoding.EncodeToString([]byte(raw)) + `"}`
	}
	original, copied := field("original", "/home/me/caf\ufffd", m.Source), field("copy", "/mnt/archive/caf\ufffd", m.Destination)
	var out strings.Builder
	if err := writeJSON(&out, movesJSON(moves.List{Moves: []moves.Move{m}})); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), original, copied)
	out.Reset()
	res := apply.AuditResult{Away: []apply.Away{{Root: m.Root, Err: errors.New("caf\xe9")}}, Moves: []apply.Audited{{Move: m, Missing: []string{"\xe6"}}}}
	if err := writeJSON(&out, auditJSON(res, false)); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), original, copied,
		`"path_base64":"`+base64.StdEncoding.EncodeToString([]byte(m.Root))+`"`, `"path_base64":"`+base64.StdEncoding.EncodeToString([]byte(m.Destination+"/\xe6"))+`"`)
}
