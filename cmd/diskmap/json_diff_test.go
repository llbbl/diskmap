package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
)

// everyState indexes a folder of each state, and returns both indexes.
func everyState(t *testing.T) (before, after string) {
	t.Helper()
	data, err := filepath.EvalSymlinks(t.TempDir()) // a path in the arguments is resolved
	if err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "")
	before = indexed(t, data, scanEnd, map[string]int64{"gone": 30, "changed": 2, "locked": 9})
	return before, indexed(t, data, scanEnd+60, map[string]int64{"new": 40, "changed": 5, "locked": -1, "void": 0})
}

func TestDiff_Text(t *testing.T) {
	inUTC(t)
	before, after := everyState(t)
	want := "Old index " + before + `
  Scanned 2023-11-14 22:13, source walk, 3 files in 4 folders
  Root ~
New index ` + after + `
  Scanned 2023-11-14 22:14, source walk, 3 files in 5 folders
  Root ~

Overall change
    +4.0 GiB  41 GiB before, 45 GiB now  ~
  This includes the unknown folders below, so not all of it has to be real.

Added: 2 folders, +40 GiB
Removed: 1 folder, -30 GiB
Changed: 1 folder, +3.0 GiB
Unknown: 1 folder, 9.0 GiB in the old index and 0 B in the new one

Largest increases: 2 folders
     +40 GiB  added    ~/new
    +3.0 GiB  changed  ~/changed (only the files directly in it)
              2.0 GiB before, 5.0 GiB now.

Largest decreases: 1 folder
     -30 GiB  removed  ~/gone

Added or removed, without a size: 1 folder
         0 B  added    ~/void

Unknown, because the scans don't say enough: 1 folder
     unknown  ~/locked
              9.0 GiB in the old index and 0 B in the new one.
              New index: could not be read in full.

Sizes are allocated space. This comparison only read the indexes and changed
nothing.
`
	if out := compared(t); out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
}

func TestJSON_Diff(t *testing.T) {
	before, after := everyState(t)
	want := `{"schema":1,"command":"diff","status":"ok","data":{` +
		`"old":{"path":` + quoted(t, before) + `,"finished_at":"2023-11-14T22:13:20Z","source":"walk","file_count":3,"folder_count":4,"roots":[{"path":"/homes/me"}]},` +
		`"new":{"path":` + quoted(t, after) + `,"finished_at":"2023-11-14T22:14:20Z","source":"walk","file_count":3,"folder_count":5,"roots":[{"path":"/homes/me"}]},` +
		`"roots":[{"path":"/homes/me","old_bytes":44023414784,"new_bytes":48318382080,"change_bytes":4294967296}],"only_old":[],"only_new":[],` +
		`"states":{"added":{"total_count":2,"old_bytes":0,"new_bytes":42949672960,"change_bytes":42949672960},` +
		`"removed":{"total_count":1,"old_bytes":32212254720,"new_bytes":0,"change_bytes":-32212254720},` +
		`"changed":{"total_count":1,"old_bytes":2147483648,"new_bytes":5368709120,"change_bytes":3221225472},` +
		`"unknown":{"total_count":1,"old_bytes":9663676416,"new_bytes":0,"change_bytes":null}},` +
		`"increases":{"total_count":2,"old_bytes":2147483648,"new_bytes":48318382080,"change_bytes":46170898432,"truncated":false,"rows":[` +
		`{"path":"/homes/me/new","state":"added","files_only":false,"old_bytes":0,"new_bytes":42949672960,"change_bytes":42949672960,"old_problem":null,"new_problem":null,"incomplete":false},` +
		`{"path":"/homes/me/changed","state":"changed","files_only":true,"old_bytes":2147483648,"new_bytes":5368709120,"change_bytes":3221225472,"old_problem":null,"new_problem":null,"incomplete":false}]},` +
		`"decreases":{"total_count":1,"old_bytes":32212254720,"new_bytes":0,"change_bytes":-32212254720,"truncated":false,"rows":[` +
		`{"path":"/homes/me/gone","state":"removed","files_only":false,"old_bytes":32212254720,"new_bytes":0,"change_bytes":-32212254720,"old_problem":null,"new_problem":null,"incomplete":false}]},` +
		`"no_size":{"total_count":1,"old_bytes":0,"new_bytes":0,"change_bytes":0,"truncated":false,"rows":[` +
		`{"path":"/homes/me/void","state":"added","files_only":false,"old_bytes":0,"new_bytes":0,"change_bytes":0,"old_problem":null,"new_problem":null,"incomplete":false}]},` +
		`"unknown":{"total_count":1,"old_bytes":9663676416,"new_bytes":0,"change_bytes":null,"truncated":false,"rows":[` +
		`{"path":"/homes/me/locked","state":"unknown","files_only":false,"old_bytes":9663676416,"new_bytes":0,"change_bytes":null,"old_problem":null,"new_problem":"unreadable","incomplete":false}]}},` +
		`"warnings":[],"error":null}` + "\n"
	for _, args := range [][]string{{"diff", "--json"}, {"diff", "--json", "--all", before, after}} {
		out, stderr, code := diskmap(t, args...)
		if out != want || stderr != "" || code != 0 {
			t.Errorf("%v: exit code %d, stderr %q, printed\n%swant\n%s", args, code, stderr, out, want)
		}
		decoded(t, out)
	}

	got := decoded(t, compared(t, "--json", after, before))["warnings"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["code"] != "reversed" || got[0].(map[string]any)["message"] != diff.Explain(diff.Reversed) {
		t.Errorf("warnings = %v", got)
	}
}

func TestJSON_DiffWithoutChanges(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	before, after := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd, nil)
	const total = `"total_count":0,"old_bytes":0,"new_bytes":0,"change_bytes":`
	const side = `,"finished_at":"2023-11-14T22:13:20Z","source":"walk","file_count":0,"folder_count":1,"roots":[{"path":"/homes/me"}]}`
	const rows = `,"truncated":false,"rows":[]}`
	want := `{"schema":1,"command":"diff","status":"ok","data":{"old":{"path":` + quoted(t, before) + side + `,"new":{"path":` + quoted(t, after) + side +
		`,"roots":[{"path":"/homes/me","old_bytes":0,"new_bytes":0,"change_bytes":0}],"only_old":[],"only_new":[],` +
		`"states":{"added":{` + total + `0},"removed":{` + total + `0},"changed":{` + total + `0},"unknown":{` + total + `null}},` +
		`"increases":{` + total + `0` + rows + `,"decreases":{` + total + `0` + rows + `,"no_size":{` + total + `0` + rows + `,"unknown":{` + total + `null` + rows + `},"warnings":[],"error":null}` + "\n"
	for _, args := range [][]string{{"--json"}, {"--json", "--all"}} {
		if out := compared(t, args...); out != want {
			t.Errorf("%v: printed\n%swant\n%s", args, out, want)
		}
	}
	decoded(t, want)
}

