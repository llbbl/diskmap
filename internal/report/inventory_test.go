package report

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/index"
)

func inventoryOf(t *testing.T, protected map[string]string, items ...item) (*Report, Inventory) {
	t.Helper()
	return inventoryIn(t, "/", protected, items...)
}

func inventoryIn(t *testing.T, root string, protected map[string]string, items ...item) (*Report, Inventory) {
	t.Helper()
	return inventoryAt(t, build(t, now, []string{root}, items...), protected)
}

func inventoryAt(t *testing.T, path string, protected map[string]string) (*Report, Inventory) {
	t.Helper()
	classified(t, path, rules)
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, Inventory: true,
		Protected: func(path string, _ bool) string { return protected[path] }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, r.Inventory()
}

func linked(path string, size int64, ino uint64) item {
	return item{path: path, size: size, age: day, ino: ino}
}

func TestInventory_Sections(t *testing.T) {
	work, store := home+"/work", home+"/Library/pnpm/store"
	r, i := inventoryOf(t, map[string]string{store: store},
		file(work+"/shop/.git/HEAD", 1, 412), file(work+"/shop/package.json", 1, 412),
		file(work+"/shop/node_modules/x", 100, 1), file(work+"/shop/node_modules/x/node_modules/y", 10, 1),
		file(work+"/shop/cart/package.json", 1, 412), file(work+"/shop/cart/node_modules/x", 20, 1), file(work+"/shop/cart/dist/x", 7, 1),
		file(work+"/shop/tax/package.json", 1, 412), file(work+"/shop/tax/node_modules/x", 30, 1),
		file(work+"/api/go.mod", 1, 3), file(work+"/api/__pycache__/x", 4, 1), file(work+"/api/.venv/pyvenv.cfg", 5, 1),
		file(home+"/loose/node_modules/x", 9, 1),
		file(store+"/x", 1000, 5), file(home+"/.npm/x", 200, 6))
	for s, want := range map[Section][]string{
		Dependencies: {work + "/shop 160", home + "/loose/node_modules 9", work + "/api 5"},
		Output:       {work + "/shop 7", work + "/api 4"},
		Stores:       {store + " 1000"},
		OtherCaches:  {home + "/.npm 200"},
		Stale:        nil, Active: nil, Unclear: nil, Caches: nil,
	} {
		same(t, "rows", lines(page(t, r, s)), want...)
	}
	if i.Allocated != 160+9+5+7+4+1000+200 || i.Shared != 0 || !i.Clones || i.Cause != "" {
		t.Errorf("inventory = %+v", i)
	}
	if got, want := r.Total(Stores, 0), (Total{1, 1000, 1000}); got != want {
		t.Errorf("stores = %v, want %v", got, want)
	}
	if row := page(t, r, Stores)[0]; row.Protected != store || row.Tool != "pnpm" || row.Command != "" || row.InUse {
		t.Errorf("store = %+v", row)
	}
	if row := page(t, r, Dependencies)[1]; row.Unknown != NoProjectFile || row.Age() != "" || row.Tool != "" {
		t.Errorf("unowned = %+v", row)
	}
	same(t, "held", []string{r.held(Dependencies), r.held(Output), r.held(Stores)}, "4 folders in 2 projects, 1 of unknown owner", "2 folders in 2 projects", "1 folder")
}

func TestInventory_HardLinksCountOnce(t *testing.T) {
	store := home + "/Library/pnpm/store"
	r, i := inventoryOf(t, nil,
		linked(store+"/a", 1000, 1), linked(store+"/b", 300, 2), file(store+"/own", 5, 1),
		// In the order of folders, build output comes between two folders of dependencies.
		file("/a/.git/HEAD", 1, 100), file("/a/package.json", 1, 100), linked("/a/a/node_modules/a", 1000, 1), file("/a/b/package.json", 1, 100),
		linked("/a/b/dist/a", 1000, 1), linked("/a/c/node_modules/a", 1000, 1), linked("/a/c/node_modules/b", 300, 2),
		file("/b/go.mod", 1, 100), linked("/b/node_modules/a", 1000, 1), file("/b/node_modules/own", 20, 1),
		linked(home+"/.npm/c", 40, 3), linked("/b/node_modules/c", 40, 3))
	same(t, "dependencies", lines(page(t, r, Dependencies)), "/a 1300", "/b 1060")
	same(t, "output", lines(page(t, r, Output)), "/a 1000")
	if got := r.Total(Dependencies, 0).Allocated; got != 1360 {
		t.Errorf("dependencies = %d", got)
	}
	if i.Allocated != 1000+300+5+20+40 || i.Shared != 1300 || i.Cause != "" {
		t.Errorf("inventory = %+v", i)
	}
}

