#!/usr/bin/env bash
# Builds the image, runs the level 1 tests in it and removes everything it created. Needs only Docker.
# Arguments go to the test binary, for example: test/level1.sh -test.run TestScenarios/create
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers and images. It must start with gruntled-test-.
# Set GRUNTLED_TEST_IMAGE to test an image that is already in Docker instead of building one, and GRUNTLED_VERSION if
# the image was built as that version.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
prefix=${GRUNTLED_TEST_PREFIX:-gruntled-test-$$-}
if [[ $prefix != gruntled-test-* ]]; then
  echo "GRUNTLED_TEST_PREFIX must start with gruntled-test-, got: $prefix" >&2
  exit 2
fi

cleanup() {
  docker rm --force --volumes "${prefix}image" "${prefix}level1" >/dev/null 2>&1 || true
  docker image rm "${prefix}image" "${prefix}level1" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if [[ -n ${GRUNTLED_TEST_IMAGE:-} ]]; then
  docker tag "$GRUNTLED_TEST_IMAGE" "${prefix}image"
else
  docker build --quiet --build-arg GRUNTLED_VERSION --tag "${prefix}image" "$root" >/dev/null
fi
# This adds the tests to the image above, instead of to a gruntled stage built again.
docker build --quiet --tag "${prefix}level1" --target level1 \
  --build-context "gruntled=docker-image://${prefix}image" "$root" >/dev/null

# The other tests call gruntled directly, so check here that the image starts it, and that it fails without a project.
if output=$(docker run --name "${prefix}image" "${prefix}image" plan 2>&1) || [[ $output != "gruntled: "* ]]; then
  echo "FAIL: 'plan' in the bare image should fail with an error from gruntled, got: $output" >&2
  exit 1
fi

docker run --init --name "${prefix}level1" --env GRUNTLED_VERSION "${prefix}level1" -test.v "$@"
