#!/usr/bin/env bash
# Builds the image, runs the level 1 tests in it and removes everything it created. Needs only Docker.
# Arguments go to the test binary, for example: test/level1.sh -test.run TestScenarios/create
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers and images. It must start with gruntled-test-.
# Set GRUNTLED_TEST_IMAGE to test an image that is already in Docker instead of building one, and GRUNTLED_VERSION if
# the image was built as that version.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit image piped terminal level1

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

# plan_in_image <name> <docker option>...: plans a copy of the project the way a user would. dns can't be planned yet.
plan_in_image() {
  local name=$prefix$1 output
  docker create --name "$name" "${@:2}" "${prefix}image" plan >/dev/null
  docker cp --quiet "$root/test/project/." "$name:/repo"
  output=$(docker start --attach "$name" 2>&1) || true
  if [[ $output != *"Risk: high"* ]]; then
    echo "FAIL: no summary from the image ($1), got: $output" >&2
    exit 1
  fi
  echo "$output"
}

# What the image prints must be safe without anyone passing CI to it. The terminal shows that there is something to hide.
output=$(plan_in_image piped)
if [[ $output == *random_password* || $output == *"=== "* ]]; then
  echo "FAIL: the image printed a private plan without a terminal: $output" >&2
  exit 1
fi
output=$(plan_in_image terminal --tty)
if [[ $output != *random_password* ]]; then
  echo "FAIL: the image didn't print the plan on a terminal: $output" >&2
  exit 1
fi

docker run --init --name "${prefix}level1" --env GRUNTLED_VERSION "${prefix}level1" -test.v "$@"
