package main

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
)

const mib = 1 << 20

// repeated writes an index of a folder that doesn't exist, and a newer one of a destination.
func repeated(t *testing.T) (data, path string) {
	t.Helper()
	data = presentable(t)
	path = listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil,
		listedFile{"docs/a", 3 * mib, scanEnd, 0}, listedFile{"docs/b", 3 * mib, scanEnd, 0}, listedFile{"music/c", 3 * mib, scanEnd, 0},
		listedFile{"docs/d", mib, scanEnd, 0}, listedFile{"music/e", mib, scanEnd, 0},
		listedFile{"docs/f", mib - 1, scanEnd, 0}, listedFile{"docs/g", mib - 1, scanEnd, 0},
		listedFile{"docs/single", 5 * mib, scanEnd, 0}, listedFile{"docs/link", 5 * mib, scanEnd, unix.S_IFLNK},
		listedFile{"docs/empty", 0, scanEnd, 0}, listedFile{"music/empty", 0, scanEnd, 0})
	listing(t, data, "/mnt/archive", index.Scan{FinishedAt: scanEnd + 60, Destination: "nas"}, nil,
		listedFile{"x", 5 * mib, scanEnd, 0}, listedFile{"y", 5 * mib, scanEnd, 0})
	return data, path
}

func duplicated(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := printDuplicates(t.Context(), args, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestDuplicates_Text(t *testing.T) {
	data, path := repeated(t)
	before := tree(t, data)
	head := "Index " + path + "\n  Scanned 2023-11-14 22:13\n"
	const note = `Files with the same size, from the scan alone. No file was read, so none of them
is known to be a duplicate.
`
	equal(t, duplicated(t), head+note+
		`  Regular files of 1.0 MiB or more, hard links counted once: 5 files in 2 sizes,
  11 MiB
  Empty files, not counted above: 2
`)
	equal(t, duplicated(t, "--min-size", "1 B", "/homes/me/docs", "/homes/me/music/"), head+"  Only below ~/docs\n  Only below ~/music\n"+note+
		`  Regular files of 1 B or more, hard links counted once: 7 files in 3 sizes, 13
  MiB
  Empty files, not counted above: 2
`)
	equal(t, duplicated(t, "--min-size=4MiB", "/homes/me/music"), head+"  Only below ~/music\n"+note+
		`  Regular files of 4.0 MiB or more, hard links counted once: none
  Empty files, not counted above: 1
`)
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestDuplicates_JSON(t *testing.T) {
	data, path := repeated(t)
	before := tree(t, data)
	want := func(least, folders, candidates, empty string) string {
		return `{"schema":1,"command":"duplicates","status":"ok","data":{"index":{"path":` + quoted(t, path) + `},"finished_at":"2023-11-14T22:13:20Z","compared_by":"size",` +
			`"message":"Files with the same size, from the scan alone. No file was read, so none of them is known to be a duplicate.",` +
			`"min_size_bytes":` + least + `,"folders":[` + folders + `],"candidates":{` + candidates + `},"empty_file_count":` + empty + `,` +
			`"complete":null,"read_bytes":null,"unmatched":null,"groups":null,"not_compared":null,"space":null},"warnings":[],"error":null}` + "\n"
	}
	all := want("1048576", "", `"file_count":5,"size_count":2,"size_bytes":11534336`, "2")
	out, stderr, code := diskmap(t, "duplicates", "--json")
	if out != all || stderr != "" || code != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", code, stderr, out, all)
	}
	decoded(t, out)
	equal(t, duplicated(t, "--json", "--min-size", "2 MiB", "/homes/me/docs"),
		want("2097152", `{"path":"/homes/me/docs"}`, `"file_count":2,"size_count":1,"size_bytes":6291456`, "1"))
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

// The index has the real path of a scanned folder, and the argument can lead there in another way.
func TestDuplicates_ResolvesAFolder(t *testing.T) {
	data := presentable(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(base, "real", "docs"), 0o700), os.Symlink("real", filepath.Join(base, "link"))); err != nil {
		t.Fatal(err)
	}
	listing(t, data, filepath.Join(base, "real"), index.Scan{FinishedAt: scanEnd}, nil, listedFile{"docs/a", mib, scanEnd, 0}, listedFile{"docs/b", mib, scanEnd, 0})
	t.Chdir(base)
	for _, folder := range []string{"link/docs", "./real", filepath.Join(base, "link")} {
		has(t, duplicated(t, "--json", folder), `"file_count":2`, `"folders":[{"path":`+strings.TrimSuffix(quoted(t, filepath.Join(base, "real")), `"`))
	}
}

func TestDuplicates_Errors(t *testing.T) {
	data := presentable(t)
	if err := printDuplicates(t.Context(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "there is no current index") {
		t.Errorf("err = %v", err)
	}
	listing(t, data, "/homes/me", index.Scan{FinishedAt: scanEnd}, nil, listedFile{"docs/a", mib, scanEnd, 0})
	for _, tc := range []struct {
		want  string
		usage bool
		args  []string
	}{
		{"must be at least 1 byte", true, []string{"--min-size", "0"}},
		{"must be at least 1 byte", true, []string{"--min-size", "0.5 B"}},
		{"needs a unit", true, []string{"--min-size", "500"}},
		{"is not a size", true, []string{"--min-size", "-1 MB"}},
		{"is not a size", true, []string{"--min-size", "1,5 GiB"}},
		{"is not a size", true, []string{"--min-size", "big"}},
		{"is not a size", true, []string{"--min-size="}},
		{"flag needs an argument", true, []string{"--min-size"}},
		{"flag provided but not defined: -check", true, []string{"--check"}},
		{"the name of a folder is empty", true, []string{""}},
		{"/mnt/archive is outside the scanned folders, which are: /homes/me", false, []string{"/homes/me", "/mnt/archive"}},
		{"the scan lists no folder /homes/me/typo", false, []string{"/homes/me/typo"}},
	} {
		var out strings.Builder
		err := printDuplicates(t.Context(), tc.args, &out)
		if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() > 0 {
			t.Errorf("%q: err = %v, printed %q", tc.args, err, out.String())
		}
		if _, usage := errors.AsType[usageError](err); usage != tc.usage {
			t.Errorf("%q: usage error: %v", tc.args, usage)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := printDuplicates(ctx, nil, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// The output must never read as if a file could go.
func TestDuplicates_SuggestsNoRemoval(t *testing.T) {
	repeated(t)
	for _, out := range []string{duplicated(t), duplicated(t, "--json"), duplicated(t, "/homes/me/docs")} {
		for _, word := range []string{"safe", "delete", "remove", "backed up", "backup", "--check"} {
			if strings.Contains(strings.ToLower(out), word) {
				t.Errorf("%q is in\n%s", word, out)
			}
		}
	}
}
