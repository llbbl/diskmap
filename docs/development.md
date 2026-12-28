# Working on diskmap

You need the Go version in `go.mod`. The shortcuts below also need [just](https://just.systems) 1.46 or later, and linting needs
[golangci-lint](https://golangci-lint.run) in the version that `.github/workflows/ci.yml` names. Nothing is installed for you.

Run `just` to see all commands, `just test` while you work, and `just check` before you open a pull request.

| Command | Without just |
|---|---|
| `just build` | `go build -o bin/diskmap ./cmd/diskmap` |
| `just test` | `go test -count=1 -timeout 5m ./...` |
| `just test-race` | `go test -race -count=1 -timeout 5m ./...` |
| `just vet` | `go vet ./...` |
| `just lint` | `golangci-lint run ./...` |
| `just fmt` | `gofmt -w` on the files that git knows |
| `just format-check` | `gofmt -l` on the same files |
| `just tidy-check` | `go mod tidy -diff` |

- `just test`, `just test-race` and `just vet` pass on what you add: `just test -run TestReports ./internal/tui`.
- `just check` stops at the first step that fails and changes no source files. It doesn't include `tidy-check`.
- The race detector needs cgo and a C compiler. On macOS, `xcode-select --install` has one.
- The tests use made-up files in temporary folders. They never read your config.

## Linux

Not all packages build on Linux yet. There, `just test`, `just test-race`, `just vet` and `just check` use the packages that CI
checks on Linux, and print them. `just build` and `just lint` fail.

## Recovery tests

The tests that interrupt `diskmap rust-targets` at every step take several minutes, so they aren't part of `just check` or CI.
Run them on macOS when you change code that moves, restores or deletes folders in `internal/rusttargets`:

```sh
just recovery 1/6 # to 6/6
```

The tests that interrupt or disturb the removal of originals at every step take about a minute for each part. Run them when you
change `internal/apply/remove.go` or `internal/transfer/remove.go`:

```sh
just removal 1/6 # to 6/6
```

The Recovery workflow on GitHub runs all parts of both at once.