func TestInventory_ClonesNeedOnlyDependencies(t *testing.T) {
	if _, i := inventoryOf(t, nil, file("/a/node_modules/x", 1, 1)); !i.Clones {
		t.Error("no clones with dependencies")
	}
	r, i := inventoryOf(t, nil, file(home+"/.cache/uv/x", 1, 1))
	if _, _, notes := r.InventoryText(i); i.Clones || len(notes) != 0 {
		t.Errorf("without dependencies: %+v, %q", i, notes)
	}
}

func TestInventory_HeldWithoutProjects(t *testing.T) {
	r, _ := inventoryOf(t, nil, file("/a/node_modules/x", 1, 1), file("/b/node_modules/x", 1, 1))
	same(t, "held", []string{r.held(Dependencies)}, "2 folders of unknown owner")
}

func TestInventory_Toolchains(t *testing.T) {
	rustup, node := home+"/.rustup/toolchains", home+"/.nvm/versions/node/v20"
	r, i := inventoryOf(t, map[string]string{node: node},
		file(rustup+"/1.77/x", 40, 500), file(rustup+"/1.78/x", 30, 400), linked(rustup+"/1.79/x", 20, 1), linked(rustup+"/1.80/x", 20, 1),
		// The build output in it is part of its row, and not in another section too.
		file(node+"/x", 5, 3), file(node+"/lib/node_modules/x", 6, 2), file(node+"/lib/node_modules/y/__pycache__/x", 7, 4),
		file(home+"/.local/share/virtualenvs/app/x", 50, 1), file(home+"/.local/share/virtualenvs/app/__pycache__/x", 1, 1),
		file("/a/go.mod", 1, 3), file("/a/node_modules/x", 9, 1), file("/b/node_modules/x", 2, 1))
	same(t, "toolchains", lines(page(t, r, Toolchains)), rustup+"/1.77 40", rustup+"/1.78 30", rustup+"/1.79 20", rustup+"/1.80 20", node+" 18")
	same(t, "dependencies", lines(page(t, r, Dependencies)), home+"/.local/share/virtualenvs 51", "/a 9", "/b/node_modules 2")
	same(t, "output", lines(page(t, r, Output)))
	same(t, "held", []string{r.held(Toolchains), r.held(Dependencies)}, "5 versions of 2 tools", "1 folder in 1 project, 1 of unknown owner, 1 of several projects")
	if got, want := r.Total(Toolchains, 0), (Total{5, 108, 18}); got != want || i.Allocated != 108+62 || i.Cause != "" {
		t.Errorf("toolchains = %v, want %v, and inventory = %+v", got, want, i)
	}
	rows := page(t, r, Toolchains)
	if row := rows[0]; row.Tool != "rustup" || row.Version != "1.77" || row.Versions != 4 || row.Age() != "" || !row.Newest.Equal(now.Add(-500*day)) {
		t.Errorf("row = %+v", row)
	}
	if row := rows[4]; row.Tool != "nvm" || row.Version != "v20" || row.Versions != 1 || row.Protected != node || !row.Newest.Equal(now.Add(-2*day)) {
		t.Errorf("row = %+v", row)
	}
	if row := page(t, r, Dependencies)[0]; row.Age() != "" || row.Unknown != "" || row.Tool != "virtualenvs" {
		t.Errorf("row = %+v", row)
	}
}

