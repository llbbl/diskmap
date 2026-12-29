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

- `just vet` and all `just test` commands pass on what you add: `just test -run TestReports ./internal/tui`.
- `just check` stops at the first step that fails and changes no source files. It doesn't include `tidy-check`.
- The race detector needs cgo and a C compiler. On macOS, `xcode-select --install` has one.
- The tests use made-up files in temporary folders. They never read your config.

## Tests of internal/apply

They are the slowest, so run the area that you change while you work. Add `-race` to look for data races too, or `-short` for a
sample of the longest tables. CI always runs all of them.

| Change | Run |
|---|---|
| What is checked before an entry is copied, in `apply.go` | `just test-apply check` |
| Copying, recording and publishing, in `apply.go` | `just test-apply run` |
| Earlier copies and what an interrupted run left, in `earlier.go` | `just test-apply earlier` |
| Removing originals, in `remove.go` | `just test-apply remove`, and the [recovery tests](#recovery-tests) |
| `internal/transfer`, `internal/moves` or `internal/plan` | the tests of that package, then `just test-short ./internal/apply` |
| Anything, before a pull request | `just check` |

## Benchmarks

Only `-bench` runs these, so `just check` and CI don't. This one writes and compares made-up scans of a million files:

```sh
go test -run '^$' -bench History -benchtime=1x -timeout 15m ./internal/diff
```

One run on one machine, an Apple Silicon desktop that was also doing other work, with 999,180 files in 166,530 folders:

| Measured | Result |
|---|---|
| Size of an index | 77 MB, or 77 bytes for each file with its share of the folders |
| Writing it, without reading a disk | 2.6 s |
| Comparing two that differ in about 4% of the folders | 0.9 s |
| Peak memory of the Go runtime while comparing | 151 MB |

Longer names and fewer files in each folder make an index larger. The tags that `diskmap classify` adds aren't included.

## Linux

All packages build on Linux, but CI doesn't test `cmd/diskmap` and `internal/tui` there yet. `just test`, `just test-race`,
`just test-short`, `just vet` and `just check` use the packages that CI checks on Linux, and print them. `just build` and
`just lint` still work only on macOS.

## Recovery tests

The tests that interrupt `diskmap rust-targets` at every step take several minutes, so they aren't part of `just check` or CI.
Run them when you change code that moves, restores or deletes folders in `internal/rusttargets`:

```sh
just recovery 1/6 # to 6/6
```

On Linux, `just recovery` doesn't work yet. Run this there:

```sh
DISKMAP_RECOVERY_SHARD=1/6 go test -count=1 -timeout 7m -run '^TestRecovery$' ./internal/rusttargets
```

The tests that interrupt or disturb the removal of originals at every step take about a minute for each part. Run them when you
change `internal/apply/remove.go` or `internal/transfer/remove.go`:

```sh
just removal 1/6 # to 6/6
```

The Recovery workflow on GitHub runs all parts of both at once, on macOS and Linux.
