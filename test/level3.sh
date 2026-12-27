#!/usr/bin/env bash
# Runs the level 3 tests: the real image as a server and as the private UI, next to a fake GitHub and encrypted state in a RustFS container.
# Builds the images first, and removes everything it created. Needs only Docker.
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, network, volumes and images. It must start with
# gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit runner second bound-first bound-second ui level3 rustfs network secrets data image

start_rustfs &
docker build --quiet --tag "${prefix}image" "$root" >/dev/null
docker build --quiet --tag "${prefix}level3" --target level3 "$root" >/dev/null
wait $!

# The tests play GitHub, own the secrets and look into the server's volume.
docker run --detach --init --name "${prefix}level3" --network "${prefix}network" --network-alias github \
  --tmpfs /small:size=20m --volume "${prefix}secrets:/secrets" --volume "${prefix}data:/data" "${s3_credentials[@]}" \
  "${prefix}level3" -test.v -test.run '^Test(Serve|FullVolume|FullResults|TimeLimit)$' >/dev/null
until docker exec "${prefix}level3" test -e /secrets/ready 2>/dev/null; do
  if [[ $(docker inspect --format '{{.State.Running}}' "${prefix}level3") != true ]]; then
    docker logs "${prefix}level3" >&2
    exit 1
  fi
  sleep 1
done
# start_runner <name>: starts a server on the shared volume.
start_runner() {
  docker run --detach --name "$prefix$1" --network "${prefix}network" --network-alias runner --tmpfs /scratch \
    --health-cmd "gruntled health serve" --health-interval 2s \
    --volume "${prefix}secrets:/secrets:ro" --volume "${prefix}data:/data" \
    --env GRUNTLED_REPO=example/infrastructure --env GRUNTLED_GITHUB_APP_ID=12345 \
    --env GRUNTLED_GITHUB_API_URL=http://github:8080 --env GRUNTLED_GIT_URL=http://github:8080/git/example/infrastructure.git \
    --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid --env GRUNTLED_POLL_INTERVAL=1s \
    "${prefix}image" serve >/dev/null
}
# wait_for_log <name> <text> [<times>]: waits until a server has printed something, once or more often.
wait_for_log() {
  local log
  for _ in {1..60}; do
    log=$(docker logs "$prefix$1" 2>&1)
    if [[ $(grep --count --fixed-strings "$2" <<<"$log") -ge ${3:-1} ]]; then
      return
    fi
    sleep 0.5
  done
  echo "FAIL: the server '$1' never printed '$2':" >&2
  docker logs "$prefix$1" >&2
  return 1
}
# wait_until_healthy <name>: waits until Docker's own health check of a container passes.
wait_until_healthy() {
  for _ in {1..60}; do
    if [[ $(docker inspect --format '{{.State.Health.Status}}' "$prefix$1") == healthy ]]; then
      return
    fi
    sleep 0.5
  done
  echo "FAIL: '$1' isn't healthy: $(docker inspect --format '{{json .State.Health}}' "$prefix$1")" >&2
  return 1
}
start_runner runner
wait_for_log runner "watching pull requests"
wait_until_healthy runner
if docker exec "${prefix}runner" gruntled health ui 2>/dev/null; then
  echo "FAIL: a UI that doesn't run is healthy" >&2
  exit 1
fi

# Another container can't see the first one's processes, but it must notice that the volume is in use.
start_runner second
wait_for_log second "another gruntled server is using GRUNTLED_STATE_DIR"
if [[ $(docker wait "${prefix}second") != 1 ]]; then
  echo "FAIL: the second server on the same volume didn't exit with 1" >&2
  exit 1
fi

# It gets the results read-only and nothing else: no secrets, no capabilities and no other directory it could write to.
docker run --detach --name "${prefix}ui" --network "${prefix}network" --network-alias ui --read-only --cap-drop ALL \
  --health-cmd "gruntled health ui" --health-interval 2s \
  --mount "type=volume,source=${prefix}data,target=/data/results,volume-subpath=results,readonly" \
  --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid "${prefix}image" ui >/dev/null
wait_until_healthy ui

