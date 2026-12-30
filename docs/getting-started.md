# Getting started

For setting up diskmap and checking that it can reach your folders and drives. Back to the [README](../README.md).

## Build

You need the Go version in `go.mod`. In a clone of the repository:

```sh
go install ./cmd/diskmap   # puts diskmap in the bin folder of $(go env GOPATH), or in $GOBIN
diskmap version            # works without a config
```

## Config

Copy `config.example.toml`, or on Linux `config.linux.example.toml`, to `~/.config/diskmap/config.toml` and edit it.
Real paths belong there, not in this repo.

diskmap reads the file that `$DISKMAP_CONFIG` names, or else `diskmap/config.toml` below `$XDG_CONFIG_HOME` or `~/.config`.
The folder in `data_dir` holds diskmap's own files and must already exist. To keep files and folders from being moved, see
[Protect files and projects](moves.md#protect-files-and-projects).

### Memory limit

By default, diskmap sets no limit on its memory. To have a command stop with an error when it uses too much, add this:

```toml
[memory]
limit = "4 GiB"
```

- It applies to `scan`, `classify`, `report`, `files`, `dev`, `diff`, `duplicates` and `plan`. A command that stops leaves nothing
  half done: the unfinished index is removed, earlier ones stay as they are, and no plan is saved. If a scan stops only while it
  classifies its new index, that index stays and the message has the command to classify it.
- The limit counts only the memory that Go manages. SQLite has its own, and the limit can't catch that. In our
  [measurements](development.md#memory), most of the growth of `scan`, `classify`, `report` and `duplicates` with the number of
  files was outside Go memory. diskmap can also use more between two checks. So this is no cap on what the whole program takes up in RAM.
- `apply` and `back`, also in the viewer, never stop half way because of it. Instead they refuse a folder with too many files for the
  limit before they write or delete anything of it, and say how many files the limit allows: they estimate 16 MiB plus 4 KiB for each
  file in the folder. If one folder of a plan is too large, nothing new of that plan is copied, but a removal goes on with the others.
  What an interrupted run began can still be finished under any limit. The check then prints a code for that, and `c` does it in the viewer.
- `audit` and the scans and reports in the viewer ignore it. So do all commands that aren't named here, except that
  `diskmap doctor` shows the limit if one is set.
- It is also Go's soft limit: close to it, the commands get slower because they clean up memory more often. If the environment
  variable `GOMEMLIMIT` is set, that is the soft limit instead, and the commands still stop at the one in the config.

## Doctor

Check the setup first. `doctor` only reads and changes nothing:

```sh
diskmap doctor
```

- It checks the config, access to each folder, that each drive is connected and is the right one, and free
  space. Each line says `ok`, `warn`, `fail` or `unknown`, and how to fix anything that isn't ok.
- The exit code is 1 if anything failed and 0 otherwise. `unknown` doesn't count as failed, so a share that never
  answered still gives 0. Read the summary line too.
- On a Mac it also counts the places that diskmap expects to be kept but [Time Machine](reports.md#time-machine) reports as excluded, and those
  where that isn't known. This takes 5 seconds at most and never counts as failed, and the viewer's Doctor page doesn't show it.
- To make sure a drive is always the same one, copy the UUID that `doctor` prints into `volume_uuid` for
  that destination. Some network shares don't report one.
- On macOS, it warns if a destination says that it can't rename without replacing, because `diskmap apply` only copies folders to such a share, not single files, and nothing to such a local drive.
- `diskmap doctor --links` also lists broken symlinks among those in the current index. It never changes them.
  Following a symlink can mount a share that is set up to mount on demand, wake a disk or make the system fetch the listing of a cloud folder.
