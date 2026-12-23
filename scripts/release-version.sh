#!/usr/bin/env bash
set -euo pipefail

# Selects the tag to release: release-version.sh [TAG]
# Without TAG: the highest stable tag. A TAG that does not exist yet is created by the release on the current commit.
requested=${1:-}
stable='^v?((0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))$'

fail() {
    echo "$1" >&2
    exit 1
}

versions=$(git tag --list | sed -En "s/$stable/\1/p" | sort -Vu)
highest=$(tail -n 1 <<< "$versions")
tag_of() { git tag --list "$1" "v$1" | head -n 1; }

if [[ -n "$requested" ]]; then
    [[ "$requested" =~ $stable ]] || fail "tag must look like 1.0.0 or v1.0.0"
    tag=$requested
    version=${BASH_REMATCH[1]}
else
    [[ -n "$highest" ]] || fail "there is no release tag yet: push one or pass it"
    version=$highest
    tag=$(tag_of "$version")
fi

existing=$(tag_of "$version")
if [[ -z "$existing" ]]; then
    [[ "$(printf '%s\n' "$highest" "$version" | sort -V | tail -n 1)" == "$version" ]] || fail "new tag $tag is not higher than $highest"
    highest=$version
    sha=$(git rev-parse HEAD)
else
    [[ "$existing" == "$tag" ]] || fail "version $version already has the tag $existing"
    sha=$(git rev-parse "refs/tags/$tag^{commit}")
    git merge-base --is-ancestor "$sha" HEAD || fail "tag $tag is not on this branch"
fi

previous=$(printf '%s\n' "$versions" "$version" | sort -Vu | grep -Fx -B 1 -- "$version" | head -n 1)
previous_tag=
if [[ "$previous" != "$version" ]]; then
    previous_tag=$(tag_of "$previous")
fi
latest=false
if [[ "$version" == "$highest" ]]; then
    latest=true
fi

printf 'tag=%s\nversion=%s\nsha=%s\nprevious_tag=%s\nlatest=%s\n' "$tag" "$version" "$sha" "$previous_tag" "$latest"
