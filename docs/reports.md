# Reports

For finding what takes space, and for scripts that read the results. Back to the [README](../README.md).

## Report
See what a classified index suggests looking at. This only reads, and never removes or moves anything:

```sh
diskmap report               # the current index, the 10 largest rows of each section
diskmap report --all         # every row
diskmap report <index.db>    # another index
```

```
Stale build output: 1 project, 30 GiB, idle for more than 90 days
  Removing all of it would free about 28 GiB. 2.0 GiB stays in use through hard
  links elsewhere.
  Clones, snapshots and later changes can make that less.
      30 GiB  412 days idle  ~/Projects/old-shop
              Holds node_modules, target. Last activity 2025-10-14.
  Active projects, not listed: 9 projects, 48 GiB

User data that may be unused: 1 folder, 12 GiB
  Removing all of it would free about 12 GiB.
  Clones, snapshots and later changes can make that less.
  Large files last used long ago: none. Last use unknown: 1 folder, 12 GiB.
      12 GiB  800 days old  ~/Documents/holiday-videos
              Newest file 2024-09-21. Last use unknown: Spotlight has no date for
              some files.
```

- It also lists tool caches, with the tool's own cleanup command if there is one, and `~/Library/Application Support`
  to review by hand. diskmap never runs these commands. They clean the cache that the tool is set to use, which may not
  be the listed folder. Poetry environments in its cache folder have their own row, because projects may still use them.
- Sizes are allocated space, not a promise of what would be freed. A file with hard links in several rows is in the size
  of each, but only once in the total of a section.
- Build output of a project with unknown activity, or without a known project, has its own total and is never called stale.
- Unused user data means the outermost folders of at least `min_unused_size` in which no file was modified for
  `nas_after_days`. A folder with missing contents or file times, or with a file in `scan.exclude`, isn't listed, only
  counted as undecided.
- A git repo, or a folder whose name has an extension such as `.photoslibrary`, is listed as a whole or not at all, because
  its contents only work together. It isn't listed if it also holds a project, build output or a toolchain.
- On macOS, Spotlight is asked when each file over 100 MB in the folders shown was last used, for at most 50 files per
  folder, 500 files and 10 seconds in all. It isn't asked about a file in the cloud or behind a link, which can happen with
  an imported export of a linked folder. A recent use takes the folder off the list, and so does a recent change to one
  of these files since the scan. Without a date the last use is unknown, which doesn't mean unused. The dates are from
  now, not from the scan, and aren't stored.
- Ages are counted to the end of the scan, with the rules stored by `classify`. If `[rules]` in the config has changed, the
  report says so and shows the command that applies the new ones.

## Developer tooling
See what developer tools keep on the disk and which project it belongs to. This only reads the index, and says what is there, not
what could go:

```sh
diskmap dev          # the current index, the 10 largest rows of each category
diskmap dev --all    # every row
```

- It lists project dependencies, build output, stores that several projects share, caches, and the installed versions of Rust (rustup),
  Node (nvm), Python (pyenv and uv), Ruby (rbenv) and Go (`~/sdk`). The total counts each file once, also
  if it has hard links in a store and in projects. Clones can't be seen, so with pnpm, uv or bun the total can be too high.
- Xcode's build output, simulators, the data of Docker Desktop on macOS and `~/.local/share/virtualenvs` are there too.
- "May be unused" adds up the dependencies and build output of projects that are idle for longer than `stale_days`, and of folders with no `go.mod`,
  `package.json`, `Cargo.toml` or `pyproject.toml` in any folder above them. That is evidence, not advice. If the scan left out contents above a folder,
  its owner stays unknown, and it isn't added. Neither is any store, cache or toolchain, nor these folders of a project if the config protects one of them.
- Without a project, these are never added: `__pycache__`, folders in a repository, and those in `~/Library`, `~/Applications`, hidden folders in the home folder,
  `/Applications`, `/Library`, `/System`, `/opt`, `/usr`, `/nix` or an `.app`. A project file directly in the home folder makes no project, but with one
  there, no folder without a project is added anywhere in the home folder.
- Everything is only looked for in its default place. An index from before toolchains were listed needs `diskmap classify` first.

## Large old files
The report judges the files directly in a folder as a group, so one new file next to an old video hides the video. This lists
such single files. It only reads, and changes neither the report nor a plan:

```sh
diskmap files              # not modified for nas_after_days, the 10 largest
diskmap files --days 90    # try a shorter time, only for this list
diskmap files --all        # every file
```

```
Large old files: 1 file, 10 GiB
  Single files of at least 1.0 GiB in your user data, not modified for more than
  365 days. Check them before you act.
  Not modified for more than 90 days: 3 files, 16 GiB
  Not modified for more than 180 days: 2 files, 13 GiB
  Not modified for more than 365 days: 1 file, 10 GiB
  ...
      10 GiB  500 days old  ~/Downloads/holiday.mov
              Modified 2025-08-14. Last use unknown: Spotlight has no date for
              it. Archive route: nas.
```

