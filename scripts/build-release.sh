#!/usr/bin/env bash
set -euo pipefail

# Builds the static Linux release archives and their checksums: build-release.sh VERSION COMMIT OUTPUT_DIR
version=$1 commit=$2 out=$3
mkdir -p "$out"
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
build_date=$(date -u +%Y-%m-%dT%H:%M:%SZ)
for arch in amd64 arm64; do
    name="kaliumstorage_${version}_linux_$arch"
    mkdir "$stage/$name"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
        -ldflags="-s -w -X main.version=$version -X main.commit=$commit -X main.buildDate=$build_date" -o "$stage/$name/kaliumstorage" ./cmd/kaliumstorage
    cp LICENSE README.md config.example.yaml "$stage/$name/"
    tar -C "$stage" --owner=0 --group=0 -czf "$out/$name.tar.gz" "$name"
done
cd "$out"
sha256sum kaliumstorage_"$version"_linux_*.tar.gz > SHA256SUMS
