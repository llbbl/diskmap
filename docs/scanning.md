# Scanning

For making, classifying and comparing indexes from the command line. Back to the [README](../README.md).

## Scan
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

## Import a gdu scan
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

## Classify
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
