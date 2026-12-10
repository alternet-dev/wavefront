# GitHub Releases and the Homebrew tap use the same prerelease rule.
is_prerelease() {
  [[ "$1" == *-* ]]
}
