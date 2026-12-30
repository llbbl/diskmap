package main

import (
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
)

// toolFiles are in installed toolchains and folders of other tools, and some are in what a report lists.
// days is the age of those that can't be told from user data by their place in ~/Library.
func toolFiles(days int64) []devFile {
	return []devFile{
		{".rustup/toolchains/1.79-example/lib/std", 2048, days, 0},
		{".rustup/toolchains/1.80-example/lib/std", 1024, days, 0},
		{".rustup/settings.toml", 0, days, 0},
		{".nvm/.git/HEAD", 0, days, 0},
		{".nvm/package.json", 0, days, 0},
		{".nvm/versions/node/v20.1.0/bin/node", 1024, days, 0},
		{".nvm/versions/node/v20.1.0/lib/node_modules/npm/x", 256, days, 0},
		{".pyenv/versions/3.12.1/lib/python3.12/__pycache__/x", 128, days, 0},
		{".pyenv/versions/3.12.1/lib/python3.12/x", 1024, days, 0},
		{".rbenv/versions/3.3.0/bin/ruby", 1024, days, 0},
		{".local/share/uv/python/cpython-3.12.1-example/bin/python", 1024, days, 0},
		{".local/share/virtualenvs/app-x/lib/x", 1024, days, 0},
		{"sdk/go1.22.1/src/go.mod", 0, days, 0},
		{"sdk/go1.22.1/bin/go", 1024, days, 0},
		{"Library/Developer/Xcode/DerivedData/App-x/x", 3072, 900, 0},
		{"Library/Developer/CoreSimulator/Devices/x", 4096, 900, 0},
		{"Library/Containers/com.docker.docker/Data/Docker.raw", 8192, 900, 0},
		{"work/shop/package.json", 0, 412, 0},
		{"work/shop/node_modules/x", 2048, 1, 0},
		{"sdk/other/go.mod", 0, 412, 0},
		{"sdk/other/node_modules/x", 1024, 1, 0},
		{"work/notes/film", 6144, 700, 0},
		{"work/notes/new", 0, 1, 0},
		{"Documents/old/x", 5120, 700, 0},
		{".npm/x", 2048, 9, 0},
	}
}

func TestDev_Toolchains(t *testing.T) {
	inUTC(t)
	data := devTree(t, "", toolFiles(30)...)
	want := "Index " + currentOf(t, data) + `
Scanned 2023-11-14 22:13. Ages are counted up to then.

Developer tooling: 29 GiB, each file counted once
  Project dependencies   4.0 GiB  2 folders in 2 projects, 1 of several projects
  Build output           3.0 GiB  1 folder of several projects
  Shared stores             none
  Caches                  14 GiB  3 folders
  Installed toolchains   8.4 GiB  7 versions of 6 tools
  pnpm, uv and bun can clone files into projects, such as on APFS. A scan can't
  see clones, so those count in every place and the total can be too high.

Project dependencies
     2.0 GiB  project idle 412 days  ~/work/shop
              Holds node_modules. Last activity 2022-09-28.
     1.0 GiB  ~/.local/share/virtualenvs
              virtualenvs. For several projects. Newest file 2023-10-15.
     1.0 GiB  project idle 412 days  ~/sdk/other
              Holds node_modules. Last activity 2022-09-28.

Build output
     3.0 GiB  ~/Library/Developer/Xcode/DerivedData
              xcode-derived. For several projects. Newest file 2021-05-28.

Caches
  Every other folder in ~/Library/Caches and ~/.cache is here, also of programs
  that aren't developer tools.
     8.0 GiB  ~/Library/Containers/com.docker.docker
              docker. Images, containers and volumes, not only a cache. Newest
              file 2021-05-28.
     4.0 GiB  ~/Library/Developer/CoreSimulator
              simulators. Simulators with their apps and data, not only a cache.
              Newest file 2021-05-28.
     2.0 GiB  ~/.npm
              npm. Newest file 2023-11-05.

Installed toolchains
  The newest file is often from the installation or the release. It doesn't say
  when a version was last used.
     2.0 GiB  ~/.rustup/toolchains/1.79-example
              rustup 1.79-example, 1 of 2 versions. Newest file 2023-10-15.
     1.3 GiB  ~/.nvm/versions/node/v20.1.0
              nvm v20.1.0. Newest file 2023-10-15.
     1.1 GiB  ~/.pyenv/versions/3.12.1
              pyenv 3.12.1. Newest file 2023-10-15.
     1.0 GiB  ~/.rustup/toolchains/1.80-example
              rustup 1.80-example, 1 of 2 versions. Newest file 2023-10-15.
     1.0 GiB  ~/.rbenv/versions/3.3.0
              rbenv 3.3.0. Newest file 2023-10-15.
     1.0 GiB  ~/.local/share/uv/python/cpython-3.12.1-example
              uv cpython-3.12.1-example. Newest file 2023-10-15.
     1.0 GiB  ~/sdk/go1.22.1
              go go1.22.1. Newest file 2023-10-15.

May be unused
  This is only evidence, and nothing here says that any of it can go. Only
  go.mod, package.json, Cargo.toml and pyproject.toml count as project files.
  Dependencies and build output of 2 projects idle for over 90 days: 3.0 GiB
  3.0 GiB of this is held only by these folders.
  Clones, snapshots and later changes can make that less.

Stores, caches and toolchains are only looked for in their default places in
your home folder. A tool can be set to use another one. Sizes are allocated
space, not a promise of more free space. A file with hard links in several rows
is in the size of each, but only once in the total of a section. This report
changed nothing.
`
	if out := developed(t); out != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
}

