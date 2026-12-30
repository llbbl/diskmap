# diskmap

Index the disk of a Mac or a Linux computer into SQLite, find what is taking space, and move what
you don't use to slower storage, with a log of every move. [Linux](#linux) can't do all of it.

Status: planning. See the GitHub issues for the roadmap.

## Idea
- **Index:** a parallel walk of the disk, with one SQLite writer committing in batches.
- **Classify:** build output (`target/`, `node_modules`, `.venv`), tool caches, or your own data,
  plus when each project was last touched.
- **Report:** the largest stale build output, and big files you haven't used in a while.
- **Move:** only from a plan you approve. Files are copied, verified, logged, then removed.
  Nothing is deleted on its own.

## Usage
Check the setup first. `doctor` only reads and changes nothing:

```sh
go install ./cmd/diskmap   # needs Go 1.27
diskmap version            # works without a config
diskmap doctor
```

- It checks the config, access to each folder, that each drive is connected and is the right one, and free
  space. Each line says `ok`, `warn`, `fail` or `unknown`, and how to fix anything that isn't ok.
- The exit code is 1 if anything failed and 0 otherwise. `unknown` doesn't count as failed, so a share that never
  answered still gives 0. Read the summary line too.
- On a Mac it also counts the places that diskmap expects to be kept but [Time Machine](#time-machine) reports as excluded, and those
  where that isn't known. This takes 5 seconds at most and never counts as failed, and the viewer's Doctor page doesn't show it.
- To make sure a drive is always the same one, copy the UUID that `doctor` prints into `volume_uuid` for
  that destination. Some network shares don't report one.
- On macOS, it warns if a destination says that it can't rename without replacing, because `diskmap apply` only copies folders to such a share, not single files, and nothing to such a local drive.
- `diskmap doctor --links` also lists broken symlinks among those in the current index. It never changes them.
  Following a symlink can mount a share that is set up to mount on demand, wake a disk or make the system fetch the listing of a cloud folder.

Move Cargo `target/` folders to an external drive and leave a symlink in their place:

```sh
diskmap rust-targets                        # list what would move from the home folder
diskmap rust-targets ./my-project           # list one project only
diskmap rust-targets --apply ./my-project   # move it
```

Flags go before paths. The destination is the one `rust_targets` folder set in the config. Its drive
must be mounted and have room for each folder plus 1 GiB. A destination that leads outside the drive's
`root`, through a symlink or another mount, is refused.

- A copy is named after its git repo plus the path inside it (`app`, `app-src-tauri`), or after its path
  below the home folder if it is in no repo. A short hash is added when another project has that name.
- A project is skipped if its `target` is listed in `scan.exclude` or contains something that is. The same goes for
  [protected](#protect-files-and-projects) paths.
- Each folder is copied and verified before the symlink is made. The original is removed only after
  the move is in both logs: `moves.jsonl` in `data_dir` and next to the config file. These must be two
  different files.
- If a move is interrupted, run the same command again to finish it, before you build. Until then the
  original is at `target.diskmap-old`. Whatever is left of it is compared with the copy again before it
  is removed. If they don't match, diskmap keeps both and you decide which one to delete.
- Unfinished copies are in `.diskmap-staging` inside `rust_targets`, each with an `owner.json` that names
  its move. diskmap discards only a copy that belongs to the move it is resuming. It stops at any other
  copy there and leaves it for you to check. It ignores `*.diskmap-partial` folders from earlier versions.
- If a build creates a new `target` during a move, diskmap stops and keeps both. Stop builds and
  editors that run cargo before you use `--apply`. diskmap compares the original with the copy just before
  it removes the original, but a program that still has a file open can write to it after that check, and
  that write is lost. Only size, modification time, mode and link targets are compared, not contents.
- `cargo clean` removes only the symlink, so the copy stays on the drive. After the next build, diskmap
  skips the project and names the earlier copy. Delete that copy yourself, then run again.

### Scan
Build the index from the disk itself:

```sh
diskmap scan              # the roots in the config
diskmap scan ~/Projects   # only this folder
```

This writes a new `index-<timestamp>.db` to `data_dir` and points `current.db` at it, as an import does. Only names, sizes
and times are read. No file is opened, so nothing in cloud storage gets downloaded.

- `scan.exclude` always applies. Symlinks are recorded but not followed. Other drives are left out unless
  `one_filesystem = false`.
- The index records which folders could not be read or were left out, so missing contents don't look deleted.
- macOS keeps some of its own folders closed, even with Full Disk Access. They are only counted, not listed as a problem,
  unless you scan such a system folder itself.
- Ctrl-C stops safely and keeps earlier indexes. macOS can ask for access to a folder during a scan. The scan, and
  stopping it, waits for your answer. Full Disk Access avoids that; `diskmap doctor` checks it.
- An index from this version can't be opened by an earlier diskmap. Older indexes still open here.

To see what is already on an external drive or a network share, scan a destination from the config:

```sh
diskmap scan --destination nas
```

- This writes nothing on the destination outside `data_dir`, in case you keep that there. It is refused unless the drive or
  share is connected and, if `volume_uuid` is set, is the right one. If that changes during the scan, no index is made.
- The index is a list of names, sizes and times, only as new as the scan. It doesn't say that a copy is intact.
- It covers the whole `root`, without other drives mounted below it, `data_dir`, unfinished copies in `.diskmap-staging` and
  what `scan.exclude` lists.
- `current.db` stays as it is. The scan isn't classified, and `report`, `files`, `dev`, `plan` and `classify` refuse it. `diskmap history`
  shows it as `destination nas`, the viewer can browse it, and `diskmap diff` compares it if you name it.

Then see which files of your mirrored folders are listed there. Without `--check`, this only reads the two indexes, so the drive or share can be away:

```sh
diskmap present          # every destination, the first 10 files of each kind
diskmap present nas      # only this one
diskmap present --all    # every file
diskmap present --check  # also read the files that differ only by time, and compare them
```

- For each folder in `[destinations.<name>.mirror]`, it compares the current index with the latest scan of the destination by path, size
  and time. It counts what is listed at the destination, what is different there, what isn't there and what can't be told.
- The result is as old as the two scans and isn't a verified copy, so don't delete
  anything because of it.
- `--check` reads the files with the same size and another time in full at both places, so the destination must be connected and it can take long.
  It says which have the same content now. That is recorded nowhere and is not a verified copy. Files listed with the same size and time are not read.
- A mirrored folder inside another one is compared only with its own mirror, as in a plan.
- The scan must be of the volume in `volume_uuid`, or without that, of the `root` in the config. With a matching UUID, a `root` inside or above the scanned one is not accepted either. Otherwise nothing is compared.
- A file with the same name and size at another path is only a hint that it was moved by hand.
- It needs a scan made by this version or a later one, because older indexes and imports don't say what is a regular file.

### Import a gdu scan
Build the index from a [gdu](https://github.com/dundee/gdu) export:

```sh
gdu -n -x -o scan.json ~        # Homebrew installs it as gdu-go
diskmap import scan.json
```

This writes a new `index-<timestamp>.db` to `data_dir` and points `current.db` at it. Earlier indexes are kept.

- `data_dir` must already exist. diskmap won't create it, in case it is on a drive that isn't mounted.
- If the export is cut off or malformed, the import fails and `current.db` stays as it was. Ctrl-C stops safely.
  A crash or a second Ctrl-C can leave `index-*.db.partial*` or `index-*.db.link` files, which you can delete.
- A file with several hard links counts once in each folder's size, so a folder can show more than gdu does.
- Hard links are matched by disk and inode. If the scan covers several disks, use an export made straight from
  the scan: one that gdu made from its own database doesn't say which disk a file is on, so files can be merged.
- `current.db` is only ever replaced if it is a link to an index. Anything else there makes the import fail.
  On exFAT, FAT32 and HFS+ drives this is checked just before the switch, so don't change `current.db` during an import.
- For folders, `dirs.mtime` is the newest time anywhere below them, because that is what gdu exports.

### Classify
Find projects, build output, tool caches and your own data in an index, without another scan:

```sh
diskmap classify              # the current index
diskmap classify <index.db>   # another one
```

`scan` and `import` do this for the index they just made, also in the viewer. If only that part fails, the index is still
there, and the message has the command to try again. Run `classify` again after you change `[rules]` in the config, or
if a newer diskmap with other built-in rules says that an index is not classified yet. It only prints a summary.
`diskmap report` shows the details.

- A project is a folder with a `go.mod`, `package.json`, `Cargo.toml` or `pyproject.toml`. Everything in a git repo is one
  project, so one active package keeps the whole repo active. Your home folder itself is never a project.
- A project's last activity is the newest file in it, apart from build output, `.git` and times in the future.
  Commits and checkouts in the repo count too. A commit made in a linked worktree elsewhere isn't seen, although changed
  files are. The age is measured at the end of the scan.
- Activity is unknown, not old, if part of the project is missing from the index, no file has a usable time, or the
  index doesn't say what is missing or when the scan ended. One file in `scan.exclude` is enough. It is also unknown for a
  project without a git repo, if a repo above it could own it that the index can't show: because the scan started below
  your home folder or on another drive, or because a folder above the project could only be read in part.
- `dist`, `build` and `.next` count as build output only beside a `package.json` outside the home folder itself. They
  don't if a git repo is below them, or if some of their contents are missing and could be one.
- Nothing in `~/Library`, in a dot-folder such as `~/.vscode`, in an `.app` or in `/Applications`, `~/Applications`,
  `/Library`, `/System`, `/opt`, `/usr` or `/nix` is a project. Build output there has no known owner, unless the `.app` is
  in a project.
- A gdu export doesn't say which folders gdu was told to ignore, so activity there goes unnoticed.
- Installed toolchains, and everything else in `~/.rustup`, `~/.nvm`, `~/.pyenv`, `~/.rbenv` and `~/.local/share/uv`, aren't projects or
  your own data, so nothing suggests moving them.
- Caches and toolchains are looked for in their default places in your home folder, not where a tool's settings may have moved them.
- The result goes into a copy that then replaces the index, so an open viewer isn't disturbed. This needs free space
  for a second copy for a moment. Ctrl-C keeps the earlier result. A crash can leave an `index-*.db.partial-*` folder,
  which you can delete.

### Report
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

### Developer tooling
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

### Large old files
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

### Files with the same size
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

### Plan
Preview which unused user data could go to archive storage. This never moves, changes or removes your files:

```sh
diskmap plan               # the current index
diskmap plan --all         # also every folder that is left for you to decide
diskmap plan --save        # also write the plan to plans/plan-<timestamp>.json in data_dir
```

- Set where folders go with `[destinations.<name>.mirror]` in the config. The closest mirrored folder wins, and the path
  below it stays the same. A folder that contains another mirrored folder is left for you to decide.
- Only unused user data from the report whose last use is known is planned. Each folder is checked again on the disk, without
  opening a file. One that changed, now belongs to a project, holds something in `scan.exclude` or something
  [protected](#protect-files-and-projects), is partly in the cloud,
  or has something at its target already is listed for you to decide, with the reason. The
  exception is a folder that is at its target in full.
- If something is at the target, it is compared by names, sizes and times, never by contents. A folder that is there in full is
  listed as "Already at the destination, not verified". A run of the saved plan doesn't copy it, but
  [records it](#record-what-is-already-there). Otherwise you see how many files are there,
  differ or are new. That takes one lookup for each file, which can be slow on a network share. It proves no copy, so
  keep the originals. If diskmap made the copy itself, `diskmap moves` says whether it was verified.
- A plan is only saved if each destination is connected, is the volume in `volume_uuid` if that is set, and keeps 1 GiB free.
  Destinations of the same total size are counted together, because they could share their space.
- If `[rules]` in the config has changed, run `diskmap classify` before you save a plan.
- A plan never replaces another one. If the filesystem of `data_dir` can't guarantee that, as with exFAT, saving fails.

`diskmap apply` copies what is in a saved plan. A copy only reads the originals, so it frees no space until you also
[remove them](#remove-the-originals):

```sh
diskmap apply <plan>                    # check it again and print the codes
diskmap apply <plan> --approve <code>   # copy, and keep the originals
diskmap apply <plan> --remove <code>    # delete the originals of what was copied
```

- The file is a selection: you can remove entries first, or add some from a newer plan of the same scan. Each entry must be
  exactly as in a plan made now, or the file is refused with the reason. The code is only good for the file as it is.
- Each folder is checked once more right before its turn, copied to `.diskmap-staging` on the destination, read back and compared,
  and only then renamed to its target. Nothing at the destination is ever replaced, except on the kind of share below.
- Some network shares, such as SMB shares on macOS, can't rename without the risk of replacing something. A run tests that once
  on each network destination, in `.diskmap-staging`. There it makes an empty folder at the target, records it, and puts the
  copy in its place. An empty folder that someone else makes at that exact path in the instant before the rename is replaced; a
  folder with anything in it never is. Single files and folders with files that are hard links of each other aren't copied there,
  and the plan is refused with that reason. A share that doesn't say when a folder was made is refused too.
- If a run to such a share stops and leaves an empty folder at the target, the next run finishes with it if it is the recorded one.
  An empty folder that isn't recorded is never removed: the run names it, and you can remove it if it isn't yours. The checked
  copy stays in the staging folder meanwhile and isn't copied again.
- The first failure stops the run. So does Ctrl-C, which removes the unfinished copy. After that, or after a crash, run the same
  command again: it cleans up, leaves out what was copied before and copies the rest. After a power loss or if the drive was
  pulled out, it can stop instead. Then it names the staging folder and says what to check before you delete that by hand.
- A copy that was stopped while it was renamed is only finished if every file is still the one that was made, with the
  recorded name, kind, size and time, and if those still in the staging folder have the same content too. Permissions and
  extended attributes aren't compared again, and a `.DS_Store` can be missing, or new at the target, because of Finder.
  If anything else differs, the run stops, changes nothing and names what is left. Keep that until you know that an
  intact copy of each file exists, because you can have removed the originals since.
- What an interrupted run left in the staging folder is only removed by a run of the same plan file, once the originals have
  passed its check. That compares their names, kinds, sizes and times. Only if the copy there was already checked, `diskmap apply`
  also reads every original file of it, but not its extended attributes, with or without `--approve`. If one can't be read or
  has other content, the copy stays and nothing is copied.
- What another plan file left unfinished is finished if a part of it is at its target already, or else it stays, with a
  warning. It only stops a run that needs the same target.
- Folders that have to be made above a target are private to you. Names, times, links, hard links and extended attributes must
  arrive. Permissions and owners are kept if the destination allows it.

Saving a plan needs a scan made by this version or a later one, because older ones have no ID to tell them apart.
This version still reads and finishes the plans that the last one saved. An earlier diskmap can't read a plan with a folder to
[record](#record-what-is-already-there).

`diskmap moves` lists the copies made from a plan, the newest first, and how far each one got. `verified` means that the copy was
checked and diskmap left the original as it was, `removing` that a removal of the originals began, and `done` that it finished. The
record is kept twice, as `moves.db` in `data_dir` and next to the config file, which must be different folders on file systems that
support locks. Moves of `rust-targets` are not in it. As soon as this version runs an approved plan or a removal, even one
that copies or removes nothing, an earlier diskmap refuses to use the record.

`diskmap audit [--full] [move ID]` compares the copies with that record and changes nothing. It looks at names, kinds, sizes, times
and link targets, and with `--full` it also reads every copied file, which can take as long as the copy did. The exit code is 1 if it
found a problem. A drive that isn't connected is listed as not checked, which alone still gives 0. Extended attributes, which include
resource forks on macOS, aren't in the record, so matching contents say nothing about them.

It also looks for the originals, but never reads them. It names those that are gone or changed and whose copy isn't as it was
recorded either. Originals that are still there after a finished removal, or can't be looked at, are a problem too, and so are those
that are gone before a removal while the drive with their copy isn't connected. If the copy is fine or its drive isn't connected,
originals that changed since the copy are only listed.

### Record what is already there
A folder that is already at its destination can be recorded as a copy after both sides are read, and its originals are removed
only by the usual [removal step](#remove-the-originals). `diskmap apply <plan> --approve <code>` does that after its copies:

- Every file is read in full on both sides. Names, contents, sizes and link targets must be equal, and times up to 2 seconds,
  also those of folders and links. What is at the destination is flushed to the drive and read back from there, and is never changed.
- With any difference, such as a file less or more or a name in another case, that folder isn't recorded. diskmap changes nothing
  on either side, the output says why, and the run goes on with the next one.
- `diskmap moves` marks it as `adopted`.
- If one side is a network share, it could lead back to the originals. So each file there must have a change time that shows that it is
  another one, more than 2 seconds after its modification time and apart from that of the original. Not every share has such times,
  and without them the folder isn't recorded.
- A new plan leaves out what is recorded as a verified copy at the same place already, and says so.

### Remove the originals
After that, the archive has the only copy, so look at the copies first. Without a flag, `diskmap apply <plan>` lists what is
recorded as copied and prints the removal code, which is another one than for the copy. A removal deletes the originals that
still match their copy:

```sh
diskmap apply <plan>                   # list them and print the removal code
diskmap apply <plan> --remove <code>   # compare them with their copies, then delete them
```

- The code covers everything that was copied with this plan file, also if its drive isn't connected now. It changes when another
  entry is copied. diskmap doesn't ask again.
- All of the copy is read again and must still have the recorded content before anything of an entry is deleted. Each original must
  still be the file that was copied, and is read again too, right before it goes. This takes about as long as the copy did.
- If anything differs, is [protected](#protect-files-and-projects) or can't be read, the entry stays and the next one follows. If an
  original changed, the copy has the version from before, and you decide by hand which one to keep.
- Only what was copied is deleted. A file that you added since stays, with the folders that hold it. So does a `.DS_Store` that
  Finder changed. The output lists them. It counts symlinks as files.
- A failure in the middle of an entry stops the run, and so does Ctrl-C. Run the same command again to go on with what is
  left. The exit code is 1 unless everything the code covers was finished.
- A crash after the last original went, but before that was recorded, can leave an entry as `removing` for good. diskmap can't tell
  that from a drive that isn't mounted. Nothing is lost then, and the other entries aren't held up.
- Local Time Machine snapshots can hold the space for about a day.

### History
List the scans that are kept, the newest first. This only reads:

```sh
diskmap history
```

```
Scan history: 2 scans, 800 MiB of the 10 GiB budget
  Ended             Files      Used     Change    Index    Name
  2026-03-01 09:14  2,041,880  410 GiB  +3.0 GiB  402 MiB  index-20260301-090000.000.db  current
  2026-02-01 09:10  2,020,113  407 GiB            398 MiB  index-20260201-090000.000.db
```

- `Used` is what the scanned folders take up and `Index` the size of diskmap's own file. `Change` is since the scan before it of
  the same folders. It misleads if one of the scans could not read a folder. `diskmap diff` warns about that.
- The total includes files left by unfinished scans. If it is over `budget` under `[history]` in the config, there is a warning,
  also after a scan or import. Nothing is deleted on its own.
- For scripts, `report`, `files`, `dev`, `duplicates`, `diff`, `present`, `history`, `moves`, `audit`, `doctor`, `plan`, `apply`, `prune` and `timemachine` can print [JSON](docs/json.md) with `--json`.
  `apply` and `prune` do so only for the check and the preview.

Pin a scan to keep it when pruning. `diskmap history` then shows `pinned` next to it:

```sh
diskmap pin <scan>    # by path or by name in data_dir
diskmap unpin <scan>
```

A pin is an empty file next to the index, `<index>.pin`. The index itself is not changed.

Delete the oldest scans that are over the budget. Without a code this only lists them:

```sh
diskmap prune
diskmap prune --remove <code>    # the code printed with the list; it changes when the list does
```

- This deletes only diskmap's own index files, never scanned files. The current scan, pinned scans, the newest two of the same
  folders, copies that you renamed and anything that can't be read as an index stay, even if that is over the budget.
- Leftovers of unfinished scans stay too, and no scan has to go for them. The list says how to delete them by hand.
- A small summary of each deleted scan stays, so `diskmap history` still lists it as `summary only`. It can't be opened or
  compared any more, and a saved plan made from it can't copy anything more.

### Compare
See what grew or shrank between two scans. This only reads the indexes:

```sh
diskmap diff                    # the two scans that ended last, the 10 largest increases and decreases
diskmap diff --all              # every row
diskmap diff <old.db> <new.db>  # any two indexes, by path or by name in data_dir
```

```
Overall change
     +10 GiB  90 GiB before, 100 GiB now  ~

Added: 1 folder, +12 GiB
Removed: none
Changed: 1 folder, -2.0 GiB
Unknown: none

Largest increases: 1 folder
     +12 GiB  added    ~/Documents/holiday-videos
```

- A folder that is in only one index is one row, with everything below it. A folder in both is a row for the files
  directly in it, so a single new or deleted file shows up in the row of its folder, if it changes the size.
- Only sizes and names are compared, not contents. A renamed folder is one removed and one added row. Files of the same
  total size that replace others in a folder aren't noticed.
- A folder is unknown, not added or removed, if one of the scans may not have looked: it could not be read, was
  excluded, is on another drive, or the index doesn't say what was left out. A gdu export and an index from an early
  version don't, so a folder is only compared with one of those if its files have the same names in both.
- If a file with several hard links changed while it was scanned, its folder is unknown too, because the index has more than
  one size for it.
- What both scans left out for the same reason, such as an excluded folder or one protected by macOS, isn't listed.
- The overall change comes from the totals of the scanned folders. A file with several hard links is in the size of each
  row that has one, so rows can add up to more, and so can the totals of what was added or removed. diskmap warns if all
  rows together don't add up to the overall change.
- Only folders that were the start of both scans are compared. The indexes don't record which drive was mounted, so there is
  a warning if a scan reached a folder where drives are usually mounted, such as `/Volumes`, `/mnt` or `/media`.
- A decrease says how much less is allocated in that folder, not how much free space the drive gained.
- The viewer shows the same comparison: press `c` on two scans in its History.

### Time Machine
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

### Viewer
Scan, browse and read the report in one place:

```sh
diskmap tui
```

- **Browse** shows the folders of a scan with their sizes. In a classified scan it also shows what a folder is, such as build
  output or a tool cache, and when a project was last active. Press `e` on a folder to estimate what
  removing it would free.
- **Reports** has the sections of `diskmap report`, with the evidence for the selected row. Enter shows its folder in Browse,
  and Esc leads back. Press `f` for the list of `diskmap files`, where Enter shows the file in Browse and `d` goes to
  the next age: 90, 180 or 365 days, or `nas_after_days`. Press `p` for the preview of `diskmap plan`: it checks the
  folders on the disk and moves nothing. There, Space leaves a folder out or puts it back, and `s`
  saves the rest of the plan as `--save` does. On the report, press `a` for the saved plans: Enter checks one as
  `diskmap apply <plan>` does. There, press `c` and then `y` to copy, as `--approve` does, or `D` and then `y` to
  [delete the originals](#remove-the-originals) of what was copied, as `--remove` does. No code has to be typed.
  Esc stops a copy or a removal safely, and quitting asks first. Originals that are gone by then stay gone.
- **History** opens earlier scans and compares two of them. Press `c` on one scan and then on another. The one that ended
  first is the old side, and `x` swaps them. Enter on a row shows its folder in Browse, in the scan that has it.
- **Doctor** checks the setup, and **New scan** scans or imports and then classifies.
- Such a removal is the only way the viewer deletes files you scanned. It never runs a cleanup command. Press `?` for all keys.

## Protect files and projects
List what has to stay where it is in the config:

```toml
[protect]
paths = ["~/Documents/taxes", "~/Projects/app"]
```

- diskmap never moves a protected file or folder, anything in it, or a folder that holds it. It also never moves anything
  into it. For a project, list its folder: that covers its build output too.
- Unlike `scan.exclude`, protected paths are still scanned, and reports show their size.
- The config is read again for each command, so a new entry also stops a plan that you saved or approved earlier.
- A path stays protected while nothing is there. `diskmap doctor` lists all protected paths and warns about missing ones.
- If a protected path goes through symlinks, those stay in place too. A symlink inside a protected folder is kept, but what
  it leads to is only protected if you list that as well.
- Reports and the viewer mark what is protected, also a folder that only holds something protected. It counts in the
  totals, but not in what they call eligible for cleanup. Build output is marked for its own folders, not
  for others in the project.
- They show no cleanup command for a protected cache, nor for another one that the same command cleans. That goes by
  the usual cache folders of each tool by name, whether the scan covered them or not. diskmap doesn't know a cache in a
  folder of your own, like a custom `GOMODCACHE` or a usual folder that is a link to another drive, so protecting that
  doesn't take the command away from the tool's other folders.

## Linux
- These work: `scan`, `classify`, `report`, `files`, `dev`, `duplicates`, `diff`, `history`, `import`, `doctor`, and `rust-targets` to a mounted
  ext4, xfs or btrfs drive.
- `apply` doesn't work, because Linux has no last-use dates that diskmap could plan from. `plan` stays empty for the same reason.
- `timemachine` is refused, because Time Machine exists only on macOS.
- `scan --destination` is refused, because diskmap can't check which drive or share is mounted. So `present` has nothing to compare with.
- diskmap can't check which drive is mounted, so make sure that it is the right one before you use `rust-targets --apply`.
- It builds and passes CI on Ubuntu (amd64, ext4), but hasn't been used on real hardware. xfs, btrfs, network shares and arm64
  are untried.

## Config
Copy `config.example.toml`, or on Linux `config.linux.example.toml`, to `~/.config/diskmap/config.toml` and edit it.
Real paths belong there, not in this repo.

## Development
See [docs/development.md](docs/development.md) for the build, tests and checks.
