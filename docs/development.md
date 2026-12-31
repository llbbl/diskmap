# Working on diskmap

You need the Go version in `go.mod`. The shortcuts below also need [just](https://just.systems) 1.46 or later, and linting needs
[golangci-lint](https://golangci-lint.run) in the version that `.github/workflows/ci.yml` names. Nothing is installed for you.

Run `just` to see all commands, `just test` while you work, and `just check` before you open a pull request.

| Command | Without just |
|---|---|
| `just build` | `go build -o bin/diskmap ./cmd/diskmap` |
| `just test` | `go test -count=1 -timeout 5m ./...` |
| `just test-race` | `go test -race -count=1 -timeout 5m ./...` |
| `just test-short` | `go test -short -count=1 -timeout 5m ./...` |
| `just test-apply run` | `go test -count=1 -timeout 5m -run '^TestRun_' ./internal/apply` |
| `just vet` | `go vet ./...` |
| `just lint` | `golangci-lint run ./...` |
| `just fmt` | `gofmt -w` on the files that git knows |
| `just format-check` | `gofmt -l` on the same files |
| `just tidy-check` | `go mod tidy -diff` |
| `just package 1.2.3` | `scripts/package.sh 1.2.3` |
| `just package-check` | see [Packages](#packages) |

- `just vet` and all `just test` commands pass on what you add: `just test -run TestReports ./internal/tui`.
- `just check` stops at the first step that fails and changes no source files. It doesn't include `tidy-check`.
- CI runs the race tests on each push to `main`, not on pull requests. To run them for a branch first:
  `gh workflow run CI --ref <branch>`, or `just test-race` locally.
- The race detector needs cgo and a C compiler. On macOS, `xcode-select --install` has one.
- The tests use made-up files in temporary folders. They never read your config.
- `.github/scripts/e2e-linux.sh <binary>` runs a built diskmap on such files. It only works on Linux, and CI runs it there.
- `.github/scripts/next-version.sh 0.Y.Z` reads commit messages and prints the next version, or nothing if no release is due.
  With `--check` it only checks the messages, as described in [Commits](#commits).

## Commits

The title of a pull request and the first line of each of its commits must be `type: text` or `type(scope): text`. The PR title
workflow checks them with `next-version.sh --check`. From the commits, the script works out the next version:

| Type | Next version |
|---|---|
| `feat` | the next minor version |
| `fix`, `perf`, `refactor`, `revert` | the next patch version |
| `chore`, `docs`, `test`, `style`, `ci`, `build` | no release |

- The highest one counts. Merge commits may keep the message that git gives them. `git revert` writes no type, so add one.
- A marker for a breaking change is refused, in the title and on any line of a commit message: an exclamation mark before the
  colon, or the breaking-change footer. The script never works out a major version.

## Tests of internal/apply

They are the slowest, so run the area that you change while you work. Add `-race` to look for data races too, or `-short` for a
sample of the longest tables. CI always runs all of them.

| Change | Run |
|---|---|
| What is checked before an entry is copied, in `apply.go` | `just test-apply check` |
| Copying, recording and publishing, in `apply.go` | `just test-apply run` |
| Earlier copies and what an interrupted run left, in `earlier.go` | `just test-apply earlier` |
| Recording what is already there, in `adopt.go` | `go test -run Adopt ./internal/transfer ./internal/apply` |
| Removing originals, in `remove.go` | `just test-apply remove`, and the [recovery tests](#recovery-tests) |
| `internal/transfer`, `internal/moves` or `internal/plan` | the tests of that package, then `just test-short ./internal/apply` |
| Anything, before a pull request | `just check` |

## Packages

`diskmap version` prints the version without a leading `v`, and needs no config. A normal build prints `dev`.

`just package 1.2.3` builds diskmap with that version for macOS and Linux, on amd64 and arm64, and writes an archive for each and
`checksums.txt` to `dist/`. Each archive holds `diskmap` and `config.example.toml`, which on Linux is `config.linux.example.toml`
under that name. Nothing is tagged, uploaded or published.

- It replaces nothing, so `dist/` holds one version at a time. Delete the earlier archives and `checksums.txt` first.
- It works offline, so run `go mod download` once before. The same source, Go version and tools give the same bytes.
- `just package-check` does this for a made-up version in a temporary folder and checks the result. `just check` and CI skip it.
  On an Apple Silicon desktop it took 11 seconds. A first `just package`, with little in the build cache, took 37.
- CI doesn't run the part for the `tar` of Linux, but a [dry run](#releases) of the Release workflow does. Do one before the
  first release.

## Releases

The Release workflow on GitHub builds the [packages](#packages) and publishes them as a GitHub release, with a tag like `v0.2.0`.

- It runs each time CI passes on `main`, and publishes only if a commit since the latest release asks for a new version, as
  described in [Commits](#commits). It releases the tip of `main` and nothing else.
- The first release, 0.1.0, never happens by itself. The owner starts the workflow on `main` with `publish` ticked. Before that,
  the runs after CI stop without building anything.
- For a dry run, start the workflow on `main` without ticking `publish`. If a new version is due, or there is no release yet, it
  builds and checks the archives and publishes nothing. They stay on the page of the run for a day.
- It never releases a major version. It takes no version as input, accepts only tags that start with `v0.`, and fails if a commit
  since the latest release has a marker for a breaking change.
- Publishing also fails if there is no `LICENSE` file. Any run fails if the tag exists already.
- If publishing fails halfway, only a draft is left. Within a day, and while `main` has not moved, rerun the failed job, which
  deletes the draft and starts again. Later, rerun all jobs. If `main` has moved, the next run releases, and the draft can be deleted by hand.
- A commit on `main` with a marker for a breaking change stops every later release. The way out is a release made by hand with
  the next `v0` version.

## Benchmarks

The history benchmarks in `internal/diff/bench_test.go` are a tool to run by hand. Only `-bench` runs them, so `just check` and
CI never do. Run them when you change how an index is written or how two are compared, both before and after the change, on the
same machine.

```sh
go test -run '^$' -bench History -benchtime=1x -timeout 15m ./internal/diff
```

They make a tree of 168,000 folders, seven deep, with six files in each and some hard links. A second scan of it has lost about
1% of the folders, gained about 1% and seen a file grow in 2%. Nothing is read from your disk.

- `BenchmarkHistoryWrite` writes one index. `files` is how many it holds, `index-MB` its size and `index-B/file` that size for
  each file.
- `BenchmarkHistoryDiff` writes both scans and then times only opening the comparison of the two. `rows` is how many rows it has
  and `peak-MB` the most memory that the Go runtime held, without the program itself and the memory of SQLite. It fails if fewer
  than 840 rows are added, removed or changed, because then it no longer measures a real difference.
- `ns/op` is the time of one write or one comparison, in nanoseconds. MB is a million bytes.
- `-benchtime=1x` gives a single sample, which other work on the machine can move. Add `-count=5` to see how far the numbers
  spread before you read a difference as real.

One run on one machine, an Apple Silicon desktop that was also doing other work, with 999,180 files in 166,530 folders:

| Measured | Result |
|---|---|
| Size of an index | 77 MB, or 77 bytes for each file with its share of the folders |
| Writing it, without reading a disk | 2.6 s |
| Comparing two that differ in about 4% of the folders | 0.9 s |
| Peak memory of the Go runtime while comparing | 151 MB |

Longer names and fewer files in each folder make an index larger. The tags that `diskmap classify` adds aren't included.

## Memory

With `DISKMAP_MEMSTATS=1`, every command ends by printing one line to standard error, also if it fails:

```
memstats: go_peak_bytes=16976136 rss_peak_bytes=33685504
```

- `go_peak_bytes` is the most memory that the Go runtime held, sampled every 5 ms. `rss_peak_bytes` is the most memory that the
  whole process had in RAM, as the system counted it. Both are in bytes, on macOS and Linux.
- What `rss_peak_bytes` has on top includes SQLite, whose memory Go doesn't know about, and the program itself.
- Programs that diskmap starts, such as `mdls`, are not included. On Linux, `rss_peak_bytes` can include the peak of the program
  that started diskmap, so start it from a shell.
- There is no line after a crash, or when Ctrl-C ends the program at once.

To measure on made-up files, make a temporary folder with two empty folders in it, `home` and `data`. Then make the tree, with the
full path:

```sh
DISKMAP_TREE=/full/path/home DISKMAP_TREE_FILES=100000 go test -count=1 -timeout 15m -run '^TestTree$' ./cmd/diskmap
```

Half of the files are in one folder of old user data, the others in the `node_modules` of old projects. There are 20 in most
folders, 2% are hard links, and 100,000 files take up about 400 MB. Without `DISKMAP_TREE`, the test is skipped.

Write a `config.toml` in the temporary folder, with the full path of `data` as `data_dir`, that of `home` as the only one of
`scan.roots`, and `min_unused_size = "1 KiB"` under `[rules]`. Then run each command by itself, so that peaks don't mix:

```sh
HOME=/full/path/home DISKMAP_CONFIG=/full/path/config.toml DISKMAP_MEMSTATS=1 ./bin/diskmap scan
```

To check the line, compare it with `/usr/bin/time -l` on macOS or `/usr/bin/time -v` on Linux.

One run each on an Apple silicon laptop that was also doing other work, with Go 1.27.5, on 2026-12-30. MB is a million bytes. The
last column is how much the resident peak grew for each file more, to two digits. Each is the difference of two single runs, and
how far runs spread isn't known, so don't read a small change as real:

| Command | Go, 10,000 files | Resident, 10,000 files | Go, 100,000 files | Resident, 100,000 files | Bytes per file |
|---|---|---|---|---|---|
| `version`, which does nothing | 5.3 MB | 9.2 MB | 5.5 MB | 9.1 MB | 0 |
| `scan` | 15.0 MB | 24.6 MB | 17.0 MB | 33.7 MB | 100 |
| `classify` | 6.4 MB | 15.1 MB | 8.2 MB | 20.4 MB | 58 |
| `report` | 6.8 MB | 16.3 MB | 10.8 MB | 26.1 MB | 110 |
| `plan`, with nothing to move | 7.1 MB | 15.8 MB | 10.9 MB | 22.7 MB | 76 |
| `duplicates --min-size "1 B"` | 7.2 MB | 16.2 MB | 12.6 MB | 36.5 MB | 230 |
| `duplicates --min-size "1 B" --check` | 14.6 MB | 25.2 MB | 16.1 MB | 44.0 MB | 210 |
| `diff` of two equal scans | 6.8 MB | 17.1 MB | 12.5 MB | 28.5 MB | 130 |

- These trees are small, so buffers of a fixed size are a large part of each number. Don't use them to predict a tree of millions.
- `plan` didn't look at the files themselves. An entry needs a file over 100 MB with a last use from Spotlight, which has none for
  temporary folders.

A second test measures the commands that copy and remove. `DISKMAP_TREE` must name an empty folder. 100,000 files
and their copy take up about 2 GB:

```sh
DISKMAP_TREE=/full/path/empty DISKMAP_TREE_FILES=100000 go test -count=1 -v -timeout 15m -run '^TestTree_Moved$' ./cmd/diskmap
```

It puts all files in five folders of old user data, each with one more file of 100 MB, because a folder without one is in no plan.
Those five are the entries of one plan. The commands run in the test program, which pretends that the destination is another drive
and that Spotlight knows a last use. One run each, on the same laptop and day. The last column is for each file more in an entry,
which has 2,000 or 20,000 of them:

| Command | Go, 10,000 files | Resident, 10,000 files | Go, 100,000 files | Resident, 100,000 files | Bytes per file in an entry |
|---|---|---|---|---|---|
| `version`, which does nothing | 5.7 MB | 10.3 MB | 5.7 MB | 10.4 MB | 0 |
| `apply`, the check | 12.3 MB | 22.6 MB | 14.1 MB | 28.9 MB | 340 |
| `apply --approve` | 17.6 MB | 37.0 MB | 70.8 MB | 94.9 MB | 3,200 |
| `audit` | 12.7 MB | 22.9 MB | 27.1 MB | 40.6 MB | 980 |
| `audit --full` | 13.8 MB | 22.4 MB | 27.1 MB | 40.6 MB | 1,000 |
| `apply --remove` | 16.3 MB | 36.2 MB | 62.4 MB | 88.5 MB | 2,900 |
| `back` of one entry, the check | 12.5 MB | 21.8 MB | 32.6 MB | 52.8 MB | 1,700 |
| `back --approve` of one entry | 16.3 MB | 35.3 MB | 81.4 MB | 104.0 MB | 3,800 |

- Copying, removing and copying back grow with the number of files in the largest entry, and hardly with the number in the whole
  plan: with 20,000 files in a single entry, they peaked at 88.9 MB, 81.6 MB and 102.4 MB resident.
- The size of the files doesn't count: with 10,000 files, every peak is far below the 100 MB of the largest ones.

## Recovery tests

The tests that interrupt `diskmap rust-targets` at every step take several minutes, so they aren't part of `just check` or CI.
Run them when you change code that moves, restores or deletes folders in `internal/rusttargets`:

```sh
just recovery 1/6 # to 6/6
```

The tests that interrupt or disturb the removal of originals at every step take about a minute for each part. Run them when you
change `internal/apply/remove.go` or `internal/transfer/remove.go`:

```sh
just removal 1/6 # to 6/6
```

The Recovery workflow on GitHub runs all parts of both at once, on macOS and Linux.
