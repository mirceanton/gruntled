#!/usr/bin/env bash
# Publishes one image for several platforms: publish-image.sh <registry/repository:tag> <docker save archive>...
#
# It pushes the archives as they are, without building anything. The tag appears last, once every platform is there.
# If the tag already exists, it fails without pushing anything, because a published version must never change.
set -euo pipefail

if [[ $# -lt 2 ]]; then
  echo "usage: $0 <registry/repository:tag> <docker save archive>..." >&2
  exit 2
fi
image=$1
shift
repository=${image%:*}
tls=true
if [[ $image == localhost:* ]]; then
  tls=false
fi

if answer=$(skopeo inspect --raw --tls-verify="$tls" "docker://$image" 2>&1); then
  echo "$image already exists, not replacing it" >&2
  exit 1
fi
# Only these answers mean that the tag is free. Anything else, such as a registry that is down, says nothing about it.
if [[ $answer != *"manifest unknown"* && $answer != *"name unknown"* ]]; then
  echo "can't tell whether $image already exists: $answer" >&2
  exit 1
fi

digest=$(mktemp)
trap 'rm -f "$digest"' EXIT
sources=()
for archive in "$@"; do
  # unknown-digest is skopeo's way to push an image without a tag.
  skopeo copy --digestfile "$digest" --dest-tls-verify="$tls" \
    "docker-archive:$archive" "docker://$repository@@unknown-digest@@"
  sources+=("$repository@$(<"$digest")")
done
docker buildx imagetools create --tag "$image" "${sources[@]}"
