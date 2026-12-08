#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf '%s\n' "$*" >&2
  exit 1
}

tag="${1:-}"
ref="refs/tags/$tag"
# Match the hosted v* filter, whose wildcard excludes slashes.
if [[ $# != 1 || "$tag" != v* || "$tag" == */* ]] || ! git check-ref-format "$ref"; then
  fail "Usage: bash scripts/release/upload-macos.sh <release-tag> (for example, v0.8.0)"
fi
[[ "$(uname -s)" == Darwin ]] || fail "Run this script on the maintainer's Mac."

repo=alternet-dev/wavefront
cd "$(git rev-parse --show-toplevel)"
status=$(git status --porcelain --untracked-files=all)
[[ -z "$status" ]] || fail "The working tree is dirty. Use a clean checkout."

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

target=aarch64-apple-darwin
archive="wavefront-bundle-$tag-$target.tar.gz"
uploaded=$(gh release view "$tag" --repo "$repo" --json assets \
  --jq '.assets[] | select(.state == "uploaded") | .name')
if grep -Fxq -- "$archive" <<< "$uploaded" && grep -Fxq -- "$archive.sha256" <<< "$uploaded"; then
  printf 'Both macOS files are already attached to %s.\n' "$tag"
else
  work_dir=$(mktemp -d "${TMPDIR:-/tmp}/wavefront-release.XXXXXXXX")
  trap 'rm -r -- "$work_dir"' EXIT
  GOOS=darwin GOARCH=arm64 bash scripts/release/package-cli.sh "$tag" "$target" "$work_dir"
  cd "$work_dir"
  # Replace an incomplete upload with a matching archive and checksum.
  if ! gh release upload "$tag" "./$archive" "./$archive.sha256" --repo "$repo" --clobber; then
    trap - EXIT
    fail "Upload failed. Release files are in $work_dir"
  fi
fi

if ! gh api "repos/$repo/dispatches" \
  -f event_type=macos-release-uploaded \
  -f "client_payload[tag]=$tag" \
  -f "client_payload[commit]=$commit"; then
  printf '%s\n' "Warning: Both macOS files are attached. The Homebrew notification failed. Run this script again to retry the notification." >&2
fi
