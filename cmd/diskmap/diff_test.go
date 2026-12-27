package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
)

// indexed writes an index of /homes/me to dataDir, with one file in each folder. A size below zero
// marks a folder that couldn't be read.
func indexed(t *testing.T, dataDir string, end int64, gib map[string]int64) string {
	t.Helper()
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	err = w.AddDir(index.Dir{ID: 1, Name: "/homes/me"})
	id := int64(1)
	for name, n := range gib {
		id++
		err = errors.Join(err, w.AddDir(index.Dir{ID: id, Parent: 1, Name: name}))
		if n < 0 {
			err = errors.Join(err, w.AddSkip(id, index.Unreadable))
		} else {
			err = errors.Join(err, w.AddFile(index.File{Dir: id, Name: "x", Allocated: n << 30}))
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/homes/me"}, FinishedAt: end, Scope: &index.Scope{OneFilesystem: true}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func compared(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := printDiff(t.Context(), args, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// contents returns every file in dir with what it holds.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, path := range list(t, dir) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = string(data)
	}
	return files
}

func TestDiff_Prints(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	t.Setenv("HOME", "/homes/me")
	before := map[string]int64{"gone": 30, "changed": 2, "locked": 9, "same": 1}
	after := map[string]int64{"bad\x1b[2J\u202e": 40, "changed": 5, "locked": -1, "same": 1}
	for i := range 12 {
		after[fmt.Sprintf("new-%02d", i)] = 1
	}
	first, second := indexed(t, data, scanEnd, before), indexed(t, data, scanEnd+60, after)
	files := contents(t, data)
	out := compared(t)
	for _, want := range []string{
		"Old index " + first + "\n  Scanned 2023-11-1", ", source walk, 4 files in 5 folders\n  Root ~\nNew index " + second + "\n",
		"\nOverall change\n     +16 GiB  42 GiB before, 58 GiB now  ~\n  This includes the unknown folders below",
		"\nAdded: 13 folders, +52 GiB\nRemoved: 1 folder, -30 GiB\nChanged: 1 folder, +3.0 GiB\nUnknown: 1 folder, 9.0 GiB in the old index and 0 B in the new one\n",
		"\nLargest increases: 14 folders\n     +40 GiB  added    ~/bad\\x1b[2J\\u202e\n    +3.0 GiB  changed  ~/changed (only the files directly in it)\n              2.0 GiB before, 5.0 GiB now.\n",
		"\n  and 4 more, +4.0 GiB\n",
		"\nLargest decreases: 1 folder\n     -30 GiB  removed  ~/gone\n",
		"\nUnknown, because the scans don't say enough: 1 folder\n     unknown  ~/locked\n              9.0 GiB in the old index and 0 B in the new one.\n              New index: could not be read in full.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	for _, bad := range []string{"Warning", "saved", "freed", " moved", "~/same", "\x1b", "\u202e"} {
		if strings.Contains(out, bad) {
			t.Errorf("has %q", bad)
		}
	}
	for line := range strings.Lines(out) {
		if n := utf8.RuneCountInString(line) - 1; n > 80 && !strings.Contains(line, " index "+data) {
			t.Errorf("%d columns: %q", n, line)
		}
	}
	if t.Failed() {
		t.Log("\n" + out)
	}
	if all := compared(t, "--all", first, data+"/current.db"); strings.Contains(all, " more, ") || strings.Count(all, "~/new-") != 12 {
		t.Errorf("--all printed\n%s", all)
	}
	if back := compared(t, second, first); !strings.Contains(back, "Warning: The first index is newer") || !strings.Contains(back, "\nAdded: 1 folder, +30 GiB\nRemoved: 13 folders, -52 GiB\n") {
		t.Errorf("swapped sides printed\n%s", back)
	}
	if !maps.Equal(contents(t, data), files) {
		t.Error("data_dir changed")
	}
}

func TestDiff_WarningsFitTheTerminal(t *testing.T) {
	var p printer
	for _, w := range []diff.Warning{diff.Reversed, diff.OldNotRecorded, diff.NewNotRecorded, diff.ExcludesChanged, diff.FilesystemsChanged, diff.OtherDrive, diff.HardLinks} {
		if diff.Explain(w) == string(w) {
			t.Errorf("%s has no explanation", w)
		}
		p.line(0, "Warning: %s", diff.Explain(w))
	}
	for line := range strings.Lines(p.String()) {
		if len(line) > 81 {
			t.Errorf("too long: %q", line)
		}
	}
}

func TestDiff_NeedsTwoIndexes(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	for n := range 3 {
		err := printDiff(t.Context(), nil, io.Discard)
		if n == 2 && err != nil || n < 2 && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("has %d. Make one with \"diskmap scan", n))) {
			t.Errorf("%d indexes: err = %v", n, err)
		}
		indexed(t, data, scanEnd, nil)
	}
	path := filepath.Join(data, "current.db")
	if err := printDiff(t.Context(), []string{path, path}, io.Discard); !errors.Is(err, diff.ErrSame) {
		t.Errorf("err = %v", err)
	}
	if err := printDiff(t.Context(), []string{path}, io.Discard); err == nil || !strings.HasPrefix(err.Error(), "usage: ") {
		t.Errorf("err = %v", err)
	}
}

