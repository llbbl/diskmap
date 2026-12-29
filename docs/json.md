# JSON output

`diskmap report`, `files`, `diff`, `history` and `doctor` take `--json`, for use in scripts. It goes before other arguments:

```sh
diskmap history --json | jq '.data.used_bytes'
diskmap report --json | jq -r '.data.caches.rows[].command // empty'
diskmap doctor --json | jq -r '.data.findings[] | select(.level == "fail") | .message'
```

Other commands reject the flag. The exit code is the same as without `--json`.

## The envelope
Standard output has exactly one object on one line, also after an error. Errors go to standard error as text too.
It is empty for `-h` and for `--json=` with a value that can't be parsed, and can be empty or cut off if the program is interrupted.
With `--json`, a failed write to standard output, such as to a full disk, makes the exit code 1.

```json
{"schema":1,"command":"history","status":"ok","data":{},"warnings":[],"error":null}
```

| Field | Value |
|---|---|
| `schema` | The version of this format |
| `command` | The command that ran |
| `status` | `ok` (there can still be warnings), `problems` (it ran and found something that failed) or `error` (it could not finish) |
| `data` | The result, described below, or null if there is no result. Use `status` to see whether the command worked |
| `warnings` | A list of `{"code", "message"}`. The codes are listed with each command. `note` is for any other warning |
| `error` | null, or `{"code", "message"}`. The code is `usage` for a wrong flag or argument, `interrupted` after Ctrl-C, `unclassified` if the index needs `diskmap classify` first, otherwise `failed` |

The codes `note` and `failed`, and `other` in `unsure`, mean that there is no more specific code. One can replace them later without a new `schema`.

- Field names use underscores, and values of several words use hyphens. Only the values of `holds` are different.
- Names that end in `_bytes` are whole numbers of bytes. Times are in UTC, like `2026-03-01T09:14:00Z`. An unknown value is null,
  and so is a time that can't be written, with a year outside 0 to 9999.
- Paths are complete. If one is not valid UTF-8, `path` has replacement characters and `path_base64` next to it has the exact bytes.
  Scanned folders are the exception: an index doesn't keep their exact bytes.
  An imported gdu export has the replacement characters itself, so the exact bytes are lost.
- The output has your local paths in it, so look at it before you share it.

## history
| Field | Value |
|---|---|
| `used_bytes` | What all index files take up. It also counts kept summaries and leftovers of unfinished scans, so it can be more than the sum of `index_bytes` |
| `used_complete` | false if something could not be read, so that `used_bytes` is a minimum |
| `budget_bytes` | The budget in the config, or null if there is none |
| `scans` | The scans, the newest first |

Each scan has:

- `path`, and `current`: true for the scan that commands use if you don't name one
- `pinned`: also true if something is wrong with the pin marker, and then a warning says what
- `pruned`: only the summary is left
- `readable`: if false, a warning says why, `roots` is empty and the three fields after it are null
- `index_bytes`: the size of the index file, 0 if pruned
- `roots`: the scanned folders, a list of `{"path"}`
- `finished_at`, `file_count`, and `allocated_bytes`: what the scanned folders take up

## doctor
`findings` is a list of `{"level", "subject", "message", "fix"}`. `level` is `ok`, `warn`, `fail` or `unknown`, and `fix` is empty if there is
nothing to do. `status` is `problems` if any level is `fail`, so look for `warn` and `unknown` yourself.

The values of `level` are stable. `subject` and `message` are text for people and can change, with one exception: a finding with the
subject `config` and the level `fail` always means that the config could not be loaded and nothing else was checked.

## report
Rows are the same as in the text: the 10 largest of each section, or all with `--all`.

| Field | Value |
|---|---|
| `index` | `{"path"}` of the index |
| `finished_at`, `ages_until` | The end of the scan, and the time that ages are counted up to |
| `rules` | The rules stored in the index: `stale_days`, `nas_after_days`, `min_unused_bytes` |
| `stale` | Section: projects idle for more than `stale_days` that have build output. `path` is the project, and only the build output in it is counted. Don't remove `path` |
| `active` | `{"total_count", "allocated_bytes"}` of the projects with build output that are not idle |
| `unclear` | Section: build output with unknown activity or owner. `path` is the project if there is one, and only the build output in it is counted. Don't remove `path`. It has rows only with `--all`. `reasons` adds them up by `reason`, a value of `activity_unknown` |
| `caches` | Section: caches of tools |
| `unused` | Section: user data not modified for more than `nas_after_days`. Its other fields are below |
| `review` | Section: folders to review by hand |

A section has:

- `total_count`, `allocated_bytes` and `protected_bytes` (the part that the config protects), of all rows, also those that are cut off
- `rows`, the largest first, and `truncated`: true if there are more rows than these
- `estimate`, only in `stale`, `caches` and `unused`: what removing the counted contents of all rows that are not protected would free, or null if there are none.
  `reclaimable_bytes` can turn out lower, because of clones, snapshots and later changes. `kept_by_links_bytes` stays in use through hard links
  elsewhere. `unsure` lists why the estimate is unsure: `no-link-counts`, `incomplete` (contents are missing from the scan), `not-recorded`
  (the index doesn't say what is missing), `thin-files` (files take up less than their size) or `other`

Each row has `path`, `allocated_bytes`, `protected_by` (`{"path"}` from the config, or null), `message` (the text for people),
`files_only` (it covers only the files directly in the folder) and `incomplete` (contents are missing or the index can't tell, so the size is a minimum). Also:

- in `stale` and `unclear`: `holds`, `last_activity_at` and `idle_days`. `holds` has the names of the rules that found build output, not of folders:
  `target`, `node_modules`, `venv`, `__pycache__`, `next`, `dist` and `build`. If the other two are null, `activity_unknown` says why:
  `no-owner`, `not-recorded`, `incomplete`, `enclosed` (a repository above the scanned folder could own it) or `undated`. With `no-owner`,
  `path` is the build folder, otherwise the project
- in `caches`: `in_use` (don't clear it as a whole) and `command`, with which the tool cleans up the cache that it is set to use. It is null if
  none is known, or if it is withheld because it would clean a cache that the config protects
- in `unused`: `newest_file_at`, `age_days` and the last use of the files over 100 MB: `large_file_count`, `dated_file_count` (those with a date),
  `last_used_at` (the newest of these dates) and `last_use_unknown`. If that is not null, the last use is not known for all of the files

`last_use_unknown` is null or one of:

| Value | Meaning |
|---|---|
| `not-supported` | This system has no such dates |
| `check-failed` | Spotlight could not be asked |
| `not-checked` | The limit on files or time was reached |
| `no-large-file` | There is no file over 100 MB to ask about |
| `no-date` | There is no date for some files |
| `changed` | A large file changed, is gone, is behind a link or can't be read |

`unused` also has these totals. Only rows that are listed get checked for a recent use, so `--all` can change them and the total of the section:

- `with_last_use` and `without_last_use`: rows by whether the last use of all their large files is known. Rows that were not checked count as `without_last_use`.
- `used_recently` and `changed_recently`: left out for a recent use, or because a large file changed since the scan
- `undecided_count`: folders not judged, because contents or file times are missing

Warnings of `report` and `files`: `scan-end-unknown`, `rules-changed` (the config has other rules than the index), `below-home` (the scan started
below the home folder, so user data could belong to a project above it) and `protection-unchecked` (a path that the config protects can't be
checked, so rows are marked by its name only).

## files
| Field | Value |
|---|---|
| `index`, `finished_at`, `ages_until` | As in `report` |
| `days`, `min_unused_bytes` | Files not modified for more than this, and with at least this allocated, are listed. They must be over 100 MB too |
| `files` | A section like those of `report`, without `estimate` |
| `not_modified` | Totals for 90, 180, 365 and `days` days, by modification time only |
| `with_last_use`, `without_last_use`, `used_recently`, `changed_recently` | As in `unused` |
| `with_route`, `without_route` | Rows by whether a single destination has a mirror for their folder |
| `undecided` | Files not judged. `reason` is `undated` (no usable time) or `not-recorded` (the index doesn't say what is missing or when the scan ended) |
| `too_small` | Old files with less than `min_unused_bytes` allocated. Those with under 100 MB allocated are left out |
| `in_packages` | Old files in a repository, in a folder with an extension like a package, or in one with missing contents |
| `in_old_folders` | Folders that `report` judges as a whole, so their files are not listed here |

Each row has `path`, `allocated_bytes`, `protected_by` and `message` as in `report`, and `modified_at`, `age_days`, `last_used_at`, `last_use_unknown` and
`mirror_destinations`. That lists the destinations with a mirror for the folder, also for a protected file. Only a single one is a route.

## diff
| Field | Value |
|---|---|
| `old`, `new` | The two indexes: `path`, `finished_at`, `source` (`walk` or `gdu`), `file_count`, `folder_count` and `roots` |
| `roots` | The overall change of each scanned folder: `path` and sizes. It includes the unknown rows |
| `only_old`, `only_new` | Scanned folders of only one index, a list of `{"path"}`. They are not compared |
| `states` | Totals of the rows that are `added`, `removed`, `changed` and `unknown` |
| `increases`, `decreases`, `no_size`, `unknown` | Rows that grew, that shrank, that were added or removed without a size, and that the scans don't say enough about |

- Sizes are `old_bytes`, `new_bytes` and `change_bytes`. The last one is negative for less, and null for unknown rows, whose difference means nothing.
- The lists have `total_count`, the sizes of all rows, `truncated` and `rows`: the 10 largest changes, or all with `--all`.
- Each row has `path`, the sizes, `state` (`added`, `removed`, `changed` or `unknown`), `files_only` as in `report`, and `incomplete`: contents are missing
  further below, so the size is a minimum. It stays false if the index doesn't say what is missing, and a warning says that.
- `old_problem` and `new_problem` say why that side of an unknown row can't be relied on, or are null: `unreadable`, `protected` (by macOS, not by the config), `vanished`, `excluded`,
  `excluded-files`, `other-filesystem`, `virtual`, `placeholder` (in the cloud), `duplicate` (listed under its other path), `not-recorded`,
  `unmatched` (the name can't be matched for certain) or `conflicting` (a file with hard links changed during the scan).

Warnings: `reversed` (the first index is the newer one), `old-not-recorded` and `new-not-recorded` (the index doesn't say what its scan left out),
`excludes-changed`, `filesystems-changed` (only one scan stayed on one filesystem), `other-drive` (a drive could be mounted in a scanned folder)
and `hard-links` (rows don't add up to the overall change).

## What stays the same
- While `schema` is the same, fields, codes and other fixed values are only added. Ignore those that you don't know.
- `schema` changes if a field is removed or changes its type or meaning.
- The wording of `subject` (apart from `config` above), `message` and `fix`, the order of fields and which warnings and findings there are can change at any time.
- The text output without `--json` is not stable.