func TestJSON_Toolchains(t *testing.T) {
	inUTC(t)
	devTree(t, "[protect]\npaths = [\"~/sdk/go1.22.1\"]\n", devFile{".local/share/uv/python/cpython-3.12.1-example/bin/python", 1024, 30, 0},
		devFile{".local/share/uv/python/cpython-3.13.0-example/bin/python", 2048, 40, 0}, devFile{"sdk/go1.22.1/bin/go", 512, 50, 0})
	const rest = `"files_only":false,"incomplete":false,"holds":["%[1]s"],"tool":"%[1]s","owner":null,"owner_unknown":null,"last_activity_at":null,"idle_days":null,"activity_unknown":null,`
	uv, golang := strings.ReplaceAll(rest, "%[1]s", "uv"), strings.ReplaceAll(rest, "%[1]s", "go")
	has(t, developed(t, "--json"), `"total":{"allocated_bytes":3758096384,"shared_with_stores_bytes":0,"unsure":[]}`,
		`"toolchains":{"total_count":3,"allocated_bytes":3758096384,"protected_bytes":536870912,"truncated":false,"rows":[`+
			`{"path":"/homes/me/.local/share/uv/python/cpython-3.13.0-example","allocated_bytes":2147483648,"protected_by":null,"message":"uv cpython-3.13.0-example, 1 of 2 versions. Newest file 2023-10-05.",`+uv+
			`"newest_file_at":"2023-10-05T22:13:20Z","inspect":null,"version":"cpython-3.13.0-example","version_count":2},`+
			`{"path":"/homes/me/.local/share/uv/python/cpython-3.12.1-example","allocated_bytes":1073741824,"protected_by":null,"message":"uv cpython-3.12.1-example, 1 of 2 versions. Newest file 2023-10-15.",`+uv+
			`"newest_file_at":"2023-10-15T22:13:20Z","inspect":null,"version":"cpython-3.12.1-example","version_count":2},`+
			`{"path":"/homes/me/sdk/go1.22.1","allocated_bytes":536870912,"protected_by":{"path":"/homes/me/sdk/go1.22.1"},"message":"go go1.22.1. Newest file 2023-09-25. The config protects ~/sdk/go1.22.1.",`+golang+
			`"newest_file_at":"2023-09-25T22:13:20Z","inspect":null,"version":"go1.22.1","version_count":1}]},"maybe_unused":{"stale_projects":{"total_count":0,"allocated_bytes":0},"no_owner":{"total_count":0,"allocated_bytes":0},"protected":{"total_count":0,"allocated_bytes":0},"held_only_here_bytes":0,"unsure":[]}}`)
}

