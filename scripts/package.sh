#!/usr/bin/env bash
# Builds the archives of a version and publishes nothing: scripts/package.sh X.Y.Z [folder, or else dist]
set -euo pipefail
export LC_ALL=C
unset CDPATH

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

[ $# -eq 1 ] || [ $# -eq 2 ] || fail "usage: $0 X.Y.Z [folder]"
version=$1
number='(0|[1-9][0-9]*)'
[[ $version =~ ^$number\.$number\.$number$ ]] || fail "The version must be three numbers like 1.2.3, not \"$version\"."

root=$(cd -- "$(dirname -- "$0")/.." && pwd)
out=${2:-$root/dist}
targets=(darwin_amd64 darwin_arm64 linux_amd64 linux_arm64)
archives=()
for target in "${targets[@]}"; do
    archives+=("diskmap_${version}_$target.tar.gz")
done
for file in "${archives[@]}" checksums.txt; do
    if [ -e "$out/$file" ] || [ -L "$out/$file" ]; then
        fail "$out/$file exists already. Delete it first."
    fi
done

case $(tar --version) in
bsdtar*) owner=(--uid 0 --gid 0 --uname root --gname root) ;;
*) owner=(--owner=root:0 --group=root:0) ;;
esac
sha256=(sha256sum)
command -v sha256sum >/dev/null || sha256=(shasum -a 256)

mkdir -p -- "$out"
out=$(cd -- "$out" && pwd) # go build -C would look for a relative one below $root
stage=$(mktemp -d "$out/.package.XXXXXX")
trap 'rm -rf -- "$stage"' EXIT

# The caller's Go settings must not change the programs. Without -buildvcs=false, go runs git, and
# without GOPROXY=off it can download. COPYFILE_DISABLE keeps ._ files out of the archives on macOS.
export GOFLAGS='-trimpath -buildvcs=false' GOWORK=off CGO_ENABLED=0 GOAMD64=v1 GOARM64=v8.0 GOPROXY=off COPYFILE_DISABLE=1

for i in "${!targets[@]}"; do
    target=${targets[$i]}
    GOOS=${target%_*} GOARCH=${target#*_} go build -C "$root" \
        -ldflags "-X main.version=$version" -o "$stage/diskmap" ./cmd/diskmap
    config=config.example.toml
    [ "${target%_*}" = darwin ] || config=config.linux.example.toml
    cp -- "$root/$config" "$stage/config.example.toml"
    chmod 755 "$stage/diskmap"
    chmod 644 "$stage/config.example.toml"
    TZ=UTC touch -t 200001010000 "$stage/diskmap" "$stage/config.example.toml"
    tar -c -f - --format ustar "${owner[@]}" -C "$stage" diskmap config.example.toml |
        gzip -9 -n >"$stage/${archives[$i]}"
done

(cd -- "$stage" && "${sha256[@]}" "${archives[@]}" >checksums.txt)
for file in "${archives[@]}" checksums.txt; do
    mv -- "$stage/$file" "$out/$file"
done
cat -- "$out/checksums.txt"