func TestInventory_KnownCaches(t *testing.T) {
	want := map[string]Section{"bun": Stores, "cargo": Stores, "go-mod": Stores, "gradle": Stores, "nuget": Stores, "pnpm": Stores, "uv": Stores,
		"go-build": OtherCaches, "npm": OtherCaches, "poetry-envs": Dependencies,
		"virtualenvs": Dependencies, "xcode-derived": Output, "simulators": OtherCaches, "docker": OtherCaches}
	commands := map[string]string{"go-build": "go env GOCACHE", "go-mod": "go env GOMODCACHE", "uv": "uv cache dir"}
	known := classify.CachePaths()
	maps.Copy(known, classify.ToolDataPaths())
	items := []item{file(home+"/.cache/app/x", 1, 1)}
	for path := range known {
		items = append(items, file(home+"/"+path+"/x", 1, 1))
	}
	r, _ := inventoryOf(t, nil, items...)
	found := 0
	for _, s := range InventorySections {
		for _, row := range page(t, r, s) {
			tool, ok := known[strings.TrimPrefix(row.Path, home+"/")]
			if ok {
				found++
				if s != want[tool] {
					t.Errorf("%s is in section %d", row.Path, s)
				}
			}
			if row.Tool != tool || row.Inspect != commands[tool] {
				t.Errorf("%s: tool %q, inspect %q", row.Path, row.Tool, row.Inspect)
			}
		}
	}
	if found != len(known) {
		t.Errorf("%d of %d known folders are there", found, len(known))
	}
}

