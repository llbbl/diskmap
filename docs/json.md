# JSON output

`diskmap report`, `files`, `dev`, `duplicates`, `diff`, `present`, `history`, `moves`, `audit`, `back`, `doctor`, `plan`, `apply`, `prune` and `timemachine` take `--json`, for use in scripts. It goes before other arguments:

```sh
diskmap history --json | jq '.data.used_bytes'
diskmap report --json | jq -r '.data.caches.rows[].command // empty'
diskmap doctor --json | jq -r '.data.findings[] | select(.level == "fail") | .message'
```

Other commands reject the flag, and `apply`, `back` and `prune` do so if they would copy or delete something. The exit code is the same as without `--json`.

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
| `error` | null, or `{"code", "message"}`. The code is `usage` for a wrong flag or argument, `interrupted` after Ctrl-C, `unclassified` if the index needs `diskmap classify` first, `not-supported` for `timemachine` on Linux, otherwise `failed` |

The codes `note` and `failed`, and `other` in `unsure`, `problem` and `reason`, mean that there is no more specific code. One can replace them later without a new `schema`.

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
- `destination`: the name in the config, if this is a scan of a destination. It is null for any other scan, and if `readable` is false

## doctor
`findings` is a list of `{"level", "subject", "message", "fix"}`. `level` is `ok`, `warn`, `fail` or `unknown`, and `fix` is empty if there is
nothing to do. `status` is `problems` if any level is `fail`, so look for `warn` and `unknown` yourself.

The values of `level` are stable. `subject` and `message` are text for people and can change, with one exception: a finding with the
subject `config` and the level `fail` always means that the config could not be loaded and nothing else was checked.

On a Mac, the finding `Time Machine exclusions` counts the places that diskmap expects to be kept and Time Machine reports as excluded, with a few of them. It is `warn` if there are any, `unknown` if
nothing is excluded but some are not known, some places could not be listed, such as project folders if the current index is not classified, or there was no answer within 5 seconds. Otherwise it is `ok`. So it changes neither `status` nor the exit code. It is not there on Linux, or if the config could not be loaded.
For the paths and codes, use `diskmap timemachine --json`.

`links` says where the symlinks listed in the current index lead now. It is null without `--links`, and if they could not be checked,
such as without an index or with one that has no file types, from an import or an earlier diskmap. With `--links`, a finding then says why.

| Field | Value |
|---|---|
| `index`, `finished_at` | As in `report`: the current index, and the end of its scan |
| `total_count` | All symlinks in the index. Each is in one of the five results below |
| `fine_count` | Something is at the target |
| `changed_count` | Gone since the scan, or no longer a symlink |
| `unreadable_count` | The symlink or its target could not be looked up. After 5 lookups without an answer, this includes all that are left, and a finding says so |
| `target_not_connected` | Section: the target could not be reached, and is on a destination in the config, or in a folder where drives are mounted, that is not connected or gives no answer |
| `broken` | Section: following the symlink ends at nothing, at a file where a folder should be, or in a loop |

Each section has `total_count`, `truncated` and `rows`: the first 10, or all with `--all`. Each row has `link`, the path of the symlink, and `target`, its text, which can be a relative path.
A symlink that reaches such a drive through another one is in `target_not_connected` too, but through two others it is in `broken`.
Broken symlinks are a finding with the level `warn`, so they change neither `status` nor the exit code. They can also be broken only for now.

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

