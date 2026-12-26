#!/usr/bin/env bash
# Publishes one image for several platforms: publish-image.sh <registry/repository:tag> <docker save archive>...
#
# It pushes the archives as they are, without building anything. The tag appears last, once every platform is there.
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
