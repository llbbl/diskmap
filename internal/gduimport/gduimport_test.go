package gduimport

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/index"
)

func TestRead_BuildsAnIndex(t *testing.T) {
	const export = `[1,2,{"timestamp":1700000000},[{"name":"/r"},
{"name":"File","asize":1,"dsize":512,"mtime":-42},{"name":"file","asize":2,"dsize":1024},
{"name":"a","asize":4,"dsize":2048,"ino":7,"hlnkc":true},
[{"name":"mount","dev":5},{"name":"b","asize":8,"dsize":4096,"ino":7,"hlnkc":true}]]]`
	dir := t.TempDir()
	w, err := index.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	scan, unreadable, err := Read(strings.NewReader(export), w)
	if err != nil || unreadable != 0 {
		t.Fatalf("unreadable = %d, err = %v", unreadable, err)
	}
	if _, err := w.Finish(scan); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", filepath.Join(dir, "current.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var check, totals string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Errorf("integrity check = %q, %v", check, err)
	}
	err = db.QueryRow("SELECT concat_ws('|', bytes, allocated, files, newest_mtime) FROM dir_totals WHERE dir_id = 1").Scan(&totals)
	if want := "15|7680|4|-42"; err != nil || totals != want {
		t.Errorf("totals = %q, %v, want %q", totals, err, want)
	}
}

func TestRead_RefusesBadExports(t *testing.T) {
	for name, item := range map[string]string{
		"negative size": `{"name":"f","asize":-9}]]`,
		"path as name":  `{"name":"../other"}]]`,
		"null size":     `{"name":"f","asize":null}]]`,
		"cut off":       `{"name":"f"`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			w, err := index.Create(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := Read(strings.NewReader(`[1,2,{},[{"name":"/r"},`+item), w); err == nil || !strings.Contains(err.Error(), "near byte") {
				t.Errorf("err = %v, want one with a byte offset", err)
			}
			if err := w.Abort(); err != nil {
				t.Error(err)
			}
			if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
		})
	}
}