Warnings of `report`, `files` and `dev`: `scan-end-unknown`, `rules-changed` (the config has other rules than the index), `below-home` (the scan started
below the home folder, so user data could belong to a project above it. In `dev`, stores, caches and toolchains outside the scanned folder also show as none) and `protection-unchecked` (a path that the config protects can't be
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

## dev
What developer tools keep on the disk. It says what is there and who owns it, not what could go.

| Field | Value |
|---|---|
| `index`, `finished_at`, `ages_until` | As in `report` |
| `rules` | `stale_days`, as stored in the index |
| `total` | `allocated_bytes` of all sections, `shared_with_stores_bytes` and `unsure` |
| `dependencies` | Section: `node_modules` and `venv` folders, one row for each project, and folders with the environments of several projects |
| `build_output` | Section: the other build output, one row for each project, and the one folder that Xcode uses for all of them |
| `stores` | Section: folders of tools whose files several projects use |
| `caches` | Section: all other caches, and the data of simulators and Docker, which isn't only a cache. Every other folder in `~/Library/Caches` and `~/.cache` is here, also of programs that aren't developer tools |
| `toolchains` | Section: installed toolchains, one row for each version |
| `maybe_unused` | What may be unused, going by file times and project files alone. Its fields are below |

The sections are like those of `report`, without `estimate`. A file with several hard links counts once in the total of a section and once in `total`, but it is in the size of
each row that has it. So the sections can add up to more than `total`. `shared_with_stores_bytes` is the part of `dependencies` that is hard links to files in `stores`.

`unsure` lists why `total` is unsure: `incomplete` or `not-recorded` as in `report`, and `clones-unknown` whenever there are `dependencies`: `pnpm`, `uv` or `bun` can have cloned
files into projects. The index doesn't show clones, so they count in every place.

Each row has `path`, `allocated_bytes`, `protected_by`, `message`, `files_only` and `incomplete` as in `report`, and:

- `holds`: the names of the rules that found it. For the build output of a project they are as in `report`. Otherwise it is the same as `tool`, `other` for a
  folder of another program, or `files` for files next to such folders
- `tool`: null for the build output of a project, and if it isn't known. In `dependencies` it is `poetry-envs` or `virtualenvs`, in `build_output` `xcode-derived`,
  in `stores` `bun`, `cargo`, `go-mod`, `gradle`, `nuget`, `pnpm` or `uv`, in `caches` `go-build`, `npm`, `simulators` or `docker`, and in `toolchains` `go`, `nvm`, `pyenv`, `rbenv`, `rustup` or `uv`
- `owner`: `{"path"}` of the project. `path` is then the same, and only the folders in `holds` are counted. It is null if `owner_unknown` is not, and then `path` is the folder itself.
  Both are null if `tool` is set and in `stores`, `caches` and `toolchains`, because these have no owner
- `owner_unknown`: `no-project-file` (no `go.mod`, `package.json`, `Cargo.toml` or `pyproject.toml` is in any folder above it), `owner-not-seen` (such a file could be in contents that the scan left out, or above the scanned folder) or `no-owner`.
  With `no-owner` a missing project file would say nothing, or there is one that makes no project. It is for `__pycache__`, for folders in a repository, in `~/Library`, `~/Applications` or a hidden folder in the home folder,
  in `/Applications`, `/Library`, `/System`, `/opt`, `/usr`, `/nix` or an `.app`, and for folders below a project file that is directly in the home folder or above it.
- `last_activity_at` and `idle_days` of the owner. `activity_unknown` says why they are null, as in `report`. All three are null without an owner
- `newest_file_at`: only in rows without `owner` and `owner_unknown`, or null if it isn't known. A store full of old files can still be in use, and in a toolchain it is often from the installation or the release
- `inspect`: a command that prints which folder the tool is set to use, or null. That can be another one than `path`, because only the default places are looked for
- only in `toolchains`: `version`, the name of its folder, and `version_count`, how many versions of this `tool` are in the index

In `~/sdk`, only folders with the name of a Go version are toolchains. Build output inside a toolchain is part of its row, and not in `build_output` or `dependencies`.

`maybe_unused` only adds up rows of `dependencies` and `build_output`. It is evidence, not advice, and says nothing about stores, caches and toolchains. It has:

- `stale_projects`: `total_count` is the number of projects that are idle for more than `stale_days`, and `allocated_bytes` what their dependencies and build output take up
- `no_owner`: the folders with `no-project-file`. Those with `owner-not-seen` or `no-owner` are not in it
- `protected`: folders that would be in one of these two, but the config protects them or others of the same project
- `held_only_here_bytes`: the part of `stale_projects` and `no_owner` together that has no hard links elsewhere, with each file counted once. Clones, snapshots and later changes can make it less.
  With `no-link-counts` in `unsure`, as after an import, it is the most that it can be, because hard links outside the scan are not known
- `unsure`: why that amount is unsure, as in the `estimate` of `report`: `no-link-counts`, `incomplete`, `not-recorded`, `thin-files` or `other`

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

## duplicates
How many files have the same size as another one, from the current index alone. No file is read unless you add `--check`, so none of them is known to be a duplicate.

| Field | Value |
|---|---|
| `index`, `finished_at` | As in `report`: the current index, and the end of its scan |
| `compared_by` | `size`, or `contents` with `--check` |
| `message` | What the result is worth, for people |
| `min_size_bytes` | Smaller files are left out. 1 MiB, or the value of `--min-size` |
| `folders` | The named folders, a list of `{"path"}`. Only files below them are compared, all with each other. It is empty for the whole index |
| `candidates` | `file_count`, `size_count` (how many different sizes they have) and `size_bytes` (their length, not what they take up on the disk) |
| `empty_file_count` | Files without contents. They are not in `candidates` |
| `complete`, `not_read`, `read_bytes`, `unmatched`, `groups`, `not_compared`, `space` | null without `--check`, otherwise as below |

- Only regular files count, and a file with several names (hard links) counts once. A file without a recorded time is not in `candidates`.
- What the scan could not read or left out is not in these numbers.
- `status` is `ok` whatever was found. An index without file types, from an import or an earlier diskmap, is an error, and so is a folder that the scan doesn't have.

### With --check
`duplicates --check` also reads the candidates in full, the largest first, and compares their SHA-256. The other names of a candidate (hard links) are opened too, to see that they still lead to it, but not read. It opens no other file. How much there is to read, and on a terminal the progress, goes to standard error.
The files in a group had the same content when they were read just now. That is not a verified copy, nothing is recorded, and nothing here says which file to keep or that any of them can go.

- `complete`: false if `--max-read` ended the reading before the last size. Files that could not be compared don't change it
- `not_read`: null unless `complete` is false. Then it has `file_count`, `size_count` and `size_bytes` of the candidates that were left out, and `largest_bytes`: no file of that size or a smaller one was read
- `read_bytes`: how much was read
- `unmatched`: a section with the files that were read and have the same content as no other one
- `groups`: `total_count`, `file_count` and `extra_bytes` (the length of all copies but one of each group, not what they take up on the disk) of all groups, `truncated` and `rows`
- `not_compared`: an object with three sections
- `space`: `up_to_bytes` is the most that the extra copies take up now: all groups, without the smallest copy of each group. Clones, snapshots and later changes can make that less. `unsure` lists why it is unsure: `clones-unknown` (for some files in the groups it isn't known whether they are clones, so these count in full and the figure can be too high; always so on Linux), `partial` (`complete` is false or `not_compared` has files, so it can be too low) or `thin-files` (files in the groups take up less than their size)

A section has `total_count` and `size_bytes` of all its files, `truncated` and `rows`: the first 10, or all with `--all`. The same goes for the rows of `groups`, for `copies` and for the names of a copy.
The largest files come first, and those of one size are in the order of their paths. Each row of `not_compared` is one name, with `path`, `size_bytes`, `modified_at`, `reason` and `message`. A row of `unmatched` has `size_bytes` and the fields of a copy.

| Section | `reason` | Meaning |
|---|---|---|
| `changed_since_scan` | `changed-since-scan` | It is gone, was replaced, for example by a link, or has another size or time than in the scan. Or it changed while it was read, or is another file now than the names that it was a hard link to |
| `in_cloud` | `in-cloud` | It is not downloaded, and reading it would do that |
| `unreadable` | `unreadable` | It can't be read |

Each group has `size_bytes` (of one copy), `sha256`, `copy_count`, `truncated` and `copies`. Each copy is a file of its own. One that shares all its blocks with another one (a clone on APFS) is in the `clones` of that one instead of having a row. It still counts in `file_count`, `copy_count` and `extra_bytes`, but not in `space`. A copy has:

- `path`: the first of its names, and `modified_at`
- `protected_by`: `{"path"}` from the config, or null. It is only for information
- `allocated_bytes`: what it takes up on the disk now, where each clone has all of the shared blocks
- `link_count`: how many other names of the candidates lead to it now, and `links`: these, each with `path` and `protected_by`
- `clones`: the files that share its blocks, each with `path`, `protected_by` and `links` of its own
- `truncated`: true if some names in `links`, here or in `clones`, are missing. Clones beyond the first files of a group only show in `truncated` of the group

`not_compared` counts names, and a candidate that turned out to be a hard link to another one is only in the `links` of that one, so all numbers together can be more or less than `candidates`.

Warnings: `protection-unchecked` (a path that the config protects can't be checked, so `protected_by` only goes by its name).

## present
What the latest scan of each destination lists of the folders that the config mirrors to it. It comes from two indexes only. It is as old as these two scans,
and no file was read unless you add `--check`. Either way it is not a verified copy. A removal always needs one, as `moves` and `audit` have it.

| Field | Value |
|---|---|
| `index`, `finished_at` | As in `report`: the current index, and the end of its scan |
| `compared_by` | `size-and-time` |
| `message` | What the result is worth, for people |
| `destinations` | The destinations in the config, or the named one |

Each destination has:

- `name`, and `path`: its root in the config
- `index` and `finished_at`: its latest scan that can be read. Both are null if there is none
- `volume_uuid`: the UUID that the destination reported to that scan, or null if it isn't known
- `mirrors`: one for each mirrored folder. It is empty if the config has none, and then nothing was looked up

Each mirror has `original` and `copy`, the two folders as in the config, and:

- `problem`: null, or why nothing was compared: `no-destination-scan`, `destination-scan-unreadable`, `destination-changed`, `mirror-not-scanned`, or with `--check` also `destination-unavailable`. All fields after it are then null
- `present`, `differing`, `only_internal`, `ambiguous` and `unknown`: sections. Every regular file in the mirrored folder that the internal scan lists is in one of them
- `elsewhere`: a section with those files of `only_internal` whose name and size are also listed at another path in `copy`. That is only a hint. These files are already counted in `only_internal`. Empty files are left out
- `not_regular_count`: symlinks and special files in the mirrored folder. They are never compared
- `nested_mirror_count`: folders in the mirrored folder that have a mirror of their own, at any destination. As in `plan`, only the closest mirror counts, so what is in them is not compared here
- `original_incomplete_folder_count`: folders in the mirrored folder, or itself, whose contents the internal scan could not read or left out, wholly or in part. Files in there are in no section
- `copy_incomplete_folder_count`: the same for `copy` in the scan of the destination. It is 1 if the contents of a folder on the way to `copy` are missing, or a link is on the way.
  If that folder is just not listed, it is 0 and the files are `only-internal`

A section has `total_count` and `size_bytes` of all files (the length, as in `moves`), `truncated` and `rows`: the first 10, or all with `--all`. The files directly in a folder come before those in its folders.

Each row has `original`, `size_bytes` and `modified_at` from the internal scan. In `elsewhere` it also has `candidate`, `candidate_modified_at` and `candidate_count`: one of the places, and how many there are.
In the other sections it has `state`, `reason`, and `copy`, `copy_size_bytes` and `copy_modified_at` for what is listed at the destination. `copy` is null if nothing is, or several names are,
and `copy_size_bytes` also if it isn't a regular file.

| State | Meaning |
|---|---|
| `present` | A regular file with the same size is listed at that path, and the times differ by 2 seconds at most |
| `differing` | Something else is listed at that path. `reason` is `size`, `time`, `size-and-time` or `other-kind` (not a regular file) |
| `only-internal` | Nothing is listed at that path |
| `ambiguous` | Several names there, or several of the originals, differ only in case or Unicode form |
| `unknown` | The scans don't say enough. `reason` is `undated` (same size, but a time is not recorded), `behind-link` (a symlink is on the way there) or why the contents of a folder on the way are missing, as in `old_problem` of `diff` |

`reason` is null in the other states. Names match if they differ only in case or Unicode form, and by their exact bytes if they are not valid UTF-8.

Warnings: `no-destination-scan`, `destination-scan-unreadable` (an index can't be read that could be a newer scan of the destination, or the only one), `destination-scan-older` (it ended before the internal scan),
`destination-changed` (the scan has another UUID than `volume_uuid` in the config, or without that, another root, or with the same UUID a root inside or above the configured one), `destination-incomplete` (`copy_incomplete_folder_count` isn't 0),
`internal-incomplete` (`original_incomplete_folder_count` isn't 0) and `mirror-not-scanned` (the internal scan doesn't cover the mirrored folder).

`status` is `ok` whatever was found, also if nothing could be compared. Nothing was missing from the listing only if all of this is so:

- `mirrors` is not empty, and every `problem` is null
- `total_count` is 0 in `only_internal`, `differing`, `ambiguous` and `unknown`
- `original_incomplete_folder_count` and `copy_incomplete_folder_count` are 0

Files in a folder with a mirror of its own are only in that mirror, which can be of another destination. An index without file types, from an import or an earlier diskmap, is an error.

### With --check
`present --check` also reads the files of `differing` whose `reason` is `time`, at both places, and compares their SHA-256. It reads no others. In particular, the files of `present` are not read.
Each destination must pass the same checks as for `scan --destination`, from start to end. If one doesn't, for example because it isn't connected, the others are still compared.
The warning `destination-unavailable` says why, and its mirrors have that `problem`. If only one destination has mirrors to compare, the result is an error instead.
`message` is longer then. How much there is to read, and on a terminal the progress, goes to standard error.

`checked` is null without `--check` and for a mirror with a `problem`. Otherwise it is an object.
`compared_by` is `contents` in there, and every file with the `reason` `time` is in one of its four sections:

| Section | `outcome` | Meaning |
|---|---|---|
| `same_content` | `same-content` | Both files were read in full just now and have the same content, only with another time. That is only true of this moment. It is not a verified copy, and nothing is recorded |
| `other_content` | `other-content` | Both were read in full, and the content differs too |
| `changed_since_scan` | `changed-since-scan` | One of the files is gone, was replaced, for example by a link, or has another size or time than in its scan, so neither was read. Or one changed while it was read |
| `unreadable` | `unreadable` | One of the files can't be read, or is in the cloud, where reading would download it |

Each row has `original`, `size_bytes` and `modified_at` as above, `copy`: the path that was looked at, `copy_modified_at` from the scan of the destination, `outcome`, `side` and `message`.
`side` is `original` or `copy`, the file with the problem that `message` describes. The original is looked at first, so the copy can have a problem too. In `same_content` and `other_content`, `side` is null and `message` is empty.

`status` is `ok` here too, whatever was found.

## moves
`moves` is a list of the copies made from plans, the newest first. Moves of `rust-targets` are not in it. Each has:

- `id`, for `diskmap audit` and `diskmap back`, and `started_at`: when the copy began
- `returning_at`: when a copy back to the original place began, and `returned_at`: when it was finished. They are null if that never happened.
  If only `returning_at` is set, the copy back is still running or was interrupted, and `state` is still what it was before
- `original` and `copy`: a `{"path"}` each, of the folder that was copied and of its copy
- `files_only`: only the files directly in the folder were copied, not the folders in it
- `size_bytes`: the length of its files and links, not what they take up on the disk. A file with several names (hard links) in the folder counts once for each name,
  so this can be more than the `length_bytes` of the same folder in `plan`
- `adopted`: true if the copy was there before, and diskmap only read and compared both sides and recorded it. Nothing was copied then
- `state`: how far the move got, as it was recorded then

| State | Meaning |
|---|---|
| `copying` | The copy began. It is still running or was interrupted. If `adopted`, only the recording was, and nothing was written there |
| `verified` | The copy was checked when it was made or adopted, and no removal of the originals was begun |
| `failed` | The copy was given up. If `adopted`, only the record was, and what is there stayed as it was |
| `removing` | A removal of the originals began. It is still running or was interrupted, so some can be gone |
| `done` | The removal of the originals finished |
| `returned` | The archived copy was copied back to the original place, and it stayed in the archive too |

No state says that the copy is still there or intact. This command doesn't look at the files, so use `audit` before you rely on a copy.

The warning `record-problem` means that the two files with the record of moves are not both readable and the same. Then the list can lack
moves or be behind. This also happens while a move is running.

## audit
| Field | Value |
|---|---|
| `compared_by` | `size-and-time`, or `contents` with `--full`. Without `--full` no contents were read, so a match doesn't mean that they are intact |
| `unavailable_drives` | Destinations whose drive isn't connected or was replaced by another one, or the system can't tell which drive is there |
| `moves` | The audited moves, the newest first. One on an unavailable drive is only listed if there is something to report about it |

`status` is `problems` if a finding has the level `fail`, if a drive left during the audit, or if there is a `record-problem` as in `moves`.
The exit code is then 1, as for an error, so use `status` to tell them apart.
`status` is still `ok` if a drive was unavailable from the start, even if it has the only copy after a finished removal.

To conclude that your copies are fine, check all of this:

- `status` is `ok` and `unavailable_drives` is empty
- each move that you expect is in `moves`, and its `match_count` is not null. Without any record of moves, for example with another
  `data_dir`, the result is `ok` with empty lists
- `compared_by` is `contents`, if you want to know that the contents are intact

Extended attributes are never compared.

Warnings: `record-problem` as in `moves`, and `drive-unavailable`, one for each of `unavailable_drives`.

Each unavailable drive has:

- `path`, and `message`: why it can't be used
- `left_during_audit`: false if it was unavailable from the start
- `move_count` and `file_count`: the finished copies that were not, or not fully, compared, and their files
- `maybe_only_copy_count`: moves with originals that are gone or changed, so the only copy may be on this drive

Each move has `id`, `state`, `original`, `copy`, `files_only`, `size_bytes` and `adopted` as in `moves`, and:

- `drive_available`: if false, nothing is known about the copy, nor whether there are leftovers of it. If the drive left during the audit,
  what was found there before was dropped
- `match_count`: regular files that match the record by `compared_by`. Findings also count folders and links, so the numbers don't have to
  add up. It is null if there is no result of a comparison, because the drive is unavailable, the state is `copying` or `failed`, or there is
  a finding `record-unusable`
- `findings`: empty if there is nothing to report. Without an available drive, that says nothing about the copy

Each finding has `kind`, `level` (`fail` for a problem, otherwise `warn`), `message`, `total_count`, `truncated` and `rows`: the first 10 paths, each with
`path`, `message` (a reason, or empty) and `change`. `total_count` is 0 if the finding is about the move as a whole. If `rows` has fewer paths, `truncated` is true.

| Kind | Meaning |
|---|---|
| `copy-interrupted` | The copy, or the recording of an `adopted` one, is still running or was interrupted. A row is the folder with its leftovers. Missing files can still be in there, so keep it |
| `copy-back-interrupted` | A copy back to the original place is still running or was interrupted. A row is its staging folder, if that is there. Keep that folder, what is at the original place and the archived copy. If the state is `returned`, the copy back was finished, only the staging folder is left, and the level is `warn` |
| `removal-interrupted` | The removal of the originals is still running or was interrupted. Keep both places |
| `original-still-there` | Originals that were recorded as removed. It has no rows |
| `original-not-found` | Originals that are not at their place, of the `original_count` that the move had. It has no rows. They can be gone, behind a link or on a drive that isn't connected. The level is `fail` if the state is `verified` and the drive with the copy is unavailable |
| `record-unusable` | The record of this move can't be read or was changed, so nothing was compared |
| `drive-not-identified` | Files are missing, but the drive has no UUID and can be another one, so they may not be lost |
| `neither-intact` | Neither the original nor the copy is as recorded. Without `--full`, a copy that only has another time is listed too, so that doesn't mean it is lost |
| `missing` | Not at the destination |
| `changed` | Changed at the destination. `change` is `contents` (same size, other contents, only with `--full`) or `size-time-or-kind` (one of these is different, or its folder was replaced. The contents can be different too) |
| `time-changed` | The contents or link target match, and only the time is different |
| `other-link-target` | A link at the destination that points elsewhere |
| `unreadable` | Can't be read at the destination |
| `original-changed` | The original was changed or replaced since it was copied |
| `original-unreadable` | The original can't be looked at, so it may or may not be there |

If the state is `returned`, what is wrong with the archived copy only has the level `warn`, except `record-unusable`, and nothing is said about the originals,
because other files are in their place then.

`original_count` is null in the other kinds, and `change` is null in their rows. A path can be in more than one finding.
A `.DS_Store` file that is missing, or has another size, time or contents, is not reported, because Finder changes these as it likes.

## back
`diskmap back --json <move ID>` only checks whether the copy of one move could go back to its original place. It can't be combined with `--approve`, and
**there is no code here**: only the text command prints the one that approves copying back.
The copy is compared like in an `audit` without `--full`, so an `ok` doesn't mean that its contents are intact.

`status` is `ok` if nothing is in the way. It is `problems` if there are `refusals`, and the exit code is then 1. For an ID that isn't in the record it is `error`.

`data` has `id`, `state`, `original`, `copy`, `files_only`, `size_bytes` and `adopted` as in `moves`, and:

- `next`: what an approved run would do, or null if there are `refusals`. `copy`: all of it, after it removes what an interrupted run left in its staging folder.
  `finish`: an interrupted run put files in place already, so only the rest is left. `clean-up`: everything is back, and only the staging folder is left.
  With the last two, the archive wasn't looked at
- `file_count`: the regular files of the move
- `refusals`: everything that is in the way, a list of `{"code", "message"}`
- `mount_point`: where the volume of the original place is mounted, and `free_bytes`: what is free there. Both are null if that wasn't looked up,
  and `mount_point` also if it is unknown
- `not_kept`: what the archive couldn't keep and wouldn't come back, such as names of extended attributes, `ACL` or `flags 0x2`. What the
  record has itself, such as permissions, isn't in it

| Code | Meaning |
|---|---|
| `not-copied` | The state is `copying` or `failed`, so there is no finished copy. Nothing else was checked then |
| `already-copied-back` | The state is `returned`, and nothing is left to do. Nothing else was checked then |
| `copy-back-interrupted` | An earlier copy back left a staging folder that can't be read now, or that has something in it that a run can't remove. Don't delete that folder, because files that aren't in place yet can be in it. An interrupted one that a run can go on with isn't refused, see `next` |
| `record-unusable` | The list of files of this move can't be read or was changed, the two files with the record contradict each other about any move, or one of them can't be used, such as one that is damaged, from a newer diskmap or being written right now. A missing file is only a warning |
| `drive-unavailable` | The drive with the copy isn't connected or was replaced by another one, or the system can't tell which drive is there |
| `copy-missing` | None of the recorded files is at the place of the copy, or nothing but a `.DS_Store` would be left to copy |
| `copy-differs` | Something in the copy is missing, changed or unreadable, also if only a time is different. `diskmap audit` lists it |
| `parent-missing` | The folder that the originals were in isn't there, or a link or a file is in its place. It can be on a drive that isn't connected, so diskmap never makes it |
| `top-of-volume` | With `files_only`, the original folder is the top folder of a volume. The copy would first be made next to it, which is on another volume |
| `original-place-taken` | Something is at the original place, also if its name differs only in case or Unicode form. With `files_only`, a `.DS_Store` doesn't count |
| `original-place-read-only` | You can't write to the folder that the originals were in, or with `files_only` to the one that holds it |
| `original-place-unchecked` | The original place can't be looked at, or it is in the cloud, and looking into it would download it. If it is in the cloud, nothing else was checked |
| `not-enough-room` | It surely doesn't fit. Without this code, there can still be too little room, because files can take more than their length |
| `protected` | The config protects the original place or the folder that the copy would first be made in, or that can't be checked |
| `inside-each-other` | The archived copy is somewhere below the folder that the copy would first be made in, or that folder is inside the archived copy |
| `original-place-unsupported` | The volume of the original place says that it can't rename without the risk of replacing something, or that it has no hard links, and the move has some. On a share, the first is only in the way of single files, and a run also tests both |
| `memory-limit` | The move has too many files for the [memory limit](getting-started.md#memory-limit) in the config. A copy back that has begun isn't refused for that |

Warnings don't change `status`:

| Code | Meaning |
|---|---|
| `original-volume-differs` | The folder that the originals were in is on a volume with another device number than when they were copied. An empty folder can be left in place of a drive that isn't connected, and a copy back would go to the wrong disk. The number can also change after a restart, and the two can't be told apart. So a script should stop here and let a person look |
| `finder-file-stays` | With `files_only`, a `.DS_Store` is there already, so the archived one would not be copied back |
| `record-problem` | As in `moves` |

## plan
Without `--save`, nothing is written. With it, the plan file is the same as without `--json`. This output is not a plan file, and `apply` refuses it.

| Field | Value |
|---|---|
| `index`, `finished_at`, `ages_until` | As in `report` |
| `needed_bytes`, `reclaimable_bytes` | The sums over all destinations |
| `destinations` | The destinations that folders would go to |
| `already_there` | Old folders that are already at their target, not verified. A run of a saved plan reads and records them, and doesn't copy them: `total_count`, `compared_by` (`size-and-time`: the contents were not compared), `message` and `rows`, always all. Those with a verified copy there in the record of moves are left out unless it was copied back, and so are folders that would be `kept-beside` although such a copy of them is still there. `message` counts both and names the latter. While a copy back of a folder isn't finished and its staging folder is there, that folder is left out of the whole plan, and `message` names it with the ID for `diskmap back` |
| `not_planned` | Old folders that a person has to decide on: `total_count`, `truncated` and `rows`, the first 10, or all with `--all` |
| `undecided_count` | As in `report`: folders not judged. They are in none of these lists |
| `saved_plan` | `{"path"}` of the plan file with `--save`, otherwise null |

Each destination has `name`, `path`, `message` and:

- `problem`: null, or why the plan can't be saved: `not-connected`, `check-failed`, `not-mounted` (only a plain folder is there), `uuids-not-supported` (this system can't tell which drive it is),
  `no-uuid` (it can't be compared with `volume_uuid`), `other-volume`, `no-size` (it doesn't report its space), `not-enough-room` or `other`.
  Apart from `not-enough-room`, it was then not checked whether something is already at a target
- `free_bytes`, or null if it isn't known because of `problem`
- `needed_bytes`: the room to plan for, which can be more than the folders take up now. 1 GiB must stay free too, and destinations of the same total size are counted together
- `reclaimable_bytes`: about what removing the originals later would free. It can turn out lower, as in `report`. A copy alone frees nothing
- `entries`: the folders that would go there

Each entry has `kind` (always `copy`), `original` and `copy` (where it would go), `files_only`, `message`, `newest_file_at` and `age_days` as in the other commands, and:

- `file_count`, and `allocated_bytes`: what the files take up on the disk
- `length_bytes`: the length of its files and links. A file with several names (hard links) counts once, unlike in the `size_bytes` of `moves` and `apply`, so the two differ for such a folder
- `warnings`: a list of `{"code", "message"}`. The codes are `hard-linked-files` (files are hard links to each other, which not every drive can store), `links-left-out`
  (links and special files directly in the folder would not be copied)
  and `kept-beside` (something that isn't known to be the same has the name of the folder at the destination, and the config says `keep-both`. So `copy` is beside it, such as `Photos (diskmap 2024-05-31)`, with the UTC date of the newest file. Only whole folders are kept beside, so never an entry with `files_only`)

Each row of `already_there` has `kind` (always `adopt`), `original` and `target` (where it is), `destination` (the name in the config), `files_only`, `length_bytes`, `allocated_bytes`, `file_count`, `age_days` and `warnings` as in an entry.
Each file in it is there with the same size and a time at most 2 seconds off. Each folder is there too, and each link with the same target. If `files_only` is true, that is only so for the files directly in the folder,
and `links-left-out` says if links or special files there were not compared. All this is no proof of a copy, so never remove an original because of it. A run compares the contents, and refuses more: a folder or link with another time, for example.

Each row of `not_planned` has `path`, `files_only`, `allocated_bytes` and `age_days` from the index, `message`, `last_use_unknown` as in `report`, and `reason`:

| Reason | Meaning |
|---|---|
| `last-use-unknown` | `last_use_unknown` says why. On Linux, this is so for every folder |
| `no-mirror` | No mirror in the config covers it |
| `several-mirrors` | The config mirrors it to more than one place |
| `same-volume` | It is already on the volume of its destination |
| `target-taken` | Something is already at its target. With `keep-both` in the config, this is still so for loose files directly in a mirrored folder (`files_only`) |
| `excluded` | It is, is in or holds something that `scan.exclude` has |
| `protected` | The same for something that the config protects, or its target is there |
| `other` | Anything else, such as a change since the scan. Only `message` says what |

`at_target` in such a row is null, or what is at the target if its reason is `target-taken`. It is also null for that reason if a comparison would not be clear, such as with a link in place of a folder. It has:

- `compared_by`: `size-and-time`, because the contents were not compared
- `file_count`: the files in the original folder, which is the sum of the next three
- `there_count`: those that are there with the same size and time
- `differing_count`: those with another size or time there, or with something else in their place
- `new_count`: those that are not there
- `differing_link_count`: links that point elsewhere there, or have something else in their place
- `missing_link_or_folder_count`: links and folders that are not there
- `only_there_count`: items at the target that the original folder doesn't have. Always 0 if `files_only` is true

Warnings: `scan-end-unknown` and `rules-changed` as in `report`, and one for each `problem`: `not-enough-room`, or `drive-unavailable` for all others.

`status` is `ok` for every plan that could be made. Don't conclude from it that the plan can be saved. A plan without entries and `already_there`, with a `problem` or with `rules-changed` can't be,
but there are other reasons too, such as an index without a scan ID. Only `--save` tells for sure.
An empty plan doesn't mean that there is nothing old. See `already_there`, `not_planned` and `undecided_count`.
If saving fails, `data` is null, also for the plan itself.

## apply
`diskmap apply --json <plan>` only checks a saved plan. The flag can also be after the plan. With `--approve` or `--remove` it is refused before anything is read, with the code `usage`.

| Field | Value |
|---|---|
| `outcome` | What the check found, see below |
| `refusals` | Why the plan no longer holds, a list of `{"message"}`. The last one can be advice |
| `plan` | What is left to copy or record, with the fields of `plan` up to `already_there`. It is null unless `outcome` is `holds` |
| `interrupted` | Copies from this plan that were interrupted. A run finishes them or cleans up. They can be in `plan` too |
| `removable` | What was copied or adopted from this plan, by `state`. A move whose copy back to the original place began is never in it |

| Outcome | Meaning |
|---|---|
| `holds` | What is left to copy or record is still as in the plan |
| `only-interrupted` | Nothing is left to copy or record, apart from what was `interrupted` |
| `copied-before` | Everything was copied or recorded before, also if it was copied back since. That doesn't mean that the copies are intact, so use `audit` |
| `no-longer-holds` | Something changed, a destination can't be used, or a folder has too many files for the memory limit. `status` is `problems` and the exit code is 1 |

`interrupted` and `removable` have the fields `id`, `state`, `original`, `copy`, `files_only`, `size_bytes` and `adopted` as in `moves`. `removable` also has `drive_available` and `message`: why a removal would leave the originals as they are, or empty.
That is because the drive is missing, or the move has too many files for the [memory limit](getting-started.md#memory-limit). `drive_available` is null if the `state` is `done`, because the drive wasn't looked up.

**There is no code here.** Only the text command prints the codes that approve copying and removing, for a person who has read its list. A script can see that something awaits approval:
copying if `outcome` is `holds` or `only-interrupted`, and deleting the originals of the `removable` rows whose `state` isn't `done`, also if the plan no longer holds.
If only the memory limit refuses the plan, the text command also prints a code that finishes what is in `interrupted`, or clears away what a finished copy left.
A removal compares each original with its copy first, but this check doesn't. So being in `removable` doesn't mean that the copy is intact.

`status` is `error` if the check could not finish, for example on Linux, which has no last-use dates. It is also `error` if the check ran and refused because an earlier copy
is incomplete, gone or can't be read. Then `error.message` says so, and `diskmap audit` has the details. `data` is null, although there can still be originals that await approval.

Warnings, also after an error: `record-problem` as in `moves`, `staged-copy` (an unfinished copy stays in its staging folder. Keep it until you know that the originals are intact), `copy-incomplete`
(a removal was interrupted, and the copy isn't all there or can't be compared. Keep both places) and `scan-end-unknown`.

## prune
`diskmap prune --json` only previews. With `--remove` it is refused before anything is read, with the code `usage`.

| Field | Value |
|---|---|
| `used_bytes`, `used_complete`, `budget_bytes` | As in `history` |
| `leftover_bytes` | The part of `used_bytes` from unfinished scans. `prune` leaves it alone |
| `over_budget_bytes` | How much is over the budget now, or null without a budget. A minimum if `used_complete` is false |
| `still_over_bytes` | How much would still be over it after the deletion, or null without a budget. A minimum if `used_complete` is false |
| `would_delete_bytes`, `would_delete` | The indexes that would be deleted, the oldest first |

Each index has `path`, `finished_at`, `index_bytes` and `saved_plans`: a list of `{"path"}` of plans that read it, and could not copy anything more without it.

A `would_delete` that isn't empty awaits approval. As in `apply`, only the text command prints the code for that, for a person who has read the list.

An empty `would_delete` doesn't mean that the history is within the budget. For that, `over_budget_bytes` must be 0 and `used_complete` true.

Warnings: `over-budget` (even without the leftovers, it would still be over the budget, because no other scan may go), `scan-leftovers`, `plans-unchecked` (the saved plans can't be listed, so an empty
`saved_plans` means nothing) and `note` if `used_complete` is false. Without a budget there are no warnings, so check `used_complete`.

## timemachine
Whether Time Machine excludes paths now. `included` only means that it does not report the path as excluded right now. It can say that of a path that it never copies,
such as a system folder. It doesn't mean that a backup exists, ran or can be restored, and diskmap can't tell whether Time Machine is turned on.

| Field | Value |
|---|---|
| `mode` | `paths` for the paths you named, `known` without any: the places that diskmap expects to be kept, and the `rust_targets` folders, or `suggest` with `--suggest` |
| `message` | What the result is worth, for people |
| `counts` | How many of `paths` are `included`, `excluded` and `unknown` |
| `paths` | One for each path, in the order you named them. In `known`, places that lead to the same path are one. In `suggest`, the folders that the scan and the config don't rule out. Some that are `unknown` were never asked about, such as one that is gone |
| `projects` | In `known`, how many project folders the current index has: `total_count`, and `truncated` if `paths` has only the 500 largest. Null in the other modes, or without a classified current index |
| `suggestions` | In `suggest`, the folders that you could review for exclusion, described below. Null in the other modes |

Each path has:

- `path`: made absolute, if you named a relative one
- `resolved`: `{"path"}` of where it leads, which is the place that is asked about. It differs from `path` if a symlink is on the way, and can differ in letter case only. It is null if it isn't known
- `status`: `included`, `excluded` or `unknown`
- `reason`: null, or why the status is `unknown`. `detail` says it in words, and is empty otherwise
- `expected`: in `known`, whether diskmap expects the path to be kept. It is false for a `rust_targets` folder, because its contents can be built again. Null in the other modes
- `why`: in `known`, a list with all codes that apply, from the second table below. It can be empty if `expected` is false. Null in the other modes

| Reason | Meaning |
|---|---|
| `missing` | Nothing is there |
| `not-connected` | The drive or share it is on, or leads to, is not connected or is another one |
| `no-answer` | The path, its drive or Time Machine gave no answer in time, or the drive doesn't say what is needed to recognize it |
| `unreadable` | The path or its drive can't be looked at |
| `tool-failed` | Time Machine could not be asked, or its answer can't be read |
| `unmatched` | There is no clear answer for exactly this path, such as for a file with several names (hard links) or one that was replaced during the check |

| Why | The path is |
|---|---|
| `config` | The config file |
| `protected` | One of `paths` under `[protect]` in the config |
| `mirror-source` | A folder with a mirror |
| `archive` | Where a mirrored folder is archived |
| `move-record` | One of the files `moves.db` and `moves.jsonl`, in `data_dir` and next to the config file. If only one of the two copies is missing, it is listed too |
| `plans` | The folder with saved plans |
| `pinned-scan` | A pinned scan |
| `current-index` | The current index |
| `moved-copy` | The copy of a finished move, also if it was copied back |
| `project` | A project folder in the current index. One that is only this and was deleted or moved since the scan is left out |

This is only about these paths. Something inside an `included` folder can still be excluded.
The copy of a finished move is looked for at its recorded path, so another drive that is mounted there now is asked about instead, unless `volume_uuid` in the config tells them apart.

`status` of the envelope is `ok` and the exit code 0 whatever was found, so look at `counts` in `paths`. In `known`, check the warnings instead, because `counts.excluded` also has `rust_targets` folders, which are not expected to be kept. The warning `record-problem` is as in `moves`, or means that the record can't be read at all.
Then copies of finished moves can be missing from `known`.
More warnings in `known`: `important-excluded` if an expected path is `excluded`, `status-unknown` if one is `unknown`, and `note` if scans or project folders are not covered, such as because the current index is not classified. Without a current index there is no warning, and `projects` is null.
diskmap can't tell which rule excludes a path. Each excluded one and the folders above it are worth reviewing in the Time Machine settings.

`suggestions` has:

| Field | Value |
|---|---|
| `index`, `finished_at` | The current index, and when its scan ended. `index` is null if there is none |
| `min_size_bytes` | Smaller folders are left out and not counted anywhere. 1 GiB, or the value of `--min-size` |
| `total_count`, `allocated_bytes` | All suggested folders, and their size at the scan. It is not what a backup would shrink by |
| `rows` | The 10 largest, or all with `--all`. `truncated` says whether some are missing |
| `already_excluded` | `total_count` and `allocated_bytes` of the folders that Time Machine reports as excluded |
| `not_checked` | `total_count` and `rows` of the folders without an answer, each with `path` and `reason`, from the first table above |
| `withheld` | `total_count` and `rows` of the folders that are not suggested, each with `path` and `reason`, from the table below |

Each suggestion has:

- `path`: the folder
- `rule`: `target` with a `CACHEDIR.TAG` in it, `venv` with a `pyvenv.cfg` in it, or `node_modules` with a `package.json` beside it. The scan recognized it, and the file was there just now
- `project`: `{"path"}` of the project that it belongs to
- `allocated_bytes`: what it took up at the scan

| Withheld | Why the folder is not suggested |
|---|---|
| `protected` | It is, is in or holds one of `paths` under `[protect]` in the config |
| `kept` | It is, is in or holds a place that diskmap expects to be kept, or `data_dir`. Or it is or holds a project folder, a scanned folder, the `root` of a destination, the home folder or a whole volume. If the record of moves, the scans or a protected or kept place could not be checked, all folders have this code, and a warning says why |
| `no-project` | No project is known to own it |
| `incomplete` | Some of its contents are missing from the scan, or the index can't tell |
| `holds-repository` | A Git repository was inside at the scan |
| `changed` | On the disk now, the path leads elsewhere through a symlink, is not a folder, lacks the file named under `rule`, has a `.git` directly inside or can't be looked at |

Other build folders, such as `dist`, `build`, `.next` and `__pycache__`, are never suggested or counted, and neither are tool caches and `rust_targets` folders. The scan can be old, and diskmap changes no Time Machine setting.
Warnings in `suggest`: `record-problem` as above, `protection-unchecked` if a protected path can't be checked, and `note` if build output or something else is not covered, such as without a classified current index.

On Linux the command is refused with the code `not-supported`.

## What stays the same
- While `schema` is the same, fields, codes and other fixed values are only added. Ignore those that you don't know.
- `schema` changes if a field is removed or changes its type or meaning.
- The wording of `subject` (apart from `config` above), `message` and `fix`, the order of fields and which warnings and findings there are can change at any time.
- The text output without `--json` is not stable.
