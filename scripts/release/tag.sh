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
