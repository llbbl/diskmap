#!/usr/bin/env bash
# Prints the version after 0.Y.Z, or nothing if no release is due: git log -z --format=%B | next-version.sh 0.Y.Z
# With --check instead of a version, it only checks the messages, and every subject must have a known type.
set -euo pipefail
export LC_ALL=C

fail() { # <exit code> <text>
    printf '%s\n' "$2" >&2
    exit "$1"
}

[ $# -eq 1 ] || fail 2 "usage: $0 0.Y.Z | --check"
number='(0|[1-9][0-9]{0,8})' # short enough that adding 1 can't overflow
if [ "$1" != --check ]; then
    [[ $1 =~ ^0\.$number\.$number$ ]] || fail 2 "The version must look like 0.2.3, not \"$1\"."
    minor=${BASH_REMATCH[1]} patch=${BASH_REMATCH[2]}
fi

# A squashed pull request lists its commits as "* subject".
marker='^[[:space:]]*(\* )?([[:alnum:]_-]+(\(.*\))?!:|BREAKING[ -]CHANGE:)'
subject='^(feat|fix|perf|refactor|revert|chore|docs|test|style|ci|build)(\([^()]+\))?: .*[^[:space:]]'
bump=none
while IFS= read -r -d '' message || [ -n "$message" ]; do
    shopt -s nocasematch
    while IFS= read -r line; do
        [[ ! $line =~ $marker ]] || fail 1 "This line asks for a major version, which is never released automatically: \"${line%$'\r'}\""
    done <<<"$message"
    shopt -u nocasematch

    first=${message%%$'\n'*}
    first=${first%$'\r'}
    [[ $first != "Merge "* ]] || continue
    if [[ $first =~ $subject ]]; then
        case ${BASH_REMATCH[1]} in
        feat) bump=minor ;;
        fix | perf | refactor | revert) [ $bump = minor ] || bump="patch" ;;
        esac
    elif [ "$1" = --check ]; then
        fail 1 "This subject must be \"type: text\" or \"type(scope): text\", with a type that next-version.sh knows: \"$first\""
    fi
done

[ "$1" != --check ] || exit 0
case $bump in
minor) echo "0.$((minor + 1)).0" ;;
patch) echo "0.$minor.$((patch + 1))" ;;
esac
