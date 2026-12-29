# JSON output

`diskmap history` and `diskmap doctor` take `--json`, for use in scripts:

```sh
diskmap history --json | jq '.data.used_bytes'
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
| `warnings` | A list of `{"code", "message"}`. The code is `note` |
| `error` | null, or `{"code", "message"}`. The code is `usage` for a wrong flag or argument, otherwise `failed` |

The codes `note` and `failed` mean that there is no more specific code. One can replace them later without a new `schema`.

- Names that end in `_bytes` are whole numbers of bytes. Times are in UTC, like `2026-03-01T09:14:00Z`. An unknown value is null,
  and so is a time that can't be written, with a year outside 0 to 9999.
- Paths are complete. If one is not valid UTF-8, `path` has replacement characters and `path_base64` next to it has the exact bytes.
  Scanned folders are the exception: an index doesn't keep their exact bytes.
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

## What stays the same
- While `schema` is the same, fields, codes and other fixed values are only added. Ignore those that you don't know.
- `schema` changes if a field is removed or changes its type or meaning.
- The wording of `subject` (apart from `config` above), `message` and `fix`, the order of fields and which warnings and findings there are can change at any time.
- The text output without `--json` is not stable.
