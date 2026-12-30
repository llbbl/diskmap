# Scan history

For keeping, pinning, pruning and comparing earlier scans. Back to the [README](../README.md).

## History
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

## Pin and prune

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

## Compare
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

- Two indexes named by path need no config. If there is a config, it must be readable and valid TOML, because it can set a
  [memory limit](getting-started.md#memory-limit).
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

