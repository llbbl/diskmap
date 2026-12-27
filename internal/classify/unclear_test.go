package classify

import (
	"slices"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
)

func TestRun_RepositoryInABuildFolder(t *testing.T) {
	app := []string{"/a/package.json@200", "/a/build/out@1", "/a/dist/x/y/z@1", "/a/.next/x@1"}
	check(t, map[string]testCase{
		"none": {
			entries:  app,
			projects: []string{"/a: node, 200 days"},
			tags:     []string{"/a/.next: build next of /a", "/a/build: build build of /a", "/a/dist: build dist of /a"}},
		"deep below": {
			entries:  append([]string{"/a/dist/x/y/.git/", "/a/dist/x/y/go.mod@150", "/a/dist/x/y/node_modules/m@1"}, app...),
			projects: []string{"/a/dist/x/y: git, 1 days", "/a: node, 1 days"},
			tags: []string{"/a/.next: build next of /a", "/a/build: build build of /a",
				"/a/dist/x/y/node_modules: build node_modules of /a/dist/x/y"}},
		".git is a file": {
			entries:  append([]string{"/a/build/.git@1", "/a/.next/r/.git@1"}, app...),
			projects: []string{"/a: node, 1 days"},
			tags:     []string{"/a/dist: build dist of /a"}},
		"contents missing that could be one": {
			entries:  append([]string{"/a/dist/x/closed/!unreadable"}, app...),
			projects: []string{"/a: node, unknown incomplete"},
			tags:     []string{"/a/.next: build next of /a", "/a/build: build build of /a"}},
		"other rules still apply": {
			entries:  []string{"/a/package.json@200", "/a/node_modules/m/.git/", "/a/node_modules/m/go.mod@1"},
			projects: []string{"/a: node, 200 days"},
			tags:     []string{"/a/node_modules: build node_modules of /a"}},
	})
}

func TestRun_PackageInHomeClaimsNoBuildFolder(t *testing.T) {
	check(t, map[string]testCase{
		"home": {
			entries: []string{home + "/package.json@1", home + "/build/x@1", home + "/dist/x@1", home + "/node_modules/x@1"},
			tags: []string{home + "/build: user folder", home + "/dist: user folder",
				home + "/node_modules: build node_modules of unknown", home + ": user files"}},
		"above home": {entries: []string{"/homes/package.json@1", "/homes/build/x@1"}},
		"a project in home": {
			entries:  []string{home + "/a/package.json@200", home + "/a/build/x@1", home + "/a/dist/x@1"},
			projects: []string{home + "/a: node, 200 days"},
			tags:     []string{home + "/a/build: build build of " + home + "/a", home + "/a/dist: build dist of " + home + "/a"}},
	})
}

func TestRun_NoProjectsInLibraryOrDotFolders(t *testing.T) {
	check(t, map[string]testCase{
		"scanned from the top": {
			entries: []string{
				home + "/.vscode/ext/package.json@200", home + "/.vscode/ext/dist/x@200", home + "/.nvm/.git/", home + "/.nvm/package.json@200",
				home + "/Library/tool/go.mod@200", home + "/Library/tool/node_modules/x@200",
				home + "/a/.hidden/go.mod@200", "/homes/other/.tool/go.mod@200"},
			projects: []string{home + "/a/.hidden: go, 200 days", "/homes/other/.tool: go, 200 days"},
			tags: []string{home + "/.nvm: user folder", home + "/.vscode/ext/dist: build dist of unknown",
				home + "/.vscode/ext: user files", home + "/Library/tool/node_modules: build node_modules of unknown"}},
		"scanned below a dot-folder": {
			roots:   []string{home + "/.vscode/ext"},
			entries: []string{home + "/.vscode/ext/.git/", home + "/.vscode/ext/package.json@200", home + "/.vscode/ext/dist/x@200"},
			tags:    []string{home + "/.vscode/ext/dist: build dist of unknown", home + "/.vscode/ext: user files"}},
	})
}

func TestRun_ProjectBelowANarrowRoot(t *testing.T) {
	entries := []string{home + "/w/a/go.mod@200", home + "/w/r/.git/", home + "/w/r/x/go.mod@200", home + "/w/s/.git@200", home + "/w/s/go.mod@200"}
	known := []string{home + "/w/a: go, 200 days", home + "/w/r: git, 200 days", home + "/w/s: git, 200 days"}
	check(t, map[string]testCase{
		"below home": {roots: []string{home + "/w"}, entries: entries,
			projects: []string{home + "/w/a: go, unknown enclosed", home + "/w/r: git, 200 days", home + "/w/s: git, unknown enclosed"}},
		"home":       {roots: []string{home}, entries: entries, projects: known},
		"above home": {roots: []string{"/homes"}, entries: entries, projects: known},
		"two roots": {roots: []string{"/v", home}, entries: append([]string{"/v/x/b/go.mod@200"}, entries...),
			projects: append(slices.Clone(known), "/v/x/b: go, unknown enclosed")},
	})
}

