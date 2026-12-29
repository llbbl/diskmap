package main

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const export = `[1,2,{"progname":"gdu","progver":"v6.0.0","timestamp":1700000000},
[{"name":"/root","gdu_asize":999,"gdu_dsize":999,"items":12,"mtime":500},
{"name":"top","asize":1,"dsize":10,"mtime":100},
{"name":"empty","mtime":100},
[{"name":"a","gdu_asize":999,"gdu_dsize":999,"items":5,"mtime":300,"later_field":{"x":[1,{}]}},
{"name":"h1","asize":2,"dsize":20,"mtime":100,"ino":7,"hlnkc":true},
{"name":"h2","asize":2,"dsize":20,"mtime":100,"ino":7,"hlnkc":true},
[{"name":"locked","gdu_asize":512,"gdu_dsize":0,"items":1,"dev":0,"read_error":true}
]],
[{"name":"b","gdu_asize":999,"gdu_dsize":999,"items":4,"mtime":200},
{"name":"h3","asize":2,"dsize":20,"mtime":100,"ino":7,"hlnkc":true},
{"name":"a\nb\t\"q\"\\\u0001\u0026\ufffd","asize":4,"dsize":40,"mtime":100},
{"name":"link","asize":8,"mtime":100,"notreg":true},
{"name":"raw ` + "\xff" + `","asize":16,"dsize":160,"mtime":100}]]]
`

