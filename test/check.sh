#!/usr/bin/env bash
# Checks the throwaway project and every scenario with Terragrunt alone, then removes everything it created.
# Needs only Docker. Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, network and image. It must start
# with gruntled-test-, because cleanup removes resources by name.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
prefix=${GRUNTLED_TEST_PREFIX:-gruntled-test-$$-}
if [[ $prefix != gruntled-test-* ]]; then
  echo "GRUNTLED_TEST_PREFIX must start with gruntled-test-, got: $prefix" >&2
  exit 2
fi
rustfs_image=rustfs/rustfs:1.1.0@sha256:2b7ab5b97481d4670de29826b09999ec809ad94e1825cec39642023477742620
# Fake credentials for a storage container that only this check can reach.
access_key=gruntled-test
secret_key=gruntled-test-fake-secret

cleanup() {
  docker rm --force --volumes "${prefix}verify" "${prefix}rustfs" >/dev/null 2>&1 || true
  docker network rm "${prefix}network" >/dev/null 2>&1 || true
  docker image rm "${prefix}tools" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

docker build --quiet --tag "${prefix}tools" "$here" >/dev/null
docker network create "${prefix}network" >/dev/null
docker run --detach --name "${prefix}rustfs" --network "${prefix}network" --network-alias rustfs \
  --env RUSTFS_ACCESS_KEY="$access_key" --env RUSTFS_SECRET_KEY="$secret_key" "$rustfs_image" >/dev/null
docker run --init --name "${prefix}verify" --network "${prefix}network" --volume "$here:/test:ro" \
  --env AWS_ACCESS_KEY_ID="$access_key" --env AWS_SECRET_ACCESS_KEY="$secret_key" \
  "${prefix}tools" /test/verify.sh
