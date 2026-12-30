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
