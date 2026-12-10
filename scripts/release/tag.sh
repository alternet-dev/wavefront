# Image tags, GitHub Releases, and the Homebrew tap use the same prerelease rule.
is_prerelease() {
  [[ "$1" == *-* ]]
}

# Print the numeric version of a stable release tag, ignoring build metadata.
stable_version() {
  local number='(0|[1-9][0-9]*)'
  local tag="^v(${number}\\.${number}\\.${number})(\\+[0-9A-Za-z]+(\\.[0-9A-Za-z]+)*)?$"
  if ! is_prerelease "$1" && [[ "$1" =~ $tag ]]; then
    printf '%s\n' "${BASH_REMATCH[1]}"
  fi
}

release_image_tag() {
  local tag=$1
  # Keep Docker-compatible version tags as-is. Encode the others in a
  # namespace that no Git release tag can occupy.
  if [[ "$tag" == *[+@]* ]]; then
    tag=${tag//_/__}
    tag=${tag//+/_plus_}
    tag=${tag//@/_at_}
    tag="git-$tag"
  fi
  [[ ${#tag} -le 128 ]] || return 1
  printf '%s\n' "$tag"
}

refresh_release_refs() {
  git fetch --quiet --no-tags --prune origin \
    '+refs/heads/trunk:refs/remotes/origin/trunk' '+refs/tags/v*:refs/tags/v*'
}

release_tag_commit() {
  git rev-parse --verify "refs/tags/$1^{tag}" >/dev/null &&
    git rev-parse --verify "refs/tags/$1^{commit}"
}

check_tag_commit() {
  local tag=$1 expected=$2 commit
  if ! commit=$(release_tag_commit "$tag" 2>/dev/null) || [[ "$commit" != "$expected" ]]; then
    echo "::error::Release tag $tag no longer points to the verified commit as an annotated tag." >&2
    return 1
  fi
}

require_tag_commit() {
  local tag=$1
  git fetch --quiet --no-tags origin "+refs/tags/$tag:refs/tags/$tag" &&
    check_tag_commit "$@"
}