func TestRun_GitFileRollsUp(t *testing.T) {
	check(t, map[string]testCase{
		"into the repository above": {
			entries:  []string{"/r/.git/", "/r/go.mod@200", "/r/lib/sub/.git@1", "/r/lib/sub/Cargo.toml@5", "/r/lib/sub/target/CACHEDIR.TAG@1", "/r/dist/x@200"},
			projects: []string{"/r: git, 5 days"}, tags: []string{"/r/lib/sub/target: build target of /r"}},
		"even if only it has a project": {
			entries: []string{"/r/.git/", "/r/lib/.git@1", "/r/lib/go.mod@200"}, projects: []string{"/r: git, 200 days"}},
		"without one above": {
			entries: []string{"/w/.git@1", "/w/go.mod@200", "/w/p/package.json@150"}, projects: []string{"/w: git, 150 days"}},
		"a repository of its own": {
			entries:  []string{"/r/.git/", "/r/go.mod@200", "/r/lib/.git/", "/r/lib/go.mod@5"},
			projects: []string{"/r/lib: git, 5 days", "/r: git, 5 days"}},
	})
}

func TestRun_WithoutAScanEndActivityIsUnknown(t *testing.T) {
	path := build(t, []string{"/"}, "/a/go.mod@200", "/a/node_modules/x@1")
	if res := run(t, path); res.Stale != 1 || res.Unknown != 0 {
		t.Errorf("with an end: %+v", res)
	}
	execute(t, path, "UPDATE scans SET finished_at = NULL")
	if res := run(t, path); res.Stale != 0 || res.Unknown != 1 || !res.AsOf.Equal(now) {
		t.Errorf("without an end: %+v", res)
	}
	projects, tags := stored(t, path)
	if len(projects) != 1 || projects[0] != "/a: go, unknown not-recorded" || len(tags) != 1 || tags[0] != "/a/node_modules: build node_modules of /a" {
		t.Errorf("projects %q, tags %q", projects, tags)
	}
}

func TestTags_UserFilesCoverOnlyTheirFolder(t *testing.T) {
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range []index.Dir{{Name: home}, {Parent: 1, Name: "mixed"}, {Parent: 2, Name: "app"}, {Parent: 1, Name: "plain"}, {Parent: 1, Name: "none"}, {Parent: 5, Name: "app"}} {
		d.ID = int64(i + 1)
		if err := w.AddDir(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []index.File{
		{Dir: 3, Name: "go.mod", Allocated: 9000, Mtime: 900}, {Dir: 6, Name: "go.mod", Allocated: 9000, Mtime: 900},
		{Dir: 1, Name: "x", Allocated: 5, Mtime: 5},
		{Dir: 2, Name: "a", Allocated: 100, Mtime: 10}, {Dir: 2, Name: "b", Allocated: 100, Mtime: 30},
		// Two links to one file, another file with the same number on another disk, a file
		// with a single link, and links as in a gdu export.
		{Dir: 2, Name: "l1", Allocated: 1000, Mtime: 20, Dev: 1, Ino: 7, Nlink: 3}, {Dir: 2, Name: "l2", Allocated: 1000, Mtime: 20, Dev: 1, Ino: 7, Nlink: 3},
		{Dir: 2, Name: "m", Allocated: 2000, Dev: 2, Ino: 7, Nlink: 2}, {Dir: 2, Name: "n", Allocated: 300, Dev: 1, Ino: 8, Nlink: 1},
		{Dir: 2, Name: "g1", Allocated: 40, Ino: 9}, {Dir: 2, Name: "g2", Allocated: 40, Ino: 9},
		{Dir: 4, Name: "y", Allocated: 4000, Mtime: 50},
		{Dir: 5, Name: "z", Allocated: 1},
	} {
		if err := w.AddFile(f); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{home}, FinishedAt: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	run(t, res.Path)
	r := open(t, res.Path)
	type own struct {
		path      string
		allocated int64
		mtime     time.Time
	}
	for i, want := range []own{
		{home + "/plain", 4000, time.Unix(50, 0)},
		{home + "/mixed", 3540, time.Unix(30, 0)},
		{home, 5, time.Unix(5, 0)},
		{home + "/none", 1, time.Time{}},
	} {
		page, err := r.Tags(t.Context(), index.UserData, i, 1)
		if err != nil || len(page) != 1 {
			t.Fatalf("page %d: %v, %v", i, page, err)
		}
		if got := (own{page[0].Path, page[0].Allocated, page[0].Mtime}); got != want {
			t.Errorf("page %d = %v, want %v", i, got, want)
		}
	}
}
