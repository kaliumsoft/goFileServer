#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-version.sh"
temp_root=$(realpath "${TMPDIR:-/tmp}")
repo=$(mktemp -d "$temp_root/kaliumstorage-release.XXXXXXXX")
[[ "$repo" == "$temp_root/kaliumstorage-release."* ]]
trap 'rm -rf -- "$repo"' EXIT
cd "$repo"
git init --quiet
commit() { git -c user.name=CI -c user.email=ci@example.invalid commit --quiet --allow-empty -m fixture; }
check() { # expected tag, version, commit, previous tag, latest; then the arguments
    local want
    want=$(printf 'tag=%s\nversion=%s\nsha=%s\nprevious_tag=%s\nlatest=%s' "$1" "$2" "$(git rev-parse "$3^{commit}")" "$4" "$5")
    test "$(bash "$script" "${@:6}")" = "$want"
}
refuse() {
    if bash "$script" "$@" 2>/dev/null; then
        echo "accepted: $*" >&2
        exit 1
    fi
}

commit
refuse # no tag yet
check 0.0.1 0.0.1 HEAD "" true 0.0.1 # first release, new tag
git tag 0.0.0
commit
check 0.0.0 0.0.0 0.0.0 "" true # the tagged commit, not the newer one
git -c user.name=CI -c user.email=ci@example.invalid tag -a -m fixture v0.2.9
git tag 1.0.0-rc.1
git tag 01.0.0
git tag unrelated
commit
check v0.2.9 0.2.9 v0.2.9 0.0.0 true
git tag 0.2.10
check 0.2.10 0.2.10 0.2.10 v0.2.9 true
check v0.2.9 0.2.9 v0.2.9 0.0.0 false v0.2.9 # an older tag is not the latest
commit
check 1.0.0 1.0.0 HEAD 0.2.10 true 1.0.0
check v1.0.0 1.0.0 HEAD 0.2.10 true v1.0.0
for bad in 0.2.8 0.2.9 v0.2.10 1.0 1.0.0-rc.1 '1.0.0;id' unrelated; do
    refuse "$bad"
done
git checkout --quiet -b other
commit
git tag 3.0.0
git checkout --quiet -
refuse       # the highest tag is not on this branch
refuse 3.0.0
