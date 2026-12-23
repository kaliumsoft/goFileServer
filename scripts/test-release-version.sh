#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-version.sh"
temp_root=$(realpath "${TMPDIR:-/tmp}")
repo=$(mktemp -d "$temp_root/ncclone-release.XXXXXXXX")
[[ "$repo" == "$temp_root/ncclone-release."* ]]
trap 'rm -rf -- "$repo"' EXIT
cd "$repo"
git init --quiet
git -c user.name=CI -c user.email=ci@example.invalid commit --quiet --allow-empty -m fixture

test "$(bash "$script")" = $'tag=0.0.0\nprevious_tag='
git tag 0.0.0
test "$(bash "$script")" = $'tag=0.0.1\nprevious_tag=0.0.0'
git tag v0.2.9
git tag 1.0.0-rc.1
git tag 01.0.0
git tag unrelated
test "$(bash "$script")" = $'tag=0.2.10\nprevious_tag=v0.2.9'
git tag 1.2.3
test "$(bash "$script")" = $'tag=1.2.4\nprevious_tag=1.2.3'

test "$(bash "$script" 2.0.0)" = $'tag=2.0.0\nprevious_tag=1.2.3'
test "$(bash "$script" 1.10.0)" = $'tag=1.10.0\nprevious_tag=1.2.3'
for bad in 1.2.3 1.2.2 0.9.0 v2.0.0 2.0 '2.0.0;id'; do
    if bash "$script" "$bad" 2>/dev/null; then
        echo "accepted $bad" >&2
        exit 1
    fi
done
