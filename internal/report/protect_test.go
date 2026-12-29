package report

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

// openProtected finds rows by their path in protected, which has the path in the config for each.
func openProtected(t *testing.T, protected map[string]string, search *FileSearch, items ...item) *Report {
	t.Helper()
	path := build(t, now, []string{"/"}, items...)
	classified(t, path, rules)
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, Files: search,
		Protected: func(path string, _ bool) string { return protected[path] }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestProtected_Folders(t *testing.T) {
	protected := map[string]string{"/a/node_modules": "/a", home + "/go/pkg/mod": home + "/go", home + "/Documents/old": home + "/Documents/old/taxes"}
	r := openProtected(t, protected, nil,
		file("/a/go.mod", 1, 100), file("/a/node_modules/x", 3*gib, 1), file("/b/go.mod", 1, 100), file("/b/node_modules/x", gib, 1),
		file(home+"/go/pkg/mod/x", 4*gib, 1), file(home+"/.npm/x", 2*gib, 1),
		file(home+"/Documents/old/x", 6*gib, 400), file(home+"/Documents/older/x", 5*gib, 400), file(home+"/Documents/new", 1, 1))
	for s, want := range map[Section]Total{Stale: {2, 4 * gib, 3 * gib}, Caches: {2, 6 * gib, 4 * gib}, Unused: {2, 11 * gib, 6 * gib}} {
		if got := r.Total(s, 0); got != want {
			t.Errorf("section %d = %v, want %v", s, got, want)
		}
	}
	marked := map[string]string{}
	for _, s := range []Section{Stale, Caches, Unused} {
		for _, row := range page(t, r, s) {
			if row.Protected == "" {
				if strings.Contains(row.Explanation, "protects") {
					t.Errorf("%+v", row)
				}
				continue
			}
			marked[row.Path] = row.Protected
			if row.Command != "" || strings.Contains(row.Explanation, "clean") ||
				!strings.HasSuffix(row.Explanation, "The config protects "+strings.Replace(row.Protected, home, "~", 1)+".") {
				t.Errorf("%+v", row)
			}
		}
	}
	delete(protected, "/a/node_modules")
	protected["/a"] = "/a"
	if !maps.Equal(marked, protected) {
		t.Errorf("marked = %q", marked)
	}
	if rows := page(t, r, Caches); rows[0].Explanation != "The config protects ~/go." || rows[1].Command == "" {
		t.Errorf("caches = %+v", rows)
	}
	for s, want := range map[Section]string{
		Stale:  "Stale build output: 2 projects, 4.0 GiB total, 3.0 GiB protected, 1.0 GiB eligible for cleanup, idle for more than 90 days",
		Caches: "Tool caches: 2 folders, 6.0 GiB total, 4.0 GiB protected, 2.0 GiB eligible for cleanup",
		Unused: "User data that may be unused: 2 folders, 11 GiB total, 6.0 GiB protected, 5.0 GiB eligible for cleanup",
	} {
		if title, _, _ := r.Text(s); title != want {
			t.Errorf("title = %q", title)
		}
	}
	if got := r.More(Stale, 0); got != "and 2 more, 4.0 GiB total, 3.0 GiB protected, 1.0 GiB eligible for cleanup" {
		t.Errorf("more = %q", got)
	}
	if got := r.More(Stale, 1); got != "and 1 more, 1.0 GiB" {
		t.Errorf("more = %q", got)
	}
}

func TestProtected_HardLinks(t *testing.T) {
	link := func(path string, size int64, ino uint64) item {
		return item{path: path, size: size, age: day, ino: ino}
	}
	r := openProtected(t, map[string]string{"/a/node_modules": "/a", "/b/node_modules": "/b"}, nil,
		file("/a/go.mod", 1, 100), link("/a/node_modules/x", 1000, 1), file("/a/node_modules/y", 1, 1),
		file("/b/go.mod", 1, 100), link("/b/node_modules/x", 1000, 1),
		file("/c/go.mod", 1, 100), link("/c/node_modules/x", 1000, 1), file("/c/node_modules/y", 20, 1))
	if got, want := r.Total(Stale, 0), (Total{3, 1021, 1001}); got != want {
		t.Errorf("total = %v, want %v", got, want)
	}
}

func TestProtected_AsksForFilesOnly(t *testing.T) {
	poetry := home + "/.cache/pypoetry"
	path := build(t, now, []string{"/"}, file(poetry+"/artifacts/x", 2, 500), file(poetry+"/x", 1, 500))
	classified(t, path, rules)
	var asked []string
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, Protected: func(path string, filesOnly bool) string {
		if filesOnly {
			asked = append(asked, path)
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if !slices.Equal(asked, []string{poetry}) {
		t.Errorf("asked = %q", asked)
	}
}

func TestProtected_LargeFiles(t *testing.T) {
	loads := home + "/Downloads"
	search := &FileSearch{Destinations: map[string]config.Destination{"nas": {Mirror: map[string]string{loads: "/nas"}}}}
	r := openProtected(t, map[string]string{loads + "/a": loads + "/a"}, search,
		file(loads+"/a", 3*gib, 500), file(loads+"/b", gib, 500), file(loads+"/new", 1, 1))
	rows := page(t, r, LargeFiles)
	if len(rows) != 2 || rows[0].Protected != loads+"/a" || rows[1].Protected != "" ||
		strings.Contains(rows[0].Explanation, "rchive route") || !strings.HasSuffix(rows[0].Explanation, ". The config protects ~/Downloads/a.") {
		t.Errorf("rows = %+v", rows)
	}
	const both = "2 files, 4.0 GiB total, 3.0 GiB protected, 1.0 GiB eligible for cleanup"
	title, above, _ := r.Text(LargeFiles)
	if title != "Large old files: "+both || !slices.Contains(above, "Not modified for more than 365 days: 2 files, 4.0 GiB") ||
		!strings.Contains(strings.Join(above, "\n"), "With an archive route: "+both+". Without one: none.") {
		t.Errorf("%q, %q", title, above)
	}
}

func TestProtected_BuildFoldersDecide(t *testing.T) {
	r := openProtected(t, map[string]string{"/app": "/app/notes", "/repo": "/repo/a", "/repo/a/node_modules": "/repo/a"}, nil,
		file("/app/go.mod", 1, 100), file("/app/node_modules/x", 7, 1),
		file("/repo/.git/HEAD", 1, 100), file("/repo/a/go.mod", 1, 100), file("/repo/a/node_modules/x", 5, 1),
		file("/repo/b/go.mod", 1, 100), file("/repo/b/node_modules/x", 9, 1), file("/repo/c/go.mod", 1, 100), file("/repo/c/node_modules/x", 1, 1))
	rows := page(t, r, Stale)
	same(t, "rows", lines(rows), "/repo 15", "/app 7")
	if rows[0].Protected != "/repo/a" || rows[1].Protected != "" {
		t.Errorf("rows = %+v", rows)
	}
	if got, want := r.Total(Stale, 0), (Total{2, 22, 15}); got != want {
		t.Errorf("total = %v, want %v", got, want)
	}
}

func TestProtected_CommandOfAnotherFolder(t *testing.T) {
	r := openProtected(t, map[string]string{home + "/go/pkg/mod": home + "/go", home + "/.cargo/registry": home + "/.cargo"}, nil,
		file(home+"/go/pkg/mod/x", 5, 1), file(home+"/.go/pkg/mod/x", 4, 1), item{path: home + "/.go/pkg/mod/y", skip: index.Unreadable},
		file(home+"/.npm/x", 3, 1), file(home+"/.cargo/registry/x", 2, 1), file(home+"/.gradle/caches/x", 1, 1))
	rows := page(t, r, Caches)
	want := []string{"The config protects ~/go.",
		"In use, don't clear wholesale. No cleanup command, because it could also clean ~/go, which the config protects. Contents are missing, so the size is a minimum.",
		"Its cleanup command removes only downloaded packages (_cacache), not _npx or _logs.",
		"The config protects ~/.cargo.", "In use, don't clear wholesale. No cleanup command is known."}
	for i, row := range rows {
		if row.Explanation != want[i] || (row.Command != "") != (i == 2) {
			t.Errorf("%s: %q, command %q", row.Path, row.Explanation, row.Command)
		}
	}
	if got, want := r.Total(Caches, 0), (Total{5, 15, 7}); got != want || rows[1].Protected != "" {
		t.Errorf("total = %v, want %v", got, want)
	}
}

func TestProtected_SectionsWithoutSavings(t *testing.T) {
	support := home + "/Library/Application Support"
	r := openProtected(t, map[string]string{"/a/node_modules": "/a", support: support, home + "/.npm": home + "/.npm"}, nil,
		file("/a/node_modules/x", gib, 1), file(support+"/x", 2*gib, 1),
		file(home+"/.npm/x", gib, 1), item{path: home + "/.npm/locked", skip: index.Unreadable})
	for s, want := range map[Section]string{Unclear: "and 1 more, 1.0 GiB", Review: "and 1 more, 2.0 GiB"} {
		if rows := page(t, r, s); len(rows) != 1 || rows[0].Protected == "" || !strings.Contains(rows[0].Explanation, "The config protects ") {
			t.Errorf("section %d: %+v", s, rows)
		}
		if got := r.More(s, 0); got != want {
			t.Errorf("section %d: %q", s, got)
		}
	}
	if got := page(t, r, Caches)[0].Explanation; got != "Contents are missing, so the size is a minimum. The config protects ~/.npm." {
		t.Errorf("cache: %q", got)
	}
}

func TestProtected_AnotherNameOfALargeFile(t *testing.T) {
	a, b := home+"/Downloads/a", home+"/Movies/b"
	old := func(path string, size int64, ino uint64) item {
		return item{path: path, size: size, age: 500 * day, ino: ino}
	}
	r := openProtected(t, map[string]string{b: b}, &FileSearch{}, old(a, 3*gib, 5), old(b, 3*gib, 5), old(home+"/Downloads/c", gib, 6), old(home+"/Movies/c", gib, 6),
		file(home+"/Downloads/new", 1, 1), file(home+"/Movies/new", 1, 1))
	rows := page(t, r, LargeFiles)
	if len(rows) != 2 || rows[0].Path != a || rows[0].Protected != b || rows[1].Protected != "" {
		t.Errorf("rows = %+v", rows)
	}
	if got, want := r.Total(LargeFiles, 0), (Total{2, 4 * gib, 3 * gib}); got != want {
		t.Errorf("total = %v, want %v", got, want)
	}
}

func TestProtected_LastUsedLongAgo(t *testing.T) {
	for name, tc := range map[string]struct {
		files   []string
		section Section
		want    string
	}{
		"folders": {[]string{"kept/a", "free/b"}, Unused, "Large files last used long ago: 2 folders, "},
		"files":   {[]string{"kept", "free"}, LargeFiles, "Last used long ago: 2 files, "},
	} {
		t.Run(name, func(t *testing.T) {
			at, path := live(t, tc.files...)
			r, err := Open(t.Context(), Request{Path: path, Home: at, Rules: rules, Files: &FileSearch{},
				LastUsed: func(_ context.Context, paths []string) (dates []time.Time, _ error) {
					return slices.Repeat([]time.Time{now.Add(-500 * day)}, len(paths)), nil
				},
				Protected: func(path string, _ bool) string {
					if path == at+"/kept" {
						return path
					}
					return ""
				}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			page(t, r, tc.section)
			_, above, _ := r.Text(tc.section)
			if want := tc.want + "3.0 GiB total, 2.0 GiB protected, 1.0 GiB eligible for cleanup. Last use unknown"; !strings.Contains(strings.Join(above, "\n"), want) {
				t.Errorf("%q, want %q", above, want)
			}
		})
	}
}

// A protected cache that the scan didn't cover still takes the command from the tool's other folders.
func TestProtected_CommandOfACacheNotScanned(t *testing.T) {
	r := openProtected(t, map[string]string{home + "/go/pkg/mod": home + "/go/pkg/mod/keep", home + "/Library/pnpm/store": home + "/Library"}, nil,
		file(home+"/.go/pkg/mod/x", 4, 1), file(home+"/.pnpm-store/x", 3, 1), file(home+"/.npm/x", 2, 1))
	rows := page(t, r, Caches)
	want := []string{"~/go/pkg/mod/keep", "~/Library", ""}
	for i, row := range rows {
		kept := want[i] != ""
		if kept != strings.Contains(row.Explanation, "could also clean "+want[i]+", which the config protects.") || kept == (row.Command != "") || row.Protected != "" {
			t.Errorf("%s: %q, command %q, protected %q", row.Path, row.Explanation, row.Command, row.Protected)
		}
	}
	if got, want := r.Total(Caches, 0), (Total{3, 9, 0}); got != want {
		t.Errorf("total = %v, want %v", got, want)
	}
}

func TestProtected_CommandWithHomeThroughALink(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, link := base+"/real", base+"/link"
	if err := errors.Join(os.Mkdir(real, 0o755), os.Symlink(real, link)); err != nil {
		t.Fatal(err)
	}
	path := build(t, now, []string{"/"}, file(link+"/.go/pkg/mod/x", 4, 1))
	if _, err := classify.Run(t.Context(), classify.Request{Path: path, Home: link, Rules: rules, Now: now}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := Open(t.Context(), Request{Path: path, Home: link, Rules: rules, Protected: func(path string, _ bool) string {
		return map[string]string{real + "/go/pkg/mod": real + "/go"}[path]
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if rows := page(t, r, Caches); len(rows) != 1 || rows[0].Command != "" || !strings.Contains(rows[0].Explanation, "could also clean") {
		t.Errorf("%+v", rows)
	}
}

func TestEstimate_LeavesOutProtectedRows(t *testing.T) {
	r := openProtected(t, map[string]string{"/a/node_modules": "/a", home + "/.npm": home + "/.npm", home + "/Documents/old": home + "/Documents/old"}, nil,
		file("/a/go.mod", 1, 100), file("/a/node_modules/x", 3*gib, 1), file("/b/go.mod", 1, 100), file("/b/node_modules/x", gib, 1),
		file(home+"/.npm/x", 2*gib, 1),
		file(home+"/Documents/old/x", 6*gib, 400), file(home+"/Documents/older/x", 5*gib, 400), file(home+"/Documents/new", 1, 1))
	same(t, "stale", estimate(t, r, Stale), "Removing what is eligible would free about 1.0 GiB.", caveat)
	same(t, "caches", estimate(t, r, Caches)) // all protected
	same(t, "unused", estimate(t, r, Unused), "Removing what is eligible would free about 5.0 GiB.", caveat)
}

func TestEstimate_LeavesOutAProtectedFolderBelowFilesOnly(t *testing.T) {
	poetry := home + "/.cache/pypoetry"
	r := openProtected(t, map[string]string{poetry + "/virtualenvs": poetry + "/virtualenvs"}, nil,
		file(poetry+"/x", gib, 1), file(poetry+"/virtualenvs/x", 3*gib, 1))
	same(t, "caches", estimate(t, r, Caches), "Removing what is eligible would free about 1.0 GiB.", caveat)
}