- Only files over 100 MB are looked at, whatever the config says. Those with at least `min_unused_size` allocated are listed.
- Files in projects, git repos, packages such as `.photoslibrary`, build output and caches aren't listed, and neither are those
  in a folder that could be a repo because some of its contents are missing. Any folder whose name has an extension counts as a
  package. Old files left out like this are added up below the list, except for projects, build output and caches.
- The home folder itself is never taken for a repo. Old files directly in it are listed even if some of its contents are missing.
- A folder that is old as a whole belongs to the report, so its files aren't repeated here. If the report leaves the folder
  out because one file was used recently, the other old files in it are in neither list.
- A file with several hard links is listed once, or not at all if one of its names is in a folder that the report or a cache
  section already covers. It is as new as the newest time that the scan has for any of its names, and a recent use of any name
  that could be listed takes it off.
- The counts for 90, 180 and 365 days go by modification time only. The list also asks Spotlight, with the limits of the
  report, and leaves out files used or changed within the days you chose. Without a date the last use is unknown, which doesn't
  mean unused.
- The archive route is the destination with the closest mirrored folder in the config, if there is just one. Only the names of the folders are
  compared, so a mirror that is written in another case or leads through a link isn't recognized. `diskmap plan` moves
  folders, not single files.

## Files with the same size
Files with the same contents have the same size. This counts the files that could be duplicates. Without `--check`, it only reads the current index and opens no file:

```sh
diskmap duplicates                       # files of 1 MiB or more
diskmap duplicates --min-size "100 MB"   # only larger ones
diskmap duplicates ~/Documents ~/Music   # only below these folders, compared with each other
diskmap duplicates --check               # also read these files, and show which have the same content
diskmap duplicates --check --max-read "50 GiB"  # stop before it is more than this, the largest files first
diskmap duplicates --check --all         # every file, not only the first 10 of each list
```

- The same size alone doesn't make a file a duplicate, so don't delete anything because of it.
- `--check` reads the files in full, which can take long, but a file with several hard links only once. It first says how much there is to read. After Ctrl-C it shows no result, so use `--max-read` to
  read only a part.
- Files in a group had the same content when they were read. That is recorded nowhere and is not a verified copy, and diskmap doesn't say which
  file to keep. The length of the extra copies is not what they take up, because clones share their space. That is a figure of its own:
  the most they take up, without the smallest copy of each group. It can be too high on Linux, where clones aren't known.
- Files that changed since the scan, can't be read or are only in the cloud are listed apart. Nothing is downloaded.
- A file with several hard links counts once. Empty files have a count of their own. Symlinks and files without a recorded time are left out,
  and so is what the scan could not read.
- Scans of destinations aren't used. It needs a scan made by this version or a later one, as `present` does.

## Time Machine
On a Mac, see which paths Time Machine excludes. This only asks, and changes no setting:

```sh
diskmap timemachine ~/Projects/app ~/Documents   # these paths
diskmap timemachine                              # the places diskmap expects to be kept
diskmap timemachine --suggest                    # build output that you could review for exclusion
```

- Each path is `included`, `excluded` or `unknown`, with the reason if it is unknown. `included` only means that Time Machine doesn't report
  the path as excluded right now. It can say that of a path that it never copies, such as a system folder. It doesn't mean that a
  backup exists, ran or can be restored.
- diskmap can't tell whether Time Machine is turned on, nor which rule excludes a path.
- This is only about the paths themselves. Something inside an included folder can still be excluded.
- If a path leads elsewhere through a symlink, such as a `target` moved by `rust-targets`, the place it leads to is asked about and shown.
- Without paths it covers the config file, protected paths, mirrored folders and their archives, the record of moves, saved plans, pinned
  scans and the current index, the copies of finished moves, and the 500 largest project folders in the current index. It lists those
  that are excluded or not known, each with why diskmap expects it to be kept, and counts the included ones. The text has up to 20 of each, and `--json` has all.
- Each excluded one and the folders above it are worth reviewing in the Time Machine settings.
- `rust_targets` folders are listed apart, because their contents can be built again.
- `--suggest` lists folders of 1 GiB or more in the current index that belong to a known project, if Time Machine doesn't report them as
  excluded: a `target` with a `CACHEDIR.TAG`, a virtual environment with a `pyvenv.cfg`, and `node_modules` with a `package.json` beside
  it. That file has to be there now too. Their contents can usually be built again. `--min-size` changes the limit, and `--all` shows more than the 10 largest.
- It leaves out and counts folders that are protected or could be in or around a place to keep, have contents missing from the scan,
  hold a Git repository or changed since. Other build folders, such as `dist`, tool caches and `rust_targets` folders are never listed.
- The scan can be old and the sizes are from then, so look at a folder first. Whether to exclude it is your choice, in the Time Machine settings.
- The exit code is 0 whatever the answers are.

## JSON output

For scripts, `report`, `files`, `dev`, `duplicates`, `diff`, `present`, `history`, `moves`, `audit`, `doctor`, `plan`, `apply`, `prune` and `timemachine` can print [JSON](json.md) with `--json`.
`apply` and `prune` do so only for the check and the preview.
