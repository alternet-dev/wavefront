# Compare this build's CLI assets with those already published for $REF_NAME.
# Sets release_id, which is empty when the tag has no GitHub Release, and
# missing, the assets that release does not have. Fails if a published asset
# differs from the rebuilt file.
compare_published_assets() {
  local endpoint="repos/$GITHUB_REPOSITORY/releases" published_assets published_dir asset name
  missing=()
  # List releases so that a failed request is not read as a missing release.
  if ! release_id=$(gh api --paginate "$endpoint" --jq ".[] | select(.tag_name == \"$REF_NAME\") | .id"); then
    echo "::error::Could not look up the GitHub Release for $REF_NAME." >&2
    return 1
  fi
  if [[ -z "$release_id" ]]; then
    return 0
  fi
  if ! published_assets=$(gh api --paginate "$endpoint/$release_id/assets" --jq '.[].name'); then
    echo "::error::Could not list published assets for $REF_NAME." >&2
    return 1
  fi
  published_dir=$(mktemp -d "$RUNNER_TEMP/wavefront-release.XXXXXXXX")
  for asset in "$@"; do
    name=${asset##*/}
    if grep -Fxq -- "$name" <<< "$published_assets"; then
      if ! gh release download "$REF_NAME" --pattern "$name" --dir "$published_dir"; then
        rm -rf "$published_dir"
        return 1
      fi
      if ! cmp -s "$asset" "$published_dir/$name"; then
        echo "::error::Published release asset $name differs from the rebuilt file." >&2
        rm -rf "$published_dir"
        return 1
      fi
    else
      missing+=("$asset")
    fi
  done
  rm -rf "$published_dir"
}
