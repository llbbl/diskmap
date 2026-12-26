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
Move Cargo `target/` folders to an external drive and leave a symlink in their place:

```sh
go install ./cmd/diskmap                    # needs Go 1.27
diskmap rust-targets                        # list what would move from the home folder
diskmap rust-targets ./my-project           # list one project only
diskmap rust-targets --apply ./my-project   # move it
```

Flags go before paths. The destination is the one `rust_targets` folder set in the config. Its drive
must be mounted and have room for each folder plus 1 GiB.

- A copy is named after its git repo plus the path inside it (`app`, `app-src-tauri`), or after its path
  below the home folder if it is in no repo. A short hash is added when another project has that name.
- Each folder is copied and verified before the symlink is made. The original is removed only after
  the move is in both logs: `moves.jsonl` in `data_dir` and next to the config file.
- If a move is interrupted, run the same command again to finish it. Until then the original is at
  `target.diskmap-old`.
- If a build creates a new `target` during a move, diskmap stops and keeps both. Stop builds and
  editors that run cargo before you use `--apply`.
- `cargo clean` removes only the symlink, so the copy stays on the drive. After the next build, diskmap
  skips the project and names the earlier copy. Delete that copy yourself, then run again.

## Config
Copy `config.example.toml` to `~/.config/diskmap/config.toml` and edit it.
Real paths belong there, not in this repo.
