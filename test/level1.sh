#!/usr/bin/env bash
# Builds the image, runs the level 1 tests in it and removes everything it created. Needs only Docker.
# Arguments go to the test binary, for example: test/level1.sh -test.run TestScenarios/create
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers and images. It must start with gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
prefix=${GRUNTLED_TEST_PREFIX:-gruntled-test-$$-}
if [[ $prefix != gruntled-test-* ]]; then
  echo "GRUNTLED_TEST_PREFIX must start with gruntled-test-, got: $prefix" >&2
  exit 2
fi

cleanup() {
  docker rm --force --volumes "${prefix}image" "${prefix}piped" "${prefix}terminal" "${prefix}level1" >/dev/null 2>&1 || true
  docker image rm "${prefix}image" "${prefix}level1" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

docker build --quiet --tag "${prefix}image" "$root" >/dev/null
docker build --quiet --tag "${prefix}level1" --target level1 "$root" >/dev/null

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

docker run --init --name "${prefix}level1" "${prefix}level1" -test.v "$@"
