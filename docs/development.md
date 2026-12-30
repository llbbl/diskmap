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
