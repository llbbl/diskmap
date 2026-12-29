package main

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// budgeted points the config at dataDir, with the lines in budget under [history].
func budgeted(t *testing.T, dataDir, budget string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, fmt.Appendf(nil, "data_dir = %q\n[history]\n%s\n", dataDir, budget), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", path)
	t.Setenv("HOME", "/homes/me")
}

// historyOf also checks that listing changes nothing in dataDir.
func historyOf(t *testing.T, dataDir string) string {
	t.Helper()
	before := tree(t, dataDir)
	var out strings.Builder
	if err := listHistory(nil, &out); err != nil {
		t.Fatal(err)
	}
	if after := tree(t, dataDir); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	return out.String()
}

func sizeOf(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func TestHistory_ListsScansWithSizesAndTotal(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	// The first one to start ended last.
	newest := indexed(t, data, scanEnd+7200, map[string]int64{"a": 10, "b": 3})
	oldest := indexed(t, data, scanEnd, map[string]int64{"a": 12})
	middle := indexed(t, data, scanEnd+3600, map[string]int64{"a": 10})
	const leftover = 5 << 20
	partial := filepath.Join(data, "index-20000101-000000.000.db.partial-1")
	if err := os.Mkdir(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(partial, "index.db"), filepath.Join(data, "moves.db")} {
		if err := os.WriteFile(path, make([]byte, leftover), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	total := sizeOf(t, newest) + sizeOf(t, oldest) + sizeOf(t, middle) + leftover
	row := func(path string, end int64, rest string) string {
		size := text.Size(sizeOf(t, path))
		return fmt.Sprintf("  %s  %s  %-*s  %s", time.Unix(end, 0).Format("2006-01-02 15:04"), rest, max(5, len(size)), size, filepath.Base(path))
	}
	want := strings.Join([]string{
		"Scan history: 3 scans, " + text.Size(total) + " of the 10 GiB budget",
		fmt.Sprintf("  Ended             Files  Used    Change    %-*s  Name", max(5, len(text.Size(sizeOf(t, newest)))), "Index"),
		row(newest, scanEnd+7200, "2      13 GiB  +3.0 GiB"),
		row(middle, scanEnd+3600, "1      10 GiB  -2.0 GiB") + "  current",
		row(oldest, scanEnd, "1      12 GiB          "),
	}, "\n") + "\n"
	if out := historyOf(t, data); out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
}

func TestHistory_WarnsOnlyOverTheBudget(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	used := sizeOf(t, indexed(t, data, scanEnd, nil))
	for budget, want := range map[string]string{
		"":                                     " of the 10 GiB budget\n",
		"budget = 0":                           ", no budget\n",
		fmt.Sprintf("budget = '%d B'", used):   " of the " + text.Size(used) + " budget\n",
		fmt.Sprintf("budget = '%d B'", used-1): " of the " + text.Size(used-1) + " budget\n",
	} {
		budgeted(t, data, budget)
		out := historyOf(t, data)
		if !strings.HasPrefix(out, "Scan history: 1 scan, "+text.Size(used)+want) {
			t.Errorf("%s: printed\n%s", budget, out)
		}
		over := strings.Contains(budget, fmt.Sprint(used-1))
		flat := strings.ReplaceAll(out, "\n", " ")
		if warned := strings.Contains(out, "Warning"); warned != over || over && !strings.Contains(flat, ", 1 B over the "+text.Size(used-1)+" budget. diskmap deletes nothing on its own.") {
			t.Errorf("%s: printed\n%s", budget, out)
		}
	}
}

func TestHistory_GroupsScansByFolders(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	other := func(end int64, roots ...string) {
		t.Helper()
		time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
		w, err := index.Create(data)
		if err != nil {
			t.Fatal(err)
		}
		for i, root := range roots {
			if err := w.AddDir(index.Dir{ID: int64(i + 1), Name: root}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := w.Finish(index.Scan{Source: "walk", Roots: roots, FinishedAt: end}); err != nil {
			t.Fatal(err)
		}
	}
	indexed(t, data, scanEnd, map[string]int64{"a": 1})
	damaged := indexed(t, data, scanEnd+1, nil)
	if err := os.WriteFile(damaged, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	indexed(t, data, scanEnd+2, map[string]int64{"a": 3})
	other(scanEnd+3, "/srv/b\x1b", "/srv/a")
	other(scanEnd+4, "/srv/a", "/srv/b\x1b")
	out := historyOf(t, data)
	for title, scans := range map[string]int{"~": 2, `/srv/a, /srv/b\x1b`: 2, "unknown folders": 1} {
		_, group, _ := strings.Cut(out, "\nScanned "+title+"\n")
		group, _, _ = strings.Cut(group, "\n\n")
		if n := strings.Count(group, "  index-"); n != scans {
			t.Errorf("%s has %d scans, want %d, printed\n%s", title, n, scans, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("printed %q", out)
	}
}

func TestHistory_WithoutScans(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	if out := historyOf(t, data); out != "No scans yet. Make one with \"diskmap scan [folder...]\"\n" {
		t.Errorf("printed %q", out)
	}
	missing := filepath.Join(data, "archive")
	budgeted(t, missing, "")
	var out strings.Builder
	if err := listHistory(nil, &out); err == nil || err.Error() != "data_dir "+missing+" does not exist; drive not mounted?" || out.Len() != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("data_dir was made: %v", err)
	}
	if err := listHistory([]string{"x"}, &out); err == nil || err.Error() != "usage: "+usageHistory {
		t.Errorf("err = %v", err)
	}
}

func TestDiff_FindsNamesInTheHistory(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	first, second := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd+1, nil)
	t.Chdir(t.TempDir())
	if out := compared(t, filepath.Base(first), "current.db"); !strings.Contains(out, "New index ") || !strings.Contains(out, filepath.Base(second)) {
		t.Errorf("printed\n%s", out)
	}
	for _, arg := range []string{"index-gone.db", "./" + filepath.Base(first)} {
		if _, err := findIndex(arg); !os.IsNotExist(err) {
			t.Errorf("%s: err = %v", arg, err)
		}
	}
	budgeted(t, filepath.Join(data, "archive"), "")
	if _, err := findIndex(filepath.Base(first)); err == nil || !strings.Contains(err.Error(), "drive not mounted?") {
		t.Errorf("err = %v", err)
	}
}

func TestHistory_SkipsAnUnreadableScanInChange(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	// An index that can't be read is placed by the time in its name, which is now.
	now := time.Now().Unix()
	indexed(t, data, now-10, map[string]int64{"a": 1})
	damaged := indexed(t, data, now, nil)
	if err := os.WriteFile(damaged, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	indexed(t, data, now+10, map[string]int64{"a": 3})
	out := historyOf(t, data)
	lines := strings.Split(out, "\n")
	if strings.Contains(out, "Scanned") || !strings.Contains(lines[2], "  3.0 GiB  +2.0 GiB  ") ||
		!strings.HasSuffix(lines[3], filepath.Base(damaged)+"  can't be read") || !strings.Contains(lines[4], "  1.0 GiB  ") {
		t.Errorf("printed\n%s", out)
	}
	if strings.Count(out, "\nWarning: ") != 1 || !strings.Contains(out, "\n\nWarning: index can't be read: "+damaged+": ") {
		t.Errorf("printed\n%s", out)
	}
}

func TestHistory_SaysWhyAnIndexCantBeRead(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	newer := indexed(t, data, scanEnd, nil)
	db, err := sql.Open("sqlite", newer)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("PRAGMA user_version = 99")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	strange := filepath.Join(data, "index-\x1b[2J\n.db")
	if err := os.WriteFile(strange, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := historyOf(t, data)
	for _, want := range []string{
		"\nWarning: " + newer + ": schema version 99 instead of ", index.ErrIncompatible.Error() + "\n",
		`  index-\x1b[2J\n.db  can't be read` + "\n", "\nWarning: index can't be read: " + data + `/index-\x1b[2J\n.db: `,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing, printed\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("printed %q", out)
	}
}

func TestHistory_WithoutAnEndTime(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	indexed(t, data, 0, map[string]int64{"a": 1})
	if out := historyOf(t, data); !strings.Contains(out, "\n  -      1      1.0 GiB  ") || strings.Contains(out, "Warning") {
		t.Errorf("printed\n%s", out)
	}
}

func TestHistory_LeftoversWithoutScans(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every folder")
	}
	data := t.TempDir()
	budgeted(t, data, "budget = '1 KiB'")
	closed := filepath.Join(data, "index-20000101-000000.000.db.partial-1")
	if err := errors.Join(os.Mkdir(closed, 0o700), os.WriteFile(filepath.Join(data, "index-20000101-000000.000.db.partial"), make([]byte, 3<<10), 0o600)); err != nil {
		t.Fatal(err)
	}
	const none = "No scans yet. Make one with \"diskmap scan [folder...]\"\n\nWarning: "
	if out := historyOf(t, data); out != none+"Scan history uses 3.0 KiB, 2.0 KiB over the 1.0 KiB budget. diskmap\ndeletes nothing on its own.\nTo see what could go, run: diskmap prune\n" {
		t.Errorf("printed\n%s", out)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) // TempDir has to remove it
	printed := func() string {
		t.Helper()
		var out strings.Builder
		if err := listHistory(nil, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	want := none + "The total size is incomplete: open " + closed + ": permission denied\n\nWarning: Scan history uses at least 3.0 KiB, at least 2.0 KiB over the 1.0 KiB budget."
	if out := strings.ReplaceAll(printed(), "\nbudget", " budget"); !strings.HasPrefix(out, want) {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
	budgeted(t, data, "")
	indexed(t, data, scanEnd, nil)
	if out := printed(); !strings.HasPrefix(out, "Scan history: 1 scan, at least ") || strings.Count(out, "Warning") != 1 || !strings.Contains(out, "  index-") {
		t.Errorf("printed\n%s", out)
	}
}

func TestDiff_NamesAMissingIndex(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	name := filepath.Base(indexed(t, data, scanEnd, nil))
	t.Chdir(t.TempDir())
	if err := os.Symlink("gone", name); err != nil {
		t.Fatal(err)
	}
	if path, err := findIndex(name); !os.IsNotExist(err) {
		t.Errorf("a broken link led to %q, %v", path, err)
	}
	t.Setenv("DISKMAP_CONFIG", filepath.Join(data, "none.toml"))
	if _, err := findIndex("index-typo.db"); err == nil || !strings.Contains(err.Error(), "index-typo.db") || strings.Contains(err.Error(), "config") {
		t.Errorf("err = %v", err)
	}
}