func TestJSON_DiffIsCutLikeTheText(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	after := map[string]int64{}
	for i := range 12 {
		after[fmt.Sprintf("new-%02d", i)] = 20 - int64(i)
	}
	indexed(t, data, scanEnd, nil)
	indexed(t, data, scanEnd+60, after)
	for _, want := range []int{10, 12} {
		args := []string{"--json", "--all"}[:1+want/12]
		paths, total, cut := rowsOf(t, compared(t, args...), "increases")
		if len(paths) != want || total != 12 || cut != (want == 10) {
			t.Errorf("%v: %d of %d rows, cut = %v", args, len(paths), total, cut)
		}
		for i, path := range paths {
			if path != fmt.Sprintf("/homes/me/new-%02d", i) {
				t.Errorf("%v: row %d is %s", args, i, path)
			}
		}
	}
}

func TestJSON_DiffRootsOfOneSide(t *testing.T) {
	c := &diff.Comparison{OnlyOld: []string{"/mnt/archive"}, OnlyNew: []string{"/home/me/caf\xe9"}, Old: index.Summary{Source: "gdu"}}
	result, err := diffJSON("/home/me/a.db", "/home/me/b.db", c, true)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := writeJSON(&out, result); err != nil {
		t.Fatal(err)
	}
	const want = `"only_old":[{"path":"/mnt/archive"}],"only_new":[{"path":"/home/me/caf` + "\ufffd" + `","path_base64":"L2hvbWUvbWUvY2Fm6Q=="}]`
	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), `"finished_at":null,"source":"gdu"`) {
		t.Errorf("printed\n%swithout\n%s", &out, want)
	}
	decoded(t, out.String())
}

func TestJSON_DiffRowWithAProblemAndMissingContents(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	for _, scope := range []*index.Scope{nil, {OneFilesystem: true}} { // without one, the old index doesn't say what it lacks
		time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
		w, err := index.Create(data)
		if err != nil {
			t.Fatal(err)
		}
		err = w.AddDir(index.Dir{ID: 1, Name: "/homes/me"})
		if scope != nil {
			err = errors.Join(err, w.AddDir(index.Dir{ID: 2, Parent: 1, Name: "new"}), w.AddFile(index.File{Dir: 2, Name: "x", Allocated: 4096}),
				w.AddDir(index.Dir{ID: 3, Parent: 2, Name: "locked"}), w.AddSkip(3, index.Unreadable))
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/homes/me"}, FinishedAt: scanEnd, Scope: scope}); err != nil {
			t.Fatal(err)
		}
	}
	has(t, compared(t, "--json"), `"rows":[{"path":"/homes/me/new","state":"unknown","files_only":false,"old_bytes":0,"new_bytes":4096,"change_bytes":null,`+
		`"old_problem":"not-recorded","new_problem":null,"incomplete":true}]`, `"warnings":[{"code":"old-not-recorded","message":`)
}
