#!/usr/bin/env bash
# Runs the level 1 tests again, plus the level 2 ones, with encrypted state in a RustFS container. Builds the image
# first, and removes everything it created. Needs only Docker.
# Arguments go to the test binary, for example: test/level2.sh -test.run TestStoredStateIsEncrypted
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, network and image. It must start with gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit level2 rustfs network

start_rustfs &
docker build --quiet --tag "${prefix}level2" --target level2 "$root" >/dev/null
wait $!

docker run --init --name "${prefix}level2" --network "${prefix}network" --tmpfs /small:size=64m "${s3_credentials[@]}" \
  "${prefix}level2" -test.v "$@"