func TestInventory_NotRecorded(t *testing.T) {
	path := build(t, now, []string{"/"}, file(home+"/.npm/x", 1, 1), file("/a/node_modules/x", 1, 1))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`DROP TABLE skipped; ALTER TABLE scans DROP COLUMN exclude; ALTER TABLE scans DROP COLUMN one_filesystem;
		ALTER TABLE scans DROP COLUMN allocated; PRAGMA user_version=1`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	classified(t, path, rules)
	r, err := Open(t.Context(), Request{Path: path, Home: home, Rules: rules, Inventory: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if i := r.Inventory(); i.Cause != index.CauseNotRecorded {
		t.Errorf("inventory = %+v", i)
	}
	same(t, "owners", unowned(t, r), "/a/node_modules owner-not-seen")
	if m := maybeUnused(t, r); m.NoProject.Rows != 0 || len(m.Held.Causes) != 0 {
		t.Errorf("may be unused: %+v", m)
	}
}

func TestInventory_MissingContents(t *testing.T) {
	r, i := inventoryOf(t, nil, file(home+"/.npm/x", 1, 1), item{path: home + "/.npm/y", skip: index.Unreadable})
	if row := page(t, r, OtherCaches)[0]; !row.Incomplete || !strings.HasSuffix(row.Explanation, "the size is a minimum.") || i.Cause != index.CauseIncomplete {
		t.Errorf("row = %+v, inventory = %+v", row, i)
	}
}

// Every known cache must be shown without a word on how to get rid of it.
func TestInventory_GivesNoAdvice(t *testing.T) {
	var items []item
	for path := range classify.CachePaths() {
		items = append(items, file(home+"/"+path+"/x", 1, 1))
	}
	for path := range classify.ToolDataPaths() {
		items = append(items, file(home+"/"+path+"/x", 1, 1))
	}
	for path := range classify.ToolchainPaths() {
		items = append(items, file(home+"/"+path+"/go1.22.1/x", 1, 900)) // a name that all of them accept
	}
	r, i := inventoryOf(t, map[string]string{home + "/.npm": home + "/.npm"}, append(items, file(home+"/.cache/app/x", 1, 1), file("/a/node_modules/x", 1, 1))...)
	title, all, notes := r.InventoryText(i)
	all = append(append(all, title, InventoryNote, InventoryBelowHomeNote), notes...)
	for _, s := range InventorySections {
		title, above, below := r.Text(s)
		all = append(append(append(all, title, r.More(s, 0)), above...), below...)
		for _, row := range page(t, r, s) {
			if row.Command != "" || row.InUse {
				t.Errorf("row = %+v", row)
			}
			all = append(all, row.Explanation, row.Inspect, row.Tool)
		}
	}
	_, about, _ := r.Text(Toolchains)
	for _, row := range page(t, r, Toolchains) {
		about = append(about, row.Explanation+row.Age())
	}
	if len(about) != 7 {
		t.Errorf("not every toolchain is there: %q", about)
	}
	for _, line := range about {
		for _, word := range []string{"unused", "stale", "idle", " old", "outdated", "can go"} {
			if strings.Contains(strings.ToLower(line), word) {
				t.Errorf("%q has %q", line, word)
			}
		}
	}
	_, unused := r.MaybeUnusedText(maybeUnused(t, r))
	if len(unused) == 0 {
		t.Error("nothing may be unused")
	}
	all = append(all, unused...)
	bad := []string{"clean", "prune", "uninstall", "safe", "delete", "remove", "clear", "freed", "orphan", "unused"}
	for _, command := range tools {
		bad = append(bad, command)
	}
	for _, line := range all {
		for _, word := range bad {
			if strings.Contains(strings.ToLower(line), word) {
				t.Errorf("%q has %q", line, word)
			}
		}
	}
}

func maybeUnused(t *testing.T, r *Report) MaybeUnused {
	t.Helper()
	m, err := r.MaybeUnused(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// unowned shows the rows without an owner as "path reason".
func unowned(t *testing.T, r *Report) (found []string) {
	t.Helper()
	for _, s := range []Section{Dependencies, Output} {
		for _, row := range page(t, r, s) {
			if row.Unowned() {
				found = append(found, row.Path+" "+string(row.Unknown))
			}
		}
	}
	slices.Sort(found)
	return found
}

func TestMaybeUnused_KindsOfRows(t *testing.T) {
	kept, app := "/kept/node_modules", "/app/node_modules"
	r, _ := inventoryOf(t, map[string]string{kept: kept, app: app},
		file("/idle/package.json", 1, 91), file("/idle/node_modules/x", 100, 1), file("/idle/dist/x", 10, 1),
		file("/app/package.json", 1, 91), file(app+"/x", 1000, 1), file("/app/dist/x", 20, 1),
		file("/active/package.json", 1, 90), file("/active/node_modules/x", 7, 500),
		file("/half/package.json", 1, 500), file("/half/node_modules/x", 7, 500), item{path: "/half/src", skip: index.Unreadable},
		file("/loose/node_modules/x", 3, 1), file(kept+"/x", 2000, 500),
		file("/dark/deep/node_modules/x", 7, 500), item{path: "/dark", skip: index.Unreadable},
		file("/repo/.git/HEAD", 1, 500), file("/repo/a/node_modules/x", 7, 500), file("/tree/.git", 1, 500), file("/tree/node_modules/x", 7, 500),
		file("/scripts/__pycache__/x", 7, 500), file("/dark/__pycache__/x", 7, 500),
		file(home+"/.editor/plugin/package.json", 1, 500), file(home+"/.editor/plugin/node_modules/x", 7, 500), file("/usr/lib/node_modules/x", 7, 500),
		file(home+"/.nvm/versions/node/v20/x", 7, 900), file(home+"/.npm/x", 7, 900), file(home+"/.cache/uv/x", 7, 900), file(home+"/.local/share/virtualenvs/x", 7, 900))
	same(t, "owners", unowned(t, r), "/dark/__pycache__ owner-not-seen", "/dark/deep/node_modules owner-not-seen", home+"/.editor/plugin/node_modules no-owner",
		kept+" no-project-file", "/loose/node_modules no-project-file", "/repo/a/node_modules no-owner", "/scripts/__pycache__ no-owner",
		"/tree/node_modules no-owner", "/usr/lib/node_modules no-owner")
	m := maybeUnused(t, r)
	if m.Idle != (Total{Rows: 1, Allocated: 110}) || m.NoProject != (Total{Rows: 1, Allocated: 3}) || m.Protected != (Total{Rows: 3, Allocated: 3020}) ||
		m.Held.Reclaimable != 113 || len(m.Held.Causes) != 0 {
		t.Errorf("may be unused: %+v", m)
	}
	for _, row := range page(t, r, Dependencies) {
		if row.Unknown == OwnerNotSeen && row.Explanation != "Holds node_modules. Owner unknown: a project file could be in contents that the scan left out." ||
			row.Unknown == NoProjectFile && row.Explanation != "Holds node_modules. Owner unknown: no project file found above it." && row.Protected == "" {
			t.Errorf("row = %+v", row)
		}
	}
}

// A project has one row for its dependencies and one for its build output, and only one of them is protected here.
func TestMaybeUnused_ProtectedPartOfAProject(t *testing.T) {
	for name, items := range map[string][]item{
		"dependencies": {file("/app/package.json", 1, 500), file("/app/node_modules/x", 1000, 1), file("/app/dist/x", 20, 1)},
		"build output": {file("/app/package.json", 1, 500), file("/app/node_modules/x", 20, 1), file("/app/dist/x", 1000, 1)},
		"one member": {file("/app/.git/HEAD", 1, 500), file("/app/a/package.json", 1, 500), file("/app/a/node_modules/x", 1000, 1),
			file("/app/b/package.json", 1, 500), file("/app/b/dist/x", 20, 1)},
	} {
		protected := map[string]string{"/app/node_modules": "/app/node_modules", "/app/a/node_modules": "/app/a/node_modules"}
		if name == "build output" {
			protected = map[string]string{"/app/dist": "/app/dist"}
		}
		r, _ := inventoryOf(t, protected, items...)
		if m := maybeUnused(t, r); m.Idle.Rows != 0 || m.Protected != (Total{Rows: 2, Allocated: 1020}) || m.Held.Reclaimable != 0 {
			t.Errorf("%s: %+v", name, m)
		}
	}
}

func TestMaybeUnused_ExcludedFileAbove(t *testing.T) {
	for name, want := range map[string]string{"package.json": "owner-not-seen", "movie.mov": "no-project-file"} {
		w, err := index.Create(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		err = errors.Join(w.AddDir(index.Dir{ID: 1, Name: "/"}), w.AddDir(index.Dir{ID: 2, Parent: 1, Name: "a"}), w.AddDir(index.Dir{ID: 3, Parent: 2, Name: "node_modules"}),
			w.AddFile(index.File{Dir: 3, Name: "x", Size: 1, Allocated: 1, Mtime: now.Unix()}), w.AddSkip(2, index.ExcludedFiles))
		if err != nil {
			t.Fatal(err)
		}
		res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/"}, FinishedAt: now.Unix(), Scope: &index.Scope{Exclude: []string{"/a/" + name}}})
		if err != nil {
			t.Fatal(err)
		}
		r, _ := inventoryAt(t, res.Path, nil)
		same(t, name, unowned(t, r), "/a/node_modules "+want)
	}
}

func TestMaybeUnused_ProjectFileInTheHomeFolder(t *testing.T) {
	for name, want := range map[string]string{"package.json": " no-owner", "notes": " no-project-file", ".git/HEAD": " no-project-file"} {
		r, _ := inventoryOf(t, nil, file(home+"/"+name, 1, 500), file(home+"/old/node_modules/x", 1, 500))
		same(t, name, unowned(t, r), home+"/old/node_modules"+want)
	}
}

func TestMaybeUnused_FoldersAboveTheScan(t *testing.T) {
	for root, want := range map[string]string{home: " no-project-file", "/homes": " no-project-file", home + "/work": " owner-not-seen", "/srv/data": " owner-not-seen"} {
		at := root + "/me/a/node_modules"
		r, _ := inventoryIn(t, root, nil, file(at+"/x", 1, 500))
		same(t, root, unowned(t, r), at+want)
	}
}

func TestMaybeUnused_HardLinksCountOnce(t *testing.T) {
	r, _ := inventoryOf(t, nil,
		file("/idle/package.json", 1, 500), linked("/idle/node_modules/both", 100, 1), linked("/idle/node_modules/store", 30, 2), file("/idle/node_modules/own", 5, 1),
		linked("/loose/node_modules/both", 100, 1), linked("/loose/node_modules/elsewhere", 7, 3),
		linked(home+"/Library/pnpm/store/x", 30, 2), linked("/srv/elsewhere", 7, 3))
	m := maybeUnused(t, r)
	if m.Idle.Allocated != 135 || m.NoProject.Allocated != 107 || m.Held.Reclaimable != 105 {
		t.Errorf("may be unused: %+v", m)
	}
	// This index has no link counts, so a link outside the scan would make it less.
	if _, lines := r.MaybeUnusedText(m); !slices.Contains(lines, "At most 105 B of this is held only by these folders.") {
		t.Errorf("lines = %q", lines)
	}
}

func TestMaybeUnused_Nothing(t *testing.T) {
	r, _ := inventoryOf(t, nil, file(home+"/.npm/x", 1, 900))
	if _, lines := r.MaybeUnusedText(maybeUnused(t, r)); lines != nil {
		t.Errorf("lines = %q", lines)
	}
}
