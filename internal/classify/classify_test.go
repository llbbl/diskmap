package classify

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/memstats"
)

const (
	home = "/homes/me"
	day  = 24 * 60 * 60
)

var (
	now   = time.Unix(1_800_000_000, 0)
	rules = config.Rules{StaleDays: 90, NASAfterDays: 365, MinUnusedSize: 1 << 30}
)

// build writes an index. Every entry is a full path below one of the roots: "dir/" is a
// folder, "dir/!reason" one with missing contents, "file@3" a file touched 3 days ago, and
// "file" one without a time. Folders in between are added.
func build(t *testing.T, roots []string, entries ...string) string {
	t.Helper()
	w, err := index.Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	var folder func(path string) int64
	folder = func(path string) int64 {
		if ids[path] == 0 {
			d := index.Dir{Name: path}
			if !slices.Contains(roots, path) {
				if path == "/" {
					t.Fatal("an entry is not below a root")
				}
				d.Parent, d.Name = folder(filepath.Dir(path)), filepath.Base(path)
			}
			d.ID = int64(len(ids) + 1)
			ids[path] = d.ID
			if err := w.AddDir(d); err != nil {
				t.Fatal(err)
			}
		}
		return ids[path]
	}
	for _, root := range roots {
		folder(root)
	}
	for _, e := range entries {
		if dir, reason, ok := strings.Cut(e, "/!"); ok {
			err = w.AddSkip(folder(dir), index.Reason(reason))
		} else if dir, ok := strings.CutSuffix(e, "/"); ok {
			folder(dir)
		} else {
			path, age, dated := strings.Cut(e, "@")
			f := index.File{Dir: folder(filepath.Dir(path)), Name: filepath.Base(path), Size: 1, Allocated: 512}
			if dated {
				days, err := strconv.ParseInt(age, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				f.Mtime = now.Unix() - days*day
			}
			err = w.AddFile(f)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: roots, FinishedAt: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func run(t *testing.T, path string) Result {
	t.Helper()
	res, err := Run(t.Context(), Request{Path: path, Home: home, Rules: rules, Now: now}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func open(t *testing.T, path string) *index.Reader {
	t.Helper()
	r, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// stored reads the results back as sorted lines, such as "/app: git, 3 days", "/app/dist:
// build dist of /app" and "/x: cache npm (incomplete)".
func stored(t *testing.T, path string) (projects, tags []string) {
	t.Helper()
	r := open(t, path)
	found, err := r.Projects(t.Context(), 0, index.MaxPage)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[int64]string{0: "unknown"}
	for _, p := range found {
		paths[p.Dir] = p.Path
		activity := "unknown " + string(p.Unknown)
		if p.Unknown == "" {
			activity = fmt.Sprintf("%d days", (now.Unix()-p.LastActivity.Unix())/day)
		} else if !p.LastActivity.IsZero() {
			t.Errorf("%s has a time and an unknown activity", p.Path)
		}
		projects = append(projects, fmt.Sprintf("%s: %s, %s", p.Path, p.Kind, activity))
	}
	for _, kind := range []index.TagKind{index.BuildOutput, index.ToolCache, index.UserData, index.ManualReview, index.Toolchain, index.ToolData} {
		found, err := r.Tags(t.Context(), kind, 0, index.MaxPage)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range found {
			line := fmt.Sprintf("%s: %s %s", tag.Path, tag.Kind, tag.Rule)
			if kind == index.BuildOutput {
				line += " of " + paths[tag.Project]
			}
			if tag.Incomplete {
				line += " (incomplete)"
			}
			tags = append(tags, line)
		}
	}
	slices.Sort(projects)
	slices.Sort(tags)
	return projects, tags
}

type testCase struct {
	roots          []string // "/" if empty
	entries        []string
	projects, tags []string // both sorted
}

func check(t *testing.T, cases map[string]testCase) {
	t.Helper()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.roots == nil {
				tc.roots = []string{"/"}
			}
			path := build(t, tc.roots, tc.entries...)
			run(t, path)
			projects, tags := stored(t, path)
			if !slices.Equal(projects, tc.projects) {
				t.Errorf("projects = %q\nwant %q", projects, tc.projects)
			}
			if !slices.Equal(tags, tc.tags) {
				t.Errorf("tags = %q\nwant %q", tags, tc.tags)
			}
		})
	}
}

func TestRun_BuildOutput(t *testing.T) {
	check(t, map[string]testCase{
		"cargo target": {
			entries:  []string{"/a/Cargo.toml@5", "/a/target/CACHEDIR.TAG@1", "/a/target/debug/x@1"},
			projects: []string{"/a: rust, 5 days"}, tags: []string{"/a/target: build target of /a"}},
		"target without the cache tag": {
			entries:  []string{"/a/Cargo.toml@5", "/a/target/debug/CACHEDIR.TAG@1"},
			projects: []string{"/a: rust, 1 days"}},
		"node_modules": {
			entries:  []string{"/a/package.json@5", "/a/node_modules/x/package.json@1"},
			projects: []string{"/a: node, 5 days"}, tags: []string{"/a/node_modules: build node_modules of /a"}},
		"similar name": {
			entries: []string{"/a/node_modules_old/x@1", "/a/pycache/x@1"}},
		"virtual environments": {
			entries:  []string{"/a/pyproject.toml@5", "/a/.venv/pyvenv.cfg@1", "/a/venv/pyvenv.cfg@1", "/a/b/venv/notes@7", "/a/env/pyvenv.cfg@8"},
			projects: []string{"/a: python, 5 days"},
			tags:     []string{"/a/.venv: build venv of /a", "/a/venv: build venv of /a"}},
		"pycache": {
			entries:  []string{"/a/pyproject.toml@5", "/a/pkg/__pycache__/x.pyc@1"},
			projects: []string{"/a: python, 5 days"}, tags: []string{"/a/pkg/__pycache__: build __pycache__ of /a"}},
		"beside package.json": {
			entries:  []string{"/a/package.json@5", "/a/dist/x@1", "/a/build/x@1", "/a/.next/x@1"},
			projects: []string{"/a: node, 5 days"},
			tags:     []string{"/a/.next: build next of /a", "/a/build: build build of /a", "/a/dist: build dist of /a"}},
		"not beside package.json": {
			entries:  []string{"/a/go.mod@5", "/a/dist/x@4", "/a/build/package.json@3", "/a/.next/x@6", "/b/package.json@9", "/b/lib/dist/x@8"},
			projects: []string{"/a/build: node, 3 days", "/a: go, 3 days", "/b: node, 8 days"}},
		"outermost wins": {
			entries: []string{"/a/Cargo.toml@5", "/a/target/CACHEDIR.TAG@1", "/a/target/web/package.json@1",
				"/a/target/web/node_modules/x@1", "/a/target/web/dist/x@1", "/a/target/web/target/CACHEDIR.TAG@1"},
			projects: []string{"/a: rust, 5 days"}, tags: []string{"/a/target: build target of /a"}},
		"no owner": {
			entries: []string{"/a/node_modules/x/package.json@1"},
			tags:    []string{"/a/node_modules: build node_modules of unknown"}},
		"branch called node_modules": {
			entries:  []string{"/a/go.mod@5", "/a/.git/refs/heads/node_modules/x@1"},
			projects: []string{"/a: git, 5 days"}},
		"file called node_modules": {
			entries:  []string{"/a/go.mod@5", "/a/node_modules@1"},
			projects: []string{"/a: go, 5 days"}},
		"missing contents": {
			entries:  []string{"/a/package.json@5", "/a/node_modules/x/!unreadable", "/a/dist/x@1"},
			projects: []string{"/a: node, 5 days"},
			tags:     []string{"/a/dist: build dist of /a", "/a/node_modules: build node_modules of /a (incomplete)"}},
	})
}

func TestRun_Activity(t *testing.T) {
	check(t, map[string]testCase{
		"active package keeps its repository active": {
			entries:  []string{"/r/.git/HEAD@300", "/r/a/package.json@200", "/r/a/dist/x@1", "/r/b/go.mod@200", "/r/b/main.go@3"},
			projects: []string{"/r: git, 3 days"}, tags: []string{"/r/a/dist: build dist of /r"}},
		"packages without a repository": {
			entries:  []string{"/r/a/package.json@200", "/r/a/dist/x@1", "/r/b/go.mod@200", "/r/b/main.go@3"},
			projects: []string{"/r/a: node, 200 days", "/r/b: go, 3 days"}, tags: []string{"/r/a/dist: build dist of /r/a"}},
		"commit": {
			entries:  []string{"/r/.git/logs/HEAD@2", "/r/.git/index@1", "/r/.git/HEAD@1", "/r/.git/logs/refs/HEAD@1", "/r/go.mod@200"},
			projects: []string{"/r: git, 2 days"}},
		"worktree or submodule": {
			entries:  []string{"/r/.git@1", "/r/go.mod@200", "/r/sub/package.json@150"},
			projects: []string{"/r: git, 150 days"}},
		"repository in a repository": {
			entries:  []string{"/r/.git/", "/r/go.mod@200", "/r/lib/.git/", "/r/lib/Cargo.toml@50", "/r/lib/target/CACHEDIR.TAG@1"},
			projects: []string{"/r/lib: git, 50 days", "/r: git, 50 days"},
			tags:     []string{"/r/lib/target: build target of /r/lib"}},
		"repository without a project": {
			entries: []string{"/r/.git/", "/r/notes@3", "/r/__pycache__/x@1"},
			tags:    []string{"/r/__pycache__: build __pycache__ of unknown"}},
		"future times": {
			entries:  []string{"/a/go.mod@200", "/a/x@-2", "/b/go.mod@200", "/b/x@-1", "/c/go.mod@-90000"},
			projects: []string{"/a: go, 200 days", "/b: go, -1 days", "/c: go, unknown undated"}},
		"no times": {
			entries:  []string{"/a/go.mod", "/a/node_modules/x@1", "/b/go.mod", "/b/x@4"},
			projects: []string{"/a: go, unknown undated", "/b: go, 4 days"},
			tags:     []string{"/a/node_modules: build node_modules of /a"}},
		"moved target": {
			entries:  []string{"/a/Cargo.toml@200", "/a/target@1", "/b/go.mod@200", "/b/target@1"},
			projects: []string{"/a: rust, 200 days", "/b: go, 1 days"}},
		"missing contents": {
			entries: []string{"/a/go.mod@200", "/a/x/y/!excluded", "/b/go.mod@200", "/b/!unreadable",
				"/c/go.mod@200", "/c/.git/!vanished", "/d/go.mod@200", "/d/.git/objects/!unreadable", "/e/go.mod@200", "/x/!unreadable",
				"/f/Cargo.toml@200", "/f/target/!unreadable"},
			projects: []string{"/a: go, unknown incomplete", "/b: go, unknown incomplete", "/c: git, unknown incomplete",
				"/d: git, 200 days", "/e: go, 200 days", "/f: rust, unknown incomplete"}},
	})
}

func TestRun_HomeFolder(t *testing.T) {
	entries := []string{
		home + "/.zshrc@1",
		home + "/.npm/x/package.json@1", home + "/.cargo/registry/src/x/Cargo.toml@1", home + "/.cargo/config@1",
		home + "/.cache/go-build/x@1", home + "/.cache/some/target/CACHEDIR.TAG@1", home + "/.cache/file@1",
		home + "/go/pkg/mod/x/go.mod@1", home + "/go/bin/x@1",
		home + "/.go/pkg/mod/x/go.mod@1", home + "/.go/src/app/go.mod@1", home + "/.go/src/app/node_modules/x@1",
		home + "/.bun/install/cache/x/package.json@1", home + "/.nuget/packages/x@1", home + "/.gradle/caches/x@1", home + "/.cache/uv/x@1",
		home + "/.cache/pypoetry/virtualenvs/x/pyvenv.cfg@1", home + "/.cache/pypoetry/artifacts/x@1", home + "/.cache/pypoetry/loose@1",
		home + "/Library/Caches/pypoetry/virtualenvs/venv/pyvenv.cfg@1", home + "/Library/Caches/pypoetry/virtualenvs/venv/x/pyproject.toml@1",
		home + "/Library/Caches/pypoetry/cache/x@1", home + "/Library/Caches/pypoetry/artifacts/x@1", home + "/Library/Caches/pypoetry/loose@1",
		home + "/Library/Caches/go-build/x@1", home + "/Library/Caches/app/node_modules/x@1",
		home + "/Library/pnpm/store/x@1", home + "/Library/Preferences/x@1",
		home + "/Library/Application Support/editor/package.json@1", home + "/Library/Application Support/editor/node_modules/x@1",
		home + "/Documents/letters/x@1", home + "/Documents/old/x@1",
		home + "/Work/app/go.mod@9", home + "/Work/notes/x/!excluded", home + "/Work/empty/",
		"/homes/other/.npm/x@1", "/homes/other/Documents/x@1", "/srv" + home + "/.npm/x@1",
	}
	projects := []string{home + "/Work/app: go, 9 days"}
	tags := []string{
		home + "/.bun/install/cache: cache bun",
		home + "/.cache/go-build: cache go-build",
		home + "/.cache/pypoetry/artifacts: cache other",
		home + "/.cache/pypoetry/virtualenvs: cache poetry-envs",
		home + "/.cache/pypoetry: cache files",
		home + "/.cache/some: cache other",
		home + "/.cache/uv: cache uv",
		home + "/.cache: user files",
		home + "/.cargo/registry: cache cargo",
		home + "/.cargo: user files",
		home + "/.go/pkg/mod: cache go-mod",
		home + "/.go/src/app/node_modules: build node_modules of unknown",
		home + "/.go/src/app: user files",
		home + "/.gradle/caches: cache gradle",
		home + "/.npm: cache npm",
		home + "/.nuget/packages: cache nuget",
		home + "/Documents: user folder",
		home + "/Library/Application Support: review application-support",
		home + "/Library/Caches/app: cache other",
		home + "/Library/Caches/go-build: cache go-build",
		home + "/Library/Caches/pypoetry/artifacts: cache other",
		home + "/Library/Caches/pypoetry/cache: cache other",
		home + "/Library/Caches/pypoetry/virtualenvs: cache poetry-envs",
		home + "/Library/Caches/pypoetry: cache files",
		home + "/Library/pnpm/store: cache pnpm",
		home + "/Work/empty: user folder",
		home + "/Work/notes: user folder (incomplete)",
		home + "/go/bin: user folder",
		home + "/go/pkg/mod: cache go-mod",
		home + ": user files",
	}
	under := func(prefix string, lines []string) (moved []string) {
		for _, l := range lines {
			moved = append(moved, prefix+l)
		}
		return moved
	}
	check(t, map[string]testCase{
		"scanned from the top":          {entries: entries, projects: projects, tags: tags},
		"scanned as the root":           {roots: []string{home}, entries: entries[:len(entries)-3], projects: projects, tags: tags},
		"scanned on the data volume":    {roots: []string{dataVolume}, entries: under(dataVolume, entries), projects: under(dataVolume, projects), tags: under(dataVolume, tags)},
		"scanned above the data volume": {entries: under(dataVolume, entries), projects: under(dataVolume, projects), tags: under(dataVolume, tags)},
		"stray package.json and .git": {
			entries:  []string{home + "/package.json@1", home + "/node_modules/x@1", home + "/.git/x@1", home + "/a/go.mod@9", home + "/b/x@1"},
			projects: []string{home + "/a: go, 9 days"},
			tags: []string{home + "/b: user folder",
				home + "/node_modules: build node_modules of unknown", home + ": user files"}},
		"nothing but user data": {entries: []string{home + "/a/b/x@1"}, tags: []string{home + ": user folder"}},
	})
}

func TestRun_Tooling(t *testing.T) {
	check(t, map[string]testCase{
		"versions": {
			entries: []string{home + "/.rustup/toolchains/1.79/x@1", home + "/.rustup/toolchains/1.80/!unreadable", home + "/.rustup/toolchains/file@1", home + "/.rustup/tmp/x@1",
				home + "/.nvm/.git/HEAD@1", home + "/.nvm/package.json@1", home + "/.nvm/versions/node/v20/package.json@1", home + "/.nvm/versions/node/v20/lib/node_modules/x@1",
				home + "/.pyenv/versions/3.12/go.mod@1", home + "/.pyenv/versions/3.12/envs/x@1", home + "/.rbenv/versions/3.3/x@1",
				home + "/.local/share/uv/python/cpython-3.12/x@1", home + "/.local/share/uv/python/.temp/x@1"},
			tags: []string{
				home + "/.local/share/uv/python/cpython-3.12: toolchain uv",
				home + "/.nvm/versions/node/v20/lib/node_modules: build node_modules of unknown",
				home + "/.nvm/versions/node/v20: toolchain nvm",
				home + "/.pyenv/versions/3.12: toolchain pyenv",
				home + "/.rbenv/versions/3.3: toolchain rbenv",
				home + "/.rustup/toolchains/1.79: toolchain rustup",
				home + "/.rustup/toolchains/1.80: toolchain rustup (incomplete)"}},
		"loose files next to a tool": {
			entries: []string{home + "/.rustup/toolchains/1.79/x@1", home + "/.rustup/backup@800", home + "/.rbenv/shims/x@800", home + "/.local/share/uv/x@800",
				home + "/.local/share/x@800", home + "/sdk/go1.22.1/x@1", home + "/sdk/x@800"},
			tags: []string{home + "/.local/share: user files", home + "/.rustup/toolchains/1.79: toolchain rustup",
				home + "/sdk/go1.22.1: toolchain go", home + "/sdk: user files"}},
		"only Go in ~/sdk": {
			entries: []string{home + "/sdk/go1.22.1/src/go.mod@1", home + "/sdk/go1.23rc1/x@1", home + "/sdk/go1.18beta2/x@1", home + "/sdk/gotip/.git/HEAD@1", home + "/sdk/gotip/go.mod@1",
				home + "/sdk/go2/go.mod@8", home + "/sdk/go2rtc/go.mod@9", home + "/sdk/go101/x@1", home + "/sdk/other/x@1", home + "/sdk/go/x@1"},
			projects: []string{home + "/sdk/go2: go, 8 days", home + "/sdk/go2rtc: go, 9 days"},
			tags: []string{home + "/sdk/go1.18beta2: toolchain go", home + "/sdk/go1.22.1: toolchain go", home + "/sdk/go1.23rc1: toolchain go", home + "/sdk/go101: user folder", home + "/sdk/go: user folder",
				home + "/sdk/gotip: toolchain go", home + "/sdk/other: user folder"}},
		"other folders": {
			entries: []string{home + "/.local/share/virtualenvs/app/pyproject.toml@1", home + "/.local/share/virtualenvs/app/__pycache__/x@1",
				home + "/Library/Developer/Xcode/DerivedData/x@1", home + "/Library/Developer/CoreSimulator/x@1", home + "/Library/Containers/com.docker.docker/x@1", home + "/Library/Containers/x/y@1"},
			tags: []string{
				home + "/.local/share/virtualenvs/app/__pycache__: build __pycache__ of unknown",
				home + "/.local/share/virtualenvs: tool-data virtualenvs",
				home + "/Library/Containers/com.docker.docker: tool-data docker",
				home + "/Library/Developer/CoreSimulator: tool-data simulators",
				home + "/Library/Developer/Xcode/DerivedData: tool-data xcode-derived"}},
		"the same names elsewhere": {
			entries: []string{"/homes/other/.rustup/toolchains/1.79/x@1", "/srv/sdk/go1.22.1/go.mod@9", home + "/work/sdk/go1.22.1/go.mod@9",
				home + "/work/.pyenv/versions/3.12/x@1", home + "/virtualenvs/x@1"},
			projects: []string{home + "/work/sdk/go1.22.1: go, 9 days", "/srv/sdk/go1.22.1: go, 9 days"},
			tags:     []string{home + "/virtualenvs: user folder", home + "/work/.pyenv: user folder"}},
		"scan of a folder with versions": {
			roots: []string{home + "/.rustup/toolchains"}, entries: []string{home + "/.rustup/toolchains/1.79/x@1"},
			tags: []string{home + "/.rustup/toolchains/1.79: toolchain rustup"}},
		"scan of a version": {
			roots: []string{home + "/sdk/go1.22.1"}, entries: []string{home + "/sdk/go1.22.1/go.mod@1"},
			tags: []string{home + "/sdk/go1.22.1: toolchain go"}},
		"scan of a part of a version": {
			roots:   []string{home + "/sdk/go1.22.1/src", home + "/.nvm/versions/node/v20/lib/node_modules"},
			entries: []string{home + "/sdk/go1.22.1/src/go.mod@1", home + "/.nvm/versions/node/v20/lib/node_modules/x@1"},
			tags:    []string{home + "/.nvm/versions/node/v20/lib/node_modules: build node_modules of unknown"}},
		"scan of the data volume": {
			roots: []string{dataVolume}, entries: []string{dataVolume + home + "/.rbenv/versions/3.3/x@1"},
			tags: []string{dataVolume + home + "/.rbenv/versions/3.3: toolchain rbenv"}},
	})
}

func TestRun_RootsInsideSomething(t *testing.T) {
	check(t, map[string]testCase{
		"below node_modules": {
			roots: []string{"/a/node_modules/x"}, entries: []string{"/a/node_modules/x/package.json@1", "/a/node_modules/x/dist/x@1"},
			tags: []string{"/a/node_modules/x: build node_modules of unknown"}},
		"target itself": {
			roots: []string{"/a/target"}, entries: []string{"/a/target/CACHEDIR.TAG@1", "/a/target/x/Cargo.toml@1"},
			tags: []string{"/a/target: build target of unknown"}},
		"below target, which can't be told": {roots: []string{"/a/target/debug"}, entries: []string{"/a/target/debug/x@1"}},
		"dist, which can't be told":         {roots: []string{"/a/dist"}, entries: []string{"/a/dist/x@1"}},
		"below a cache": {
			roots: []string{home + "/Library/Caches/app/x"}, entries: []string{home + "/Library/Caches/app/x/go.mod@1"},
			tags: []string{home + "/Library/Caches/app/x: cache other"}},
		"manual review": {
			roots: []string{home + "/Library/Application Support/a/node_modules"}, entries: []string{home + "/Library/Application Support/a/node_modules/x@1"},
			tags: []string{home + "/Library/Application Support/a/node_modules: review application-support"}},
		"caches folder": {
			roots: []string{home + "/Library/Caches"}, entries: []string{home + "/Library/Caches/app/x@1"},
			tags: []string{home + "/Library/Caches/app: cache other"}},
		"cache folder of Poetry": {
			roots: []string{home + "/.cache/pypoetry"}, entries: []string{home + "/.cache/pypoetry/cache/x@1", home + "/.cache/pypoetry/virtualenvs/x@1"},
			tags: []string{home + "/.cache/pypoetry/cache: cache other", home + "/.cache/pypoetry/virtualenvs: cache poetry-envs"}},
		"only files in the cache folder of Poetry": {
			roots: []string{home}, entries: []string{home + "/.cache/pypoetry/x@1", home + "/Library/Caches/pypoetry/pyproject.toml@1"},
			tags: []string{home + "/.cache/pypoetry: cache files", home + "/Library/Caches/pypoetry: cache files"}},
		"below the environments of Poetry": {
			roots: []string{home + "/.cache/pypoetry/virtualenvs/x"}, entries: []string{home + "/.cache/pypoetry/virtualenvs/x/pyproject.toml@1"},
			tags: []string{home + "/.cache/pypoetry/virtualenvs/x: cache poetry-envs"}},
		"user data": {
			roots: []string{home + "/Documents/x"}, entries: []string{home + "/Documents/x/y@1"},
			tags: []string{home + "/Documents/x: user folder"}},
		"package whose repository can be above": {
			roots: []string{"/r/a"}, entries: []string{"/r/a/package.json@200", "/r/a/dist/x@1"},
			projects: []string{"/r/a: node, unknown enclosed"}, tags: []string{"/r/a/dist: build dist of /r/a"}},
		"repository": {
			roots: []string{"/r"}, entries: []string{"/r/.git/", "/r/a/package.json@200"},
			projects: []string{"/r: git, 200 days"}},
		"inside .git": {roots: []string{"/r/.git/refs"}, entries: []string{"/r/.git/refs/node_modules/x@1"}},
		"several": {
			roots:    []string{"/r", home + "/.cache", "/v"},
			entries:  []string{"/r/.git/", "/r/go.mod@7", "/v/node_modules/x@1", "/v/p/go.mod@8", home + "/.cache/x/y@1"},
			projects: []string{"/r: git, 7 days", "/v/p: go, unknown enclosed"},
			tags:     []string{home + "/.cache/x: cache other", "/v/node_modules: build node_modules of unknown"}},
	})
}

func TestRun_LetterCase(t *testing.T) {
	before := foldCase
	t.Cleanup(func() { foldCase = before })
	entries := []string{"/HOMES/Me/library/caches/x/y@1", "/a/cargo.toml@5", "/a/Target/cachedir.tag@1", "/a/.GIT/LOGS/head@2", "/HOMES/Me/SDK/Go1.22RC1/x@1"}
	foldCase = true
	check(t, map[string]testCase{"ignored": {entries: entries, projects: []string{"/a: git, 2 days"},
		tags: []string{"/HOMES/Me/SDK/Go1.22RC1: toolchain go", "/HOMES/Me/library/caches/x: cache other", "/a/Target: build target of /a"}}})
	foldCase = false
	check(t, map[string]testCase{"exact": {entries: append(entries, home+"/sdk/Go1.22.1/x@1"), tags: []string{home + ": user folder"}}})
}

func TestRun_HomeThroughASymlink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, link := filepath.Join(dir, "real"), filepath.Join(dir, "link")
	if err := errors.Join(os.Mkdir(real, 0o700), os.Symlink(real, link)); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{real, link} {
		path := build(t, []string{root}, root+"/.npm/x@1")
		res, err := Run(t.Context(), Request{Path: path, Home: link, Rules: rules, Now: now}, nil)
		if err != nil || res.Tags[index.ToolCache] != 1 {
			t.Errorf("%s: %+v, %v", root, res, err)
		}
	}
}

func TestStale_ExactThresholdIsNot(t *testing.T) {
	path := build(t, []string{"/"}, "/a/go.mod@89", "/b/go.mod@90", "/c/go.mod@91", "/d/go.mod", "/e/node_modules/x@400")
	for days, want := range map[int64]int{90: 1, 89: 2, 0: 3, 91: 0} {
		r := rules
		r.StaleDays = days
		// A second later the project idle for exactly 90 days would be stale, but the scan ended before.
		res, err := Run(t.Context(), Request{Path: path, Home: home, Rules: r, Now: now.Add(time.Second)}, nil)
		if err != nil || res.Stale != want || res.Unknown != 1 || res.Projects != 4 || res.Unowned != 1 {
			t.Errorf("after %d days: %+v, %v, want %d stale", days, res, err, want)
		}
	}
	c := index.Classification{AsOf: now, Rules: rules}
	p := index.Project{LastActivity: now.Add(-90 * 24 * time.Hour)}
	if c.Stale(p) {
		t.Error("exactly 90 days counts as stale")
	}
	p.LastActivity = p.LastActivity.Add(-time.Second)
	if !c.Stale(p) {
		t.Error("a second more than 90 days isn't stale")
	}
	p.Unknown = index.Incomplete
	if c.Stale(p) {
		t.Error("unknown activity counts as stale")
	}
}

func TestRun_RecordsRulesAndTimes(t *testing.T) {
	path := build(t, []string{"/"}, "/a/x@1")
	if _, err := open(t, path).Classification(); !errors.Is(err, index.ErrUnclassified) {
		t.Errorf("before: %v", err)
	}
	if _, err := open(t, path).Tags(t.Context(), index.BuildOutput, 0, 1); !errors.Is(err, index.ErrUnclassified) {
		t.Errorf("tags before: %v", err)
	}
	later := now.Add(1000 * time.Hour)
	for _, r := range []config.Rules{rules, {}} {
		if _, err := Run(t.Context(), Request{Path: path, Home: home, Rules: r, Now: later}, nil); err != nil {
			t.Fatal(err)
		}
		c, err := open(t, path).Classification()
		if want := (index.Classification{EvaluatedAt: later, AsOf: now, Rules: r}); err != nil || c != want {
			t.Errorf("classification = %+v, %v, want %+v", c, err, want)
		}
	}
	if projects, tags := stored(t, path); projects != nil || tags != nil {
		t.Errorf("found %q and %q", projects, tags)
	}
}

func TestRun_OldIndexHasUnknownActivity(t *testing.T) {
	path := build(t, []string{"/"}, "/a/go.mod@200", "/a/node_modules/x@1")
	execute(t, path, `DROP TABLE skipped; ALTER TABLE scans DROP COLUMN exclude; ALTER TABLE scans DROP COLUMN one_filesystem;
		ALTER TABLE scans DROP COLUMN allocated; PRAGMA user_version=1`)
	run(t, path)
	projects, tags := stored(t, path)
	if want := []string{"/a: go, unknown not-recorded"}; !slices.Equal(projects, want) {
		t.Errorf("projects = %q, want %q", projects, want)
	}
	if want := []string{"/a/node_modules: build node_modules of /a (incomplete)"}; !slices.Equal(tags, want) {
		t.Errorf("tags = %q, want %q", tags, want)
	}
	if s := open(t, path).Summary(); s.Missing != nil {
		t.Error("the index now claims to know what is missing")
	}
}

func TestRun_NewerClassificationCountsAsNone(t *testing.T) {
	path := build(t, []string{"/"}, "/a/go.mod@1")
	execute(t, path, "CREATE TABLE classification (version); INSERT INTO classification VALUES (99)")
	if _, err := open(t, path).Classification(); !errors.Is(err, index.ErrUnclassified) {
		t.Errorf("err = %v", err)
	}
	run(t, path)
	if projects, _ := stored(t, path); len(projects) != 1 {
		t.Errorf("projects = %q", projects)
	}
}

func database(t *testing.T, path, mode string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode}).String())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func execute(t *testing.T, path, statements string) {
	t.Helper()
	db := database(t, path, "rw")
	_, err := db.Exec(statements)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

// dump returns every row of the tables, and the schema of all others.
func dump(t *testing.T, path string, tables ...string) string {
	t.Helper()
	db := database(t, path, "ro")
	defer func() { _ = db.Close() }()
	var out strings.Builder
	for _, table := range tables {
		rows, err := db.Query("SELECT rowid, * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		values := make([]any, len(columns))
		for i := range values {
			values[i] = new(any)
		}
		for rows.Next() {
			if err := rows.Scan(values...); err != nil {
				t.Fatal(err)
			}
			out.WriteString(table)
			for _, v := range values {
				_, _ = fmt.Fprintf(&out, "|%v", *v.(*any))
			}
			out.WriteString("\n")
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

var (
	raw     = []string{"scans", "dirs", "files", "dir_totals", "skipped"}
	results = []string{"classification", "projects", "dir_tags"}
	sample  = []string{"/a/go.mod@200", "/a/node_modules/x@1", "/a/b/!excluded", home + "/x@1", home + "/.npm/y@1"}
)

func listing(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRun_KeepsTheScanAndRepeats(t *testing.T) {
	path := build(t, []string{"/"}, sample...)
	before, files := dump(t, path, raw...), listing(t, path)
	run(t, path)
	first := dump(t, path, results...)
	run(t, path)
	if again := dump(t, path, results...); again != first || !strings.Contains(first, "dir_tags|") || !strings.Contains(first, "projects|") {
		t.Errorf("first:\n%s\nthen:\n%s", first, again)
	}
	if after := dump(t, path, raw...); after != before {
		t.Errorf("scan changed from\n%s\nto\n%s", before, after)
	}
	if now := listing(t, path); !slices.Equal(now, files) {
		t.Errorf("files = %q, want %q", now, files)
	}
	if st, err := os.Stat(path); err != nil || st.Mode() != 0o600 {
		t.Errorf("index: %v, %v", st.Mode(), err)
	}
}

func TestRun_OpenReaderKeepsWhatItHad(t *testing.T) {
	path := build(t, []string{"/"}, sample...)
	old := open(t, path)
	run(t, path)
	classified := open(t, path)
	r := rules
	r.StaleDays = 1
	if _, err := Run(t.Context(), Request{Path: path, Home: home, Rules: r, Now: now}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Classification(); !errors.Is(err, index.ErrUnclassified) {
		t.Errorf("the first reader: %v", err)
	}
	if page, err := old.Children(t.Context(), 1, index.ByName, 0, 10); err != nil || len(page) != 2 {
		t.Errorf("the first reader: %v, %v", page, err)
	}
	if c, err := classified.Classification(); err != nil || c.Rules != rules {
		t.Errorf("the second reader: %+v, %v", c, err)
	}
	if tags, err := classified.Tags(t.Context(), index.BuildOutput, 0, 10); err != nil || len(tags) != 1 {
		t.Errorf("the second reader: %v, %v", tags, err)
	}
	if c, err := open(t, path).Classification(); err != nil || c.Rules != r {
		t.Errorf("a new reader: %+v, %v", c, err)
	}
}

func TestRun_StoppedOrFailedKeepsTheEarlierResult(t *testing.T) {
	for name, tc := range map[string]struct {
		during Phase
		do     func(t *testing.T, path string, cancel func())
		want   error
	}{
		"stopped while reading": {Reading, func(_ *testing.T, _ string, cancel func()) { cancel() }, context.Canceled},
		"stopped while storing": {Storing, func(_ *testing.T, _ string, cancel func()) { cancel() }, context.Canceled},
		"no permission": {Storing, func(t *testing.T, path string, _ func()) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores folder permissions")
			}
			if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
				t.Error(err)
			}
		}, fs.ErrPermission},
	} {
		t.Run(name, func(t *testing.T) {
			path := build(t, []string{"/"}, sample...)
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o700) })
			run(t, path)
			before, files := dump(t, path, append(raw, results...)...), listing(t, path)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := Run(ctx, Request{Path: path, Home: "/elsewhere", Now: now}, func(p Progress) {
				if p.Phase == tc.during {
					tc.do(t, path, cancel)
				}
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if after := dump(t, path, append(raw, results...)...); after != before {
				t.Errorf("changed from\n%s\nto\n%s", before, after)
			}
			if now := listing(t, path); !slices.Equal(now, files) {
				t.Errorf("files = %q, want %q", now, files)
			}
		})
	}
}

func TestRun_DeletedIndexStaysDeleted(t *testing.T) {
	path := build(t, []string{"/"}, sample...)
	_, err := Run(t.Context(), Request{Path: path, Home: home, Rules: rules, Now: now}, func(p Progress) {
		if p.Phase == Storing {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		}
	})
	if err == nil {
		t.Error("no error")
	}
	if files := listing(t, path); !slices.Equal(files, []string{"current.db"}) {
		t.Errorf("files = %q", files)
	}
}

func TestRun_ReportsProgress(t *testing.T) {
	path := build(t, []string{"/"}, sample...)
	seen := map[Phase]Progress{}
	if _, err := Run(t.Context(), Request{Path: path, Home: home, Rules: rules, Now: now}, func(p Progress) { seen[p.Phase] = p }); err != nil {
		t.Fatal(err)
	}
	s := open(t, path).Summary()
	if total := s.Dirs + s.Files; len(seen) != 2 || seen[Reading].Total != total || seen[Storing].Rows != total {
		t.Errorf("progress = %v", seen)
	}
}

func TestReader_PagesOfResults(t *testing.T) {
	var entries []string
	for i := range 7 {
		entries = append(entries, fmt.Sprintf("/p%d/go.mod@%d", i, 10+i/2), fmt.Sprintf("/p%d/node_modules/x@1", i))
	}
	entries = append(entries, "/p7/go.mod", "/p3/node_modules/y@1")
	path := build(t, []string{"/"}, entries...)
	run(t, path)
	r := open(t, path)
	var projects, tags []string
	for offset := 0; offset < 9; offset += 3 {
		page, err := r.Projects(t.Context(), offset, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range page {
			projects = append(projects, p.Path)
		}
		found, err := r.Tags(t.Context(), index.BuildOutput, offset, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range found {
			tags = append(tags, tag.Path)
		}
	}
	if want := []string{"/p6", "/p4", "/p5", "/p2", "/p3", "/p0", "/p1", "/p7"}; !slices.Equal(projects, want) {
		t.Errorf("projects = %q, want %q", projects, want)
	}
	if len(tags) != 7 || tags[0] != "/p3/node_modules" || tags[1] != "/p0/node_modules" {
		t.Errorf("tags = %q", tags)
	}
	if _, err := r.Projects(t.Context(), 0, index.MaxPage+1); err == nil {
		t.Error("a page that is too large was accepted")
	}
}

func TestMemory_LimitLeavesTheIndex(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	path := build(t, []string{home}, home+"/app/go.mod", home+"/app/node_modules/x")
	req := Request{Path: path, Home: home, Rules: rules, Now: now}
	if _, err := Run(memlimit.With(t.Context(), 1<<40), req, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	names := listing(t, path)
	debug.FreeOSMemory()
	enough := config.Size(memstats.Held() + 256<<20)
	var ballast []byte
	for name, tc := range map[string]struct {
		limit config.Size
		fill  Phase
	}{"at once": {1, ""}, "while reading": {enough, Reading}} {
		stored := false
		_, err := Run(memlimit.With(t.Context(), tc.limit), req, func(p Progress) {
			if p.Phase == tc.fill {
				defer func() { ballast = make([]byte, 1<<30) }()
			}
			stored = stored || p.Phase == Storing
		})
		runtime.KeepAlive(ballast)
		ballast = nil
		if !errors.Is(err, memlimit.ErrReached) || stored {
			t.Errorf("%s: %v, stored = %v", name, err, stored)
		}
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) || !slices.Equal(names, listing(t, path)) {
		t.Errorf("the index or its folder changed: %v", err)
	}
}