// setup points the config at dataDir and writes body as the export file.
func setup(t *testing.T, dataDir, body string) string {
	t.Helper()
	dir := t.TempDir()
	config, file := filepath.Join(dir, "config.toml"), filepath.Join(dir, "export.json")
	if err := os.WriteFile(config, fmt.Appendf(nil, "data_dir = %q\n", dataDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", config)
	t.Setenv("HOME", dir)
	return file
}

func list(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestImport_WritesRowsAndTotals(t *testing.T) {
	data := t.TempDir()
	var out strings.Builder
	if err := importGDU(t.Context(), []string{setup(t, data, export)}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Indexed 8 files in 4 folders", "could not read 1 folders"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q lacks %q", out.String(), want)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(data, "current.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	query := func(q string) (got []string) {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		return got
	}
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"scan", "SELECT concat_ws('|', source, roots, started_at, finished_at, dirs, files) FROM scans",
			[]string{`gdu|["/root"]|1700000000|4|8`}},
		{"folder totals", `SELECT concat_ws('|', d.name, bytes, allocated, files, newest_mtime)
			FROM dirs d JOIN dir_totals ON dir_id = d.id ORDER BY d.id`,
			[]string{"/root|31|230|8|100", "a|2|20|2|100", "locked|0|0|0", "b|30|220|4|100"}},
		{"names", "SELECT f.name FROM files f JOIN dirs d ON d.id = dir_id WHERE d.name = 'b' ORDER BY f.rowid",
			[]string{"h3", "a\nb\t\"q\"\\\x01&\ufffd", "link", "raw \ufffd"}},
		{"hard links", "SELECT concat_ws('|', name, ino, nlink) FROM files WHERE ino IS NOT NULL ORDER BY rowid",
			[]string{"h1|7", "h2|7", "h3|7"}},
		{"unknown details", "SELECT count(*) FROM files, scans WHERE mode IS NULL AND destination IS NULL AND volume_uuid IS NULL",
			[]string{"8"}},
	} {
		if got := query(tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestImport_BadExportLeavesNothing(t *testing.T) {
	const head = `[1,2,{"timestamp":1},[{"name":"/r"},`
	bad := map[string]string{
		"empty":                "",
		"not json":             "hello",
		"not an export":        `{"name":"x"}`,
		"other version":        `[2,0,{},[{"name":"/r"}]]`,
		"no root":              `[1,2,{"timestamp":1}]`,
		"file as root":         `[1,2,{"timestamp":1},{"name":"/r"}]`,
		"size is text":         head + `{"name":"f","asize":"big"}]]`,
		"item is a number":     head + `5]]`,
		"file has no name":     head + `{"asize":5}]]`,
		"folder is empty":      head + `[]]]`,
		"extra data":           head + `{"name":"f"}]] []`,
		"items left out":       `[1,2,{"timestamp":1},[{"name":"/r","items":3},{"name":"f"}]]`,
		"missing comma":        head + `{"name":"f"}{"name":"g"}]]`,
		"negative size":        head + `{"name":"f","asize":-9}]]`,
		"negative disk size":   head + `{"name":"f","dsize":-10}]]`,
		"negative folder size": head + `[{"name":"d","dsize":-1}]]]`,
		"path as file name":    head + `{"name":"../other"}]]`,
		"path as folder name":  head + `[{"name":"a/b"}]]]`,
		"file named ..":        head + `{"name":".."}]]`,
		"folder named .":       head + `[{"name":"."}]]]`,
		"NUL in a name":        head + `{"name":"a\u0000b"}]]`,
		"null header":          `[1,2,null,[{"name":"/r"}]]`,
		"null timestamp":       `[1,2,{"timestamp":null},[{"name":"/r"}]]`,
		"null version":         `[1,null,{},[{"name":"/r"}]]`,
		"null file size":       head + `{"name":"f","asize":null}]]`,
		"null inode":           head + `{"name":"f","ino":null}]]`,
		"null folder time":     head + `[{"name":"d","mtime":null}]]]`,
		"null read_error":      head + `[{"name":"d","read_error":null}]]]`,
		"null item":            head + `null]]`,
	}
	for _, cut := range []int{20, len(export) / 2, len(export) - 2} {
		bad[fmt.Sprintf("cut at %d", cut)] = export[:cut]
	}

	data := t.TempDir()
	if err := importGDU(t.Context(), []string{setup(t, data, export)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := list(t, data)
	current, err := os.Readlink(filepath.Join(data, "current.db"))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) {
			err := importGDU(t.Context(), []string{setup(t, data, body)}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "near byte") {
				t.Errorf("error = %v, want one with a byte offset", err)
			}
			if after := list(t, data); !slices.Equal(after, before) {
				t.Errorf("data_dir has %q, want %q", after, before)
			}
			if now, _ := os.Readlink(filepath.Join(data, "current.db")); now != current {
				t.Errorf("current.db moved from %s to %s", current, now)
			}
		})
	}
}

func TestImport_MissingDataDirCreatesNothing(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "drive", "data")
	err := importGDU(t.Context(), []string{setup(t, data, export)}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "drive not mounted?") {
		t.Errorf("error = %v", err)
	}
	if got := list(t, base); len(got) != 0 {
		t.Errorf("created %q", got)
	}
}

// gdu names the device only on a folder where it changes; what is below inherits it.
func TestImport_HardLinksOnAnotherDevice(t *testing.T) {
	const body = `[1,2,{"timestamp":1},[{"name":"/r","later":null},
{"name":"a","asize":1,"dsize":512,"ino":7,"hlnkc":true},
[{"name":"mount","dev":5},
[{"name":"sub"},{"name":"b","asize":1,"dsize":1024,"ino":7,"hlnkc":true}]],
{"name":"d","asize":1,"dsize":512,"ino":7,"hlnkc":true}]]`
	data := t.TempDir()
	if err := importGDU(t.Context(), []string{setup(t, data, body)}, io.Discard); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(data, "current.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var got int64
	if err := db.QueryRow("SELECT allocated FROM dir_totals WHERE dir_id = 1").Scan(&got); err != nil || got != 1536 {
		t.Errorf("allocated = %d, %v, want 1536", got, err)
	}
}

func TestImport_PrintsTheSameText(t *testing.T) {
	const clean = `[1,2,{"timestamp":1},[{"name":"/r"},{"name":"f","asize":1,"dsize":1610612736}]]`
	for name, tc := range map[string]struct{ body, want string }{
		"all readable":      {clean, "Indexed 1 files in 1 folders, 1.5 GiB allocated, in TIME\nINDEX\n" + nothing},
		"unreadable folder": {export, "Indexed 8 files in 4 folders, 0.0 GiB allocated, in TIME\nINDEX\ngdu could not read 1 folders, so their contents are missing.\n" + nothing},
	} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			var out strings.Builder
			if err := importGDU(t.Context(), []string{setup(t, data, tc.body)}, &out); err != nil {
				t.Fatal(err)
			}
			to, err := os.Readlink(filepath.Join(data, "current.db"))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Replace(out.String(), filepath.Join(data, to), "INDEX", 1)
			got = regexp.MustCompile(`in [0-9.]+m?s\n`).ReplaceAllString(got, "in TIME\n")
			got = elapsed.ReplaceAllString(got, "Classified in TIME:")
			if got != tc.want {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}
