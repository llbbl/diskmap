#!/usr/bin/env bash
# Runs a built diskmap on made-up files in a temporary folder: .github/scripts/e2e-linux.sh <binary>
set -euo pipefail

fail() {
    printf 'FAILED: %s\n' "$*" >&2
    if [ -n "${out:-}" ]; then
        printf 'The last output was:\n%s\n' "$out" >&2
    fi
    exit 1
}

[ "$(uname -s)" = Linux ] || fail "this script only works on Linux"
[ $# -eq 1 ] || fail "usage: $0 <diskmap binary>"
bin=$(realpath -- "$1")
[ -f "$bin" ] && [ -x "$bin" ] || fail "$bin is not a program"

base=$(realpath -- "${TMPDIR:-/tmp}")
tmp=$(mktemp -d "$base/diskmap-e2e.XXXXXX")
cleanup() {
    case ${tmp:-} in
    "$base"/diskmap-e2e.??????) rm -rf -- "$tmp" ;;
    esac
}
trap cleanup EXIT

# The program gets a home folder of its own too, because it looks for projects and caches there.
export HOME=$tmp/home DISKMAP_CONFIG=$tmp/config/config.toml
drive=$tmp/drive
app=$HOME/Projects/app
mkdir -p "$tmp"/{config,data,drive} "$HOME"/{Documents/old-videos,Downloads} "$app"/{src,target/debug}

write_config() { # <destination root>
    cat >"$DISKMAP_CONFIG" <<EOF
data_dir = "$tmp/data"
[scan]
roots = ["~"]
[rules]
min_unused_size = 0
[destinations.archive]
root = "$1"
rust_targets = "$1/diskmap-e2e-rust"
[destinations.archive.mirror]
"~/Documents" = "$1/Documents"
EOF
}

# run <exit code> <arguments>: runs diskmap and keeps what it printed in $out.
run() {
    local want=$1 got=0
    shift
    echo "diskmap $*"
    out=$("$bin" "$@" 2>&1) || got=$?
    [ "$got" -eq "$want" ] || fail "diskmap $* ended with exit code $got, not $want"
}

# has <text>: the last output must contain it, wherever the lines are wrapped.
has() {
    [[ $(tr -s '[:space:]' ' ' <<<"$out") == *"$1"* ]] || fail "the output does not contain: $1"
}

target_untouched() {
    [ -d "$app/target" ] && [ ! -L "$app/target" ] && [ "$(<"$app/target/debug/app")" = built ] &&
        [ -f "$app/target/CACHEDIR.TAG" ] && [ ! -e "$app/target.diskmap-old" ] || fail "the target folder was changed"
}

echo hello >"$HOME/Documents/new.txt"
echo '[package]' >"$app/Cargo.toml"
echo 'fn main() {}' >"$app/src/main.rs"
echo 'Signature: 8a477f597d28d172789f06886806bc55' >"$app/target/CACHEDIR.TAG"
echo built >"$app/target/debug/app"
echo new >"$HOME/Downloads/new.txt"
# Files over 100 MB, but almost all of each is a hole that takes no space.
for file in "$HOME/Documents/old-videos/trip.mov" "$HOME/Downloads/old.iso"; do
    echo x >"$file"
    truncate -s 200M "$file"
    touch -d '800 days ago' "$file"
done
write_config "$drive"

# First, because doctor changes nothing and says which config the program really uses.
run 1 doctor
has "config: read from $DISKMAP_CONFIG"
has "destinations.archive: $drive exists but is not a connected drive"

run 0 scan
has "Indexed 8 files"
has "Classified in"
run 0 classify
has "1 projects"
run 0 report
has "User data that may be unused: 1 folder"
has "/Documents/old-videos"
has "this system has no Spotlight"
run 0 files
has "Large old files: 1 file"
has "/Downloads/old.iso"

run 1 plan --save
has "Could be moved: nothing"
has "Not in the plan: last use unknown: this system has no Spotlight"
has "the plan was not saved: there is nothing to move"
[ ! -e "$tmp/data/plans" ] || fail "a plan was saved"
run 1 apply "$tmp/plan.json"
has "apply is not available on this system, because it has no last-use dates to plan from. Nothing was copied or removed"

mkdir "$HOME/Documents/added"
head -c 1M /dev/zero | tr '\0' x >"$HOME/Documents/added/file"
run 0 scan
has "Indexed 9 files"
run 0 diff
has "Added: 1 folder"
has "/Documents/added"
run 0 history
has "Scan history: 2 scans"

cat >"$tmp/gdu.json" <<'EOF'
[1,2,{"progname":"gdu","progver":"v5.0.0","timestamp":1700000000},
[{"name":"/home/me","mtime":1700000000},
{"name":"notes.txt","asize":5,"dsize":4096,"mtime":1700000000},
[{"name":"Music","mtime":1700000000},
{"name":"song.flac","asize":9000,"dsize":12288,"mtime":1700000000}]]]
EOF
run 0 import "$tmp/gdu.json"
has "Indexed 2 files in 2 folders"

run 1 rust-targets --apply "$app"
has "destination $drive is not mounted"
target_untouched
[ -z "$(ls -A "$drive")" ] || fail "something was written to $drive"

# A real mount, but in memory.
write_config /dev/shm
run 1 rust-targets --apply "$app"
has 'destination /dev/shm has the file system "tmpfs"; on Linux it must be ext4, xfs or btrfs'
target_untouched
[ ! -e /dev/shm/diskmap-e2e-rust ] || fail "something was written to /dev/shm"

# The list needs a usable drive too. It only reads, so any that is mounted will do.
usable=
while read -r mounted; do
    if [ -d "$mounted" ] && [ "$(stat -c %d "$mounted")" != "$(stat -c %d "$mounted/..")" ]; then
        usable=$mounted
        break
    fi
done < <(findmnt -rn -t ext4,xfs,btrfs -o TARGET)
if [ -n "$usable" ]; then
    write_config "$usable"
    run 0 rust-targets "$app"
    has "$app/target -> $usable/diskmap-e2e-rust/"
    has "1 target folders to move"
    has "Dry run: nothing was changed"
    target_untouched
    [ ! -e "$usable/diskmap-e2e-rust" ] || fail "the dry run wrote to $usable"
    echo "All checks passed."
else
    echo "${GITHUB_ACTIONS:+::warning::}Not checked: the list of rust-targets, because no second ext4, xfs or btrfs drive is mounted."
    echo "All other checks passed."
fi
