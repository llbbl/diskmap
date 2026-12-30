# diskmap

diskmap finds what takes up the disk of a Mac or a Linux computer, and helps you move what you don't use to slower storage,
with a log of every move. [Linux](#platforms-and-status) can't do all of it.

It is for people who run short of space and don't want to delete on a guess, such as a developer with many old projects. A scan
may show that `~/Projects/old-shop` holds 30 GiB of `node_modules` and `target` and has been idle for 412 days, or that a folder
of videos in `~/Documents` has not changed for two years and could go to a network share.

## How it works

- **Index:** a parallel walk of the disk, written to SQLite. Only names, sizes and times are read.
- **Classify:** build output (`target/`, `node_modules`, `.venv`), tool caches, or your own data,
  plus when each project was last touched.
- **Report:** the largest stale build output, and big files you haven't used in a while.
- **Move:** only from a plan you approve.

The index, the config and the record of moves are files on your computer and in the places that you set.

Nothing is deleted on its own. A move from a plan first copies and verifies the files, and keeps the originals. Removing them
is a separate step that you approve, after the copy is verified, and it is logged. Only move mode in the viewer, which is off
until you switch it on, does both with one key. Moving Cargo `target/` folders with
`diskmap rust-targets --apply` is one step: each original is removed once its copy is verified and logged. `diskmap prune`
deletes only diskmap's own old indexes, and only with the code from its list. Read [Moving files](docs/moves.md) before any of these.

## First session

These steps change none of your files. They add diskmap itself, its config and its indexes. There is no release or package yet,
so build from source with the Go version in `go.mod`:

```sh
git clone https://github.com/llbbl/diskmap
cd diskmap
go install ./cmd/diskmap                                      # puts diskmap in $(go env GOPATH)/bin, or in $GOBIN
mkdir -p ~/.config/diskmap ~/diskmap-data
cp -n config.example.toml ~/.config/diskmap/config.toml       # on Linux: config.linux.example.toml
```

Edit the config: set `scan.roots` to what you want to scan, and remove or change the destinations to match your drives. Then
check the setup and open the viewer:

```sh
diskmap doctor    # only reads; says how to fix what isn't ok
diskmap tui
```

In the viewer, press Tab to reach **New scan**, then `s` and `y`. When the scan is done, **Browse** shows the folders with their sizes
and **Reports** what is worth a look. Press `?` for all keys. The viewer can also copy and delete originals, each only after you
confirm it unless move mode is on, so read [Moving files](docs/moves.md) before you use those keys.

Without the viewer, or in a script:

```sh
diskmap scan
diskmap report
```

On a Mac, give your terminal Full Disk Access, or macOS can stop a scan to ask for access to a folder.

## Guides

| Guide | For |
|---|---|
| [Getting started](docs/getting-started.md) | Build, config and `diskmap doctor` |
| [The viewer](docs/interactive.md) | `diskmap tui` |
| [Scanning](docs/scanning.md) | Scans, destinations, gdu imports and classification |
| [Reports](docs/reports.md) | What takes space, duplicates, developer tools, Time Machine |
| [Scan history](docs/history.md) | Earlier scans, pins, pruning and comparing |
| [Moving files](docs/moves.md) | `rust-targets`, plans, copies, removal, recovery and protected paths |
| [Linux](docs/linux.md) | What works there and what doesn't |
| [JSON output](docs/json.md) | The fields that `--json` prints |

## Platforms and status

diskmap is in early development, with no release yet. See the GitHub issues for what is planned.

- **macOS** is where it is used.
- **Linux** builds and passes CI, but hasn't been used on real hardware. `apply`, `timemachine` and `scan --destination` don't
  work there. See [Linux](docs/linux.md).

## Development

See [docs/development.md](docs/development.md) for the build, tests and checks.
