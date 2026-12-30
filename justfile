# Optional shortcuts for working on diskmap. See docs/development.md.

set positional-arguments := true

# Show the commands
[private]
default:
    @just --justfile {{ quote(justfile()) }} --list

# Build bin/diskmap, and leave an installed one alone
build:
    go build -o bin/diskmap ./cmd/diskmap

# Build the archives of a version in dist/ and publish nothing, for example `just package 1.2.3`
package version:
    ./scripts/package.sh "$1"

# Build the archives of a made-up version in a temporary folder and check them
package-check:
    DISKMAP_PACKAGE_CHECK=1 go test -count=1 -timeout 10m -v -run "^TestPackage_Archives$" ./cmd/diskmap

# Run the tests of this system, or `just test -run TestReports ./internal/tui`
test *args:
    @just --justfile {{ quote(justfile()) }} _go test -count=1 -timeout 5m "$@"

# The same with the race detector, which needs cgo and a C compiler
test-race *args:
    @just --justfile {{ quote(justfile()) }} _go test -race -count=1 -timeout 5m "$@"

# Run the tests with only a sample of the longest tables of internal/apply
test-short *args:
    @just --justfile {{ quote(justfile()) }} _go test -short -count=1 -timeout 5m "$@"

# Run one area of internal/apply: check, run, earlier or remove, for example `just test-apply earlier -race`
test-apply area *args:
    #!/usr/bin/env bash
    set -euo pipefail
    case $1 in
    check) prefix=TestCheck_ ;;
    run) prefix=TestRun_ ;;
    earlier) prefix=TestEarlier_ ;;
    remove) prefix=TestRemove_ ;;
    *)
        echo "The area must be check, run, earlier or remove, not \"$1\"." >&2
        exit 1
        ;;
    esac
    just --justfile {{ quote(justfile()) }} _go test -count=1 -timeout 5m -run "^$prefix" "${@:2}" ./internal/apply

# Run go vet
vet *args:
    @just --justfile {{ quote(justfile()) }} _go vet "$@"

# Run golangci-lint, in the version that CI uses
lint:
    #!/usr/bin/env bash
    set -euo pipefail
    want=$(sed -n 's/^ *VERSION: *//p' .github/workflows/ci.yml)
    if ! command -v golangci-lint >/dev/null; then
        echo "golangci-lint is missing. Install version $want: https://golangci-lint.run/docs/welcome/install/" >&2
        exit 1
    fi
    have=$(golangci-lint version --short)
    if [ "${have#v}" != "$want" ]; then
        echo "Note: CI uses golangci-lint $want, and this is $have." >&2
    fi
    golangci-lint run ./...

# Format the Go files that git knows
fmt:
    git ls-files -z '*.go' | xargs -0 gofmt -w

# List Go files that aren't formatted, and fail if there are any
format-check:
    #!/usr/bin/env bash
    set -euo pipefail
    files=$(git ls-files -z '*.go' | xargs -0 gofmt -l)
    if [ -n "$files" ]; then
        printf 'Not formatted with gofmt. Run "just fmt":\n%s\n' "$files" >&2
        exit 1
    fi

# Show what go mod tidy would change, and fail if it is anything
tidy-check:
    go mod tidy -diff

# Run the checks of CI before a pull request
check: format-check _build-all vet test test-race lint

# Run one sixth of the slow recovery tests of rust-targets, for example `just recovery 1/6`
[working-directory('internal/rusttargets')]
recovery shard:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! [[ $1 =~ ^[1-6]/6$ ]]; then
        echo "The shard must be 1/6 to 6/6, not \"$1\"." >&2
        exit 1
    fi
    DISKMAP_RECOVERY_SHARD=$1 go test -count=1 -timeout 7m -run '^TestRecovery$'

# Run one sixth of the slow tests that attack the removal of originals, for example `just removal 1/6`
[working-directory('internal/apply')]
removal shard:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! [[ $1 =~ ^[1-6]/6$ ]]; then
        echo "The shard must be 1/6 to 6/6, not \"$1\"." >&2
        exit 1
    fi
    DISKMAP_RECOVERY_SHARD=$1 go test -count=1 -timeout 7m -run '^TestRemovalRecovery$'

[private]
_build-all:
    go build ./...

# Without a package, this uses all of them
[private]
_go *args:
    #!/usr/bin/env bash
    set -euo pipefail
    unset DISKMAP_RECOVERY_SHARD DISKMAP_MEMSTATS DISKMAP_TREE DISKMAP_TREE_FILES
    for arg in "$@"; do
        case $arg in ./* | ../* | github.com/llbbl/diskmap*) exec go "$@" ;; esac
    done
    exec go "$@" ./...
