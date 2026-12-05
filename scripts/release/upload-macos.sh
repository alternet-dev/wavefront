#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf '%s\n' "$*" >&2
  exit 1
}

tag="${1:-}"
if [[ $# != 1 || ! "$tag" =~ ^v[0-9A-Za-z._+-]+$ ]]; then
  fail "Usage: bash scripts/release/upload-macos.sh <release-tag> (for example, v0.8.0)"
fi
[[ "$(uname -s)" == Darwin ]] || fail "Run this script on the maintainer's Mac."

repo=alternet-dev/wavefront
cd "$(git rev-parse --show-toplevel)"
status=$(git status --porcelain --untracked-files=all)
[[ -z "$status" ]] || fail "The working tree is dirty. Use a clean checkout."

ref="refs/tags/$tag"
commit=$(git rev-parse --verify --quiet "$ref^{commit}") || fail "Fetch the tag $tag first."
[[ "$(git rev-parse HEAD)" == "$commit" ]] || fail "HEAD does not match $tag. Check out the tag first."

if refs=$(git ls-remote --exit-code "https://github.com/$repo.git" "$ref" "$ref^{}"); then
  pushed_commit=$(awk -v ref="$ref" '$2 == ref { tag = $1 } $2 == ref "^{}" { peeled = $1 } END { print (peeled != "" ? peeled : tag) }' <<< "$refs")
elif [[ $? == 2 ]]; then
  fail "Tag $tag is not pushed to $repo."
else
  fail "Could not verify tag $tag on $repo. Check the Git error and retry."
fi
[[ "$commit" == "$pushed_commit" ]] || fail "The pushed tag points to $pushed_commit, but the local tag points to $commit."

work_dir=$(mktemp -d "${TMPDIR:-/tmp}/wavefront-release.XXXXXXXX")
trap 'rm -r -- "$work_dir"' EXIT
stage="wavefront-bundle-$tag-aarch64-apple-darwin"
archive="$stage.tar.gz"
mkdir "$work_dir/$stage"

GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 GOWORK=off \
  go build -ldflags='-s -w' -trimpath -o "$work_dir/$stage/wavefront-bundle" ./cmd/wavefront-bundle
cp LICENSE-MIT LICENSE-APACHE README.md "$work_dir/$stage/"

cd "$work_dir"
COPYFILE_DISABLE=1 tar -czf "$archive" "$stage"
shasum -a 256 "$archive" > "$archive.sha256"
if ! gh release upload "$tag" "$archive" "$archive.sha256" --repo "$repo"; then
  trap - EXIT
  fail "Upload failed. Release files are in $work_dir"
fi