docker logs --follow "${prefix}level3" 2>&1
failed=$(docker wait "${prefix}level3")
wait_until_healthy runner || failed=1
wait_until_healthy ui || failed=1
# The variables are for the shell in the container.
# shellcheck disable=SC2016
if ! docker exec "${prefix}ui" sh -c '[ ! -e /secrets ] && [ "$(ls /data)" = results ] && [ -e /data/results/status.json ] &&
  ! touch /data/results/new 2>/dev/null && ! env | grep -E "AWS|TF_|SECRET|APP_ID"'; then
  echo "FAIL: the UI can write to the results or see something else" >&2
  failed=1
fi
docker stop "${prefix}ui" >/dev/null
ui_log=$(docker logs "${prefix}ui" 2>&1)
if [[ $(docker inspect --format '{{.State.ExitCode}}' "${prefix}ui") != 0 || $ui_log == *level=WARN* || $ui_log == *level=ERROR* ||
  $ui_log != *"serving the private UI"* ]]; then
  echo "FAIL: the UI didn't run and stop normally: $ui_log" >&2
  failed=1
fi
# Docker may be running the health check right now.
processes=$(docker top "${prefix}runner" | tail -n +2 | grep --invert-match "gruntled health serve")
if [[ $(wc -l <<<"$processes") -ne 1 ]]; then
  echo "FAIL: plans left processes behind: $processes" >&2
  failed=1
fi
# Nothing tells gruntled unblock where the server keeps its blocks.
docker exec "${prefix}runner" sh -c 'mkdir -p /data/state/blocked && echo "{\"schema\": 1, \"dir\": \"/data/work\", \"checkout\": \"any\"}" >/data/state/blocked/test.json'
if ! output=$(docker exec "${prefix}runner" gruntled unblock 2>&1) || [[ $output != *"Applies can start again."* ]]; then
  echo "FAIL: unblock didn't find the server's block: $output" >&2
  failed=1
fi
docker stop "${prefix}runner" >/dev/null
log=$(docker logs "${prefix}runner" 2>&1)
if [[ $(docker inspect --format '{{.State.ExitCode}}' "${prefix}runner") != 0 ]]; then
  echo "FAIL: the server didn't stop normally" >&2
  failed=1
fi
if [[ $log != *"posted the check"* ]]; then
  echo "FAIL: the server's log doesn't mention a check" >&2
  failed=1
fi
for private in FAKE-SENSITIVE-MARKER "fails to plan on purpose" terraform_data random_ gruntled-test-fake-secret; do
  if [[ $log$ui_log == *"$private"* ]]; then
    echo "FAIL: a container's log contains '$private'" >&2
    failed=1
  fi
done
if [[ $failed != 0 ]]; then
  # The tests use nothing real, so the whole log can be shown.
  echo "$log" >&2
  exit 1
fi

# A server that is killed must not keep the next one from starting.
docker start "${prefix}runner" >/dev/null
wait_for_log runner "watching pull requests" 2
docker kill "${prefix}runner" >/dev/null
docker start "${prefix}second" >/dev/null
wait_for_log second "watching pull requests"
docker stop "${prefix}second" >/dev/null
if [[ $(docker inspect --format '{{.State.ExitCode}}' "${prefix}second") != 0 ]]; then
  echo "FAIL: the server didn't start and stop normally after another was killed" >&2
  exit 1
fi

# A directory of the host. Docker Desktop lets both containers lock the same file there, so both must refuse to start.
# Anywhere else, only the second one may.
host=$(mktemp -d "${TMPDIR:-/tmp}/${prefix}XXXXXX")
# The containers go first, or one could still create the file.
trap 'cleanup; rm -f "$host/runner.lock"; rmdir "$host"' EXIT
bound_runner() {
  docker run --detach --name "$prefix$1" --user "$(id -u):$(id -g)" --volume "$host:/state" \
    --env GRUNTLED_STATE_DIR=/state --env GRUNTLED_WORK_DIR=/tmp/work \
    --env GRUNTLED_REPO=example/infrastructure --env GRUNTLED_GITHUB_APP_ID=12345 \
    --env GRUNTLED_GITHUB_API_URL=http://127.0.0.1:1 --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid \
    "${prefix}image" serve >/dev/null
}
bound_runner bound-first
if [[ $(docker info --format '{{.OperatingSystem}}') == "Docker Desktop" ]]; then
  wait_for_log bound-first "Use a named volume"
else
  wait_for_log bound-first "watching pull requests"
  bound_runner bound-second
  wait_for_log bound-second "another gruntled server is using GRUNTLED_STATE_DIR"
fi
