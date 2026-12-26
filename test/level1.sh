#!/usr/bin/env bash
# Builds the image, runs the level 1 tests in it and removes everything it created. Needs only Docker.
# Arguments go to the test binary, for example: test/level1.sh -test.run TestScenarios/create
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers and images. It must start with gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit image level1

docker build --quiet --tag "${prefix}image" "$root" >/dev/null
docker build --quiet --tag "${prefix}level1" --target level1 "$root" >/dev/null

# The other tests call gruntled directly, so check here that the image starts it, and that it fails without a project.
if output=$(docker run --name "${prefix}image" "${prefix}image" plan 2>&1) || [[ $output != "gruntled: "* ]]; then
  echo "FAIL: 'plan' in the bare image should fail with an error from gruntled, got: $output" >&2
  exit 1
fi

docker run --init --name "${prefix}level1" "${prefix}level1" -test.v "$@"
