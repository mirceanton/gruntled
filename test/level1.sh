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
remove_on_exit image piped terminal level1 killed after repo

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

# in_repo <docker option>... <image and command>: runs gruntled on a repo on a volume, like docs/cli.md says.
in_repo() {
  docker run --rm --name "${prefix}after" --tmpfs /scratch --volume "${prefix}repo:/repo" "$@" 2>&1
}

# Something kills the container during an apply. Scratch is gone then, and there is no errored.tfstate.
docker run --detach --name "${prefix}killed" --tmpfs /scratch --volume "${prefix}repo:/repo" --workdir /repo --entrypoint bash "${prefix}level1" -euc '
  cp -R /test/project/. /repo
  /test/scenario.sh slow-apply /repo
  git -C /repo init --quiet
  git -C /repo add .
  git -C /repo -c user.name=test -c user.email=test@example.invalid commit --quiet --message=test
  exec gruntled apply' >/dev/null
until docker exec "${prefix}killed" test -e /repo/infrastructure/database/slow-started 2>/dev/null; do
  if [[ $(docker inspect --format '{{.State.Running}}' "${prefix}killed") != true ]]; then
    echo "FAIL: the apply ended too early: $(docker logs "${prefix}killed" 2>&1)" >&2
    exit 1
  fi
  sleep 0.2
done
docker kill "${prefix}killed" >/dev/null
if output=$(in_repo "${prefix}image" apply) || [[ $output != *"applies are blocked"* ]]; then
  echo "FAIL: a killed container must block the next apply, got: $output" >&2
  exit 1
fi
output=$(in_repo --entrypoint git "${prefix}image" -c safe.directory=/repo -C /repo status --porcelain)
if [[ -n $output ]]; then
  echo "FAIL: git sees the block or other files of the apply: $output" >&2
  exit 1
fi
if ! output=$(in_repo "${prefix}image" unblock) || [[ $output != *"Applies can start again."* ]]; then
  echo "FAIL: unblock should clear the block of the killed container, got: $output" >&2
  exit 1
fi

docker run --init --name "${prefix}level1" --tmpfs /small:size=64m --env GRUNTLED_VERSION "${prefix}level1" -test.v "$@"
