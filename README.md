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

## Config
Copy `config.example.toml` to `~/.config/diskmap/config.toml` and edit it.
Real paths belong there, not in this repo.
