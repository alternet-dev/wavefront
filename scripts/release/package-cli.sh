#!/usr/bin/env bash
set -euo pipefail

tag="${1:?release tag required}"
target="${2:?release target required}"
output_dir="${3:?output directory required}"
stage="wavefront-bundle-$tag-$target"
archive="$stage.tar.gz"

mkdir -p "$output_dir/$stage"
CGO_ENABLED=0 GOWORK=off go build -ldflags='-s -w' -trimpath \
  -o "$output_dir/$stage/wavefront-bundle" ./cmd/wavefront-bundle
cp LICENSE-MIT LICENSE-APACHE README.md "$output_dir/$stage/"

cd "$output_dir"
COPYFILE_DISABLE=1 tar -czf "$archive" "$stage"
shasum -a 256 "$archive" > "$archive.sha256"
