#!/usr/bin/env bash
# Compute the image tags for a pushed release tag.
#
# Every release tag publishes its full-precision tag (vX.Y.Z). Stable releases
# also publish latest; prereleases do not.
set -euo pipefail

image="ghcr.io/2017fighting/javdb-watcher"

if [ "$#" -ne 1 ]; then
  echo "usage: $0 vX.Y.Z" >&2
  exit 2
fi

tag="$1"
if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "release tag must look like vX.Y.Z (got: $tag)" >&2
  exit 1
fi

printf '%s:%s\n' "$image" "$tag"
if [[ "$tag" != *-* ]]; then
  printf '%s:latest\n' "$image"
fi
