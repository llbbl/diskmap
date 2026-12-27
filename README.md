# diskmap

Index a Mac's disk into SQLite, find what is taking space, and move what you don't use
to slower storage, with a log of every move.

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
diskmap doctor
```

- It checks the config, access to each folder, that each drive is connected and is the right one, and free
  space. Each line says `ok`, `warn`, `fail` or `unknown`, and how to fix anything that isn't ok.
- The exit code is 1 if anything failed and 0 otherwise. `unknown` doesn't count as failed, so a share that never
  answered still gives 0. Read the summary line too.
- To make sure a drive is always the same one, copy the UUID that `doctor` prints into `volume_uuid` for
  that destination. Some network shares don't report one.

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
- A project is skipped if its `target` is listed in `scan.exclude` or contains something that is.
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
- Ctrl-C stops safely and keeps earlier indexes. macOS can ask for access to a folder during a scan. The scan, and
  stopping it, waits for your answer. Full Disk Access avoids that; `diskmap doctor` checks it.
- An index from this version can't be opened by an earlier diskmap. Older indexes still open here.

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

`scan` and `import` do this for the index they just made. If only that part fails, the index is still there, and the
message has the command to try again. Scans and imports started in the viewer aren't classified yet, so run `classify`
after them, and again after you change `[rules]` in the config. For now it only prints a summary. A report comes next.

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
- Caches are looked for in their default places in your home folder, not where a tool's settings may have moved them.
- The result goes into a copy that then replaces the index, so an open viewer isn't disturbed. This needs free space
  for a second copy for a moment. Ctrl-C keeps the earlier result. A crash can leave an `index-*.db.partial-*` folder,
  which you can delete.

## Config
Copy `config.example.toml` to `~/.config/diskmap/config.toml` and edit it.
Real paths belong there, not in this repo.
