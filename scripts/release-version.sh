#!/usr/bin/env bash
set -euo pipefail

# Optional: the version to release, such as 1.0.0. Without it, the patch of the highest stable tag goes up by one.
requested=${1:-}

latest_version=$(git tag --list |
    sed -En 's/^v?((0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))$/\1/p' |
    sort -V | tail -n 1)

next_tag=0.0.0
previous_tag=
if [[ -n "$latest_version" ]]; then
    patch=${latest_version##*.}
    next_tag="${latest_version%.*}.$((patch + 1))"
    previous_tag=$(git tag --list "$latest_version" "v$latest_version" | head -n 1)
fi

if [[ -n "$requested" ]]; then
    if [[ ! "$requested" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
        echo "version must look like 1.0.0" >&2
        exit 1
    fi
    if [[ -n "$latest_version" && ( "$requested" == "$latest_version" || "$(printf '%s\n' "$latest_version" "$requested" | sort -V | tail -n 1)" != "$requested" ) ]]; then
        echo "version $requested is not higher than $latest_version" >&2
        exit 1
    fi
    next_tag=$requested
fi

printf 'tag=%s\nprevious_tag=%s\n' "$next_tag" "$previous_tag"