// This is what version 2 of the classification printed for files of 30 days ago. It called the old ones
// user data that may be unused, which must not come back.
func TestToolchains_OtherReportsIgnoreThem(t *testing.T) {
	inUTC(t)
	const report = `
Scanned 2023-11-14 22:13. Ages are counted up to then.

Stale build output: 2 projects, 3.0 GiB, idle for more than 90 days
  Removing all of it would free about 3.0 GiB.
  Clones, snapshots and later changes can make that less.
     2.0 GiB  412 days idle  ~/work/shop
              Holds node_modules. Last activity 2022-09-28.
     1.0 GiB  412 days idle  ~/sdk/other
              Holds node_modules. Last activity 2022-09-28.
  Active projects, not listed: none
  Unknown owner, so not called stale: 2 folders, 384 MiB. Reason: no project is
  known to own it.

Build output with unknown activity or owner
     256 MiB  ~/.nvm/versions/node/v20.1.0/lib/node_modules
              Holds node_modules. Activity unknown: no project is known to own
              it.
     128 MiB  ~/.pyenv/versions/3.12.1/lib/python3.12/__pycache__
              Holds __pycache__. Activity unknown: no project is known to own
              it.

Tool caches: 1 folder, 2.0 GiB
  Removing all of it would free about 2.0 GiB.
  Clones, snapshots and later changes can make that less.
     2.0 GiB  ~/.npm
              Its cleanup command removes only downloaded packages (_cacache),
              not _npx or _logs.
              Command: npm cache clean --force
  Each command cleans the cache that its tool is set to use, which may not be
  the listed folder.

User data that may be unused: 1 folder, 5.0 GiB
  Removing all of it would free about 5.0 GiB.
  Clones, snapshots and later changes can make that less.
  Folders of at least 1.0 GiB, not modified for more than 365 days. Check them
  before you act.
  Large files last used long ago: none. Last use unknown: 1 folder, 5.0 GiB.
     5.0 GiB  700 days old  ~/Documents
              Newest file 2021-12-14. Last use unknown: this system has no
              Spotlight.

Review by hand: none

Sizes are allocated space, not a promise of what would be freed. A file with
hard links in several rows is in the size of each, but only once in the total of
a section. This report changed nothing.
`
	const files = `
Scanned 2023-11-14 22:13. Ages are counted up to then.

Large old files: 1 file, 6.0 GiB
  Single files of at least 1.0 GiB in your user data, not modified for more than
  365 days. Check them before you act.
  Not modified for more than 90 days: 1 file, 6.0 GiB
  Not modified for more than 180 days: 1 file, 6.0 GiB
  Not modified for more than 365 days: 1 file, 6.0 GiB
  These counts go by modification time only. They include files that are left
  out below for a recent use or change.
  Last used long ago: none. Last use unknown or not checked: 1 file, 6.0 GiB.
  With an archive route: none. Without one: 1 file, 6.0 GiB. This only tells
  whether a mirror in the config covers the folder of the file.
     6.0 GiB  700 days old  ~/work/notes/film
              Modified 2021-12-14. Last use unknown: this system has no
              Spotlight. No archive route.
  Not looked into, because "diskmap report" judges them as a whole: 1 folder,
  5.0 GiB. If it leaves one out for a recent use, the other old files in it are
  in neither list.

Sizes are allocated space, not a promise of what would be freed. A file with
several hard links is listed once. This report changed nothing.
`
	for _, days := range []int64{30, 900} {
		index := "Index " + currentOf(t, devTree(t, "", toolFiles(days)...))
		if out := reported(t, "--all"); out != index+report {
			t.Errorf("%d days: report printed\n%swant\n%s", days, out, report)
		}
		var out strings.Builder
		if err := printFiles(t.Context(), []string{"--all"}, nil, &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != index+files {
			t.Errorf("%d days: files printed\n%swant\n%s", days, out.String(), files)
		}
	}
}

func TestClassificationOfEarlierRules_AsksToClassify(t *testing.T) {
	data := devTree(t, "", toolFiles(30)...)
	db, err := sql.Open("sqlite", currentOf(t, data))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE classification SET version = 2")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	commands := []string{"dev", "report", "files", "plan"}
	for _, command := range commands {
		out, _, code := diskmap(t, command, "--json")
		if code != 1 || !strings.Contains(out, `"error":{"code":"unclassified","message":"the index is not classified yet. To classify it, run: diskmap classify '`) {
			t.Errorf("%s: exit code %d, printed\n%s", command, code, out)
		}
	}
	if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, command := range commands {
		if out, stderr, code := diskmap(t, command, "--json"); code != 0 || strings.Contains(out, "unclassified") {
			t.Errorf("%s: exit code %d, printed\n%s%s", command, code, out, stderr)
		}
	}
}
