#!/usr/bin/env bash
# Fails if an image already exists, because a published version must never change: check-unpublished.sh <registry/repository:tag>
set -euo pipefail

image=$1
if answer=$(docker buildx imagetools inspect "$image" 2>&1); then
  echo "$image already exists, not replacing it" >&2
  exit 1
fi
# Only this answer means that the tag is free. Anything else, such as a registry that is down, says nothing about it.
if [[ $answer != *"$image: not found"* ]]; then
  echo "can't tell whether $image already exists: $answer" >&2
  exit 1
fi