func TestDiff_StoppedPrintsNothing(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	indexed(t, data, scanEnd, nil)
	indexed(t, data, scanEnd, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	if err := printDiff(ctx, nil, &out); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}

func TestDiff_EscapesUnknownReasons(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	first := indexed(t, data, scanEnd, map[string]int64{"locked": 1})
	second := indexed(t, data, scanEnd+60, map[string]int64{"locked": -1})
	db, err := sql.Open("sqlite", second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE skipped SET reason = char(27) || '[2J'")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{first, second}, {second, first}} {
		if out := compared(t, args...); strings.Contains(out, "\x1b") || !strings.Contains(out, `index: \x1b[2J.`) {
			t.Errorf("printed %q", out)
		}
	}
}

func TestIndexPair_TakesTheScansThatEndedLast(t *testing.T) {
	now := time.Now().Unix()
	for name, tc := range map[string]struct {
		starts []int   // position in ends of each index, in the order they start
		ends   []int64 // recorded times, in the order they finish; 0 is unknown
		want   [2]int  // positions in ends
	}{
		"one after the other":           {[]int{0, 1, 2}, []int64{now, now + 1, now + 2}, [2]int{1, 2}},
		"the first to start ends last":  {[]int{2, 0, 1}, []int64{now, now + 1, now + 2}, [2]int{1, 2}},
		"two that overlap":              {[]int{1, 0}, []int64{now, now + 1}, [2]int{0, 1}},
		"the same second":               {[]int{2, 0, 1}, []int64{now, now + 2, now + 2}, [2]int{1, 2}},
		"no times":                      {[]int{0, 1, 2}, []int64{0, 0, 0}, [2]int{1, 2}},
		"an old export imported last":   {[]int{0, 1, 2}, []int64{now - 20, now - 10, now - 90000}, [2]int{0, 1}},
		"an export without a time last": {[]int{0, 1, 2}, []int64{now - 20, now - 10, 0}, [2]int{1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			setup(t, data, "")
			writers := make([]*index.Writer, len(tc.ends))
			for _, i := range tc.starts {
				time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
				w, err := index.Create(data)
				if err != nil {
					t.Fatal(err)
				}
				if err := w.AddDir(index.Dir{ID: 1, Name: "/r"}); err != nil {
					t.Fatal(err)
				}
				writers[i] = w
			}
			paths := make([]string, len(tc.ends))
			for i, w := range writers {
				res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/r"}, FinishedAt: tc.ends[i]})
				if err != nil {
					t.Fatal(err)
				}
				paths[i] = res.Path
			}
			before, after, err := indexPair(nil)
			if err != nil || before != paths[tc.want[0]] || after != paths[tc.want[1]] {
				t.Errorf("got %s and %s of %q, err = %v", before, after, paths, err)
			}
		})
	}
}

func TestDiff_NamesAnUnreadableNewestIndex(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	indexed(t, data, scanEnd, nil)
	indexed(t, data, scanEnd+1, nil)
	path := indexed(t, data, scanEnd+2, nil)
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := printDiff(t.Context(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("err = %v", err)
	}
}

func TestCommands_RelativePaths(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	first, second := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd+1, nil)
	t.Chdir(data)
	compared(t, filepath.Base(first), filepath.Base(second))
	path := filepath.Join("..", filepath.Base(data), filepath.Base(second))
	if err := classifyIndex(t.Context(), []string{path}, io.Discard); err != nil {
		t.Error(err)
	}
	if err := printReport(t.Context(), []string{path}, nil, io.Discard); err != nil {
		t.Error(err)
	}
}
