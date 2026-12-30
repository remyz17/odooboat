#!/usr/bin/env bash
# Checks that the base images recorded in images/bases.yaml were built from
# the image sources of the checked-out commit (ADR 0016). Between the merge of
# an image change and the merge of the pull request that records its images,
# they were not, and a release would embed the wrong images.
#
# Needs docker buildx, jq, go, and the full Git history.
set -euo pipefail
cd "$(dirname "$0")/../.."

# What the content of a base image depends on in this repository. The helper
# is not listed: binaries embed it, base images do not contain it.
inputs=(images/odoo images/matrix.yaml .github/workflows/images.yml)

failed=0
fail() {
  echo "::error::$1"
  failed=1
}

builds="$(go run ./images/ci matrix | jq -r '.include[] | "\(.series) \(.python)"')"
test -n "$builds"

while read -r series python; do
  name="Odoo $series, Python $python"
  image="$(awk -v s="\"$series\":" -v p="\"$python\":" '
    /^  "/ { current = $1 }
    /^    "/ && current == s && $1 == p { print $2 }' images/bases.yaml)"
  if [ -z "$image" ]; then
    fail "$name: no base image is recorded"
    continue
  fi
  if ! inspected="$(docker buildx imagetools inspect "$image" --format '{{json .Image}}')"; then
    fail "$name: cannot inspect $image"
    continue
  fi
  for platform in linux/amd64 linux/arm64; do
    labels="$(jq -c --arg p "$platform" '.[$p].config.Labels // {}' <<<"$inspected")"
    if ! jq -c '[{Config: {Labels: .}}]' <<<"$labels" | go run ./images/ci verify -series "$series" -python "$python"; then
      fail "$name, $platform: the metadata does not match the matrix"
      continue
    fi
    revision="$(jq -r '."org.opencontainers.image.revision" // ""' <<<"$labels")"
    if ! [[ "$revision" =~ ^[0-9a-f]{40}$ ]] || ! git cat-file -e "$revision^{commit}" 2>/dev/null; then
      fail "$name, $platform: built from an unknown commit \"$revision\""
      continue
    fi
    if ! git diff --quiet "$revision" HEAD -- "${inputs[@]}"; then
      fail "$name, $platform: built from $revision, and the image sources changed since; merge the pull request that records the new images"
      continue
    fi
    echo "$name, $platform: built from $revision"
  done
done <<<"$builds"

exit "$failed"
