#!/usr/bin/env bash
# Runs the level 3 tests: the real image as a server and as the private UI, next to a fake GitHub and encrypted state in a RustFS container.
# Builds the images first, and removes everything it created. Needs only Docker.
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, network, volumes and images. It must start with
# gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit runner ui level3 rustfs network secrets data image

start_rustfs &
docker build --quiet --tag "${prefix}image" "$root" >/dev/null
docker build --quiet --tag "${prefix}level3" --target level3 "$root" >/dev/null
wait $!

# The tests play GitHub, own the secrets and look into the server's volume.
docker run --detach --init --name "${prefix}level3" --network "${prefix}network" --network-alias github \
  --tmpfs /small:size=20m --volume "${prefix}secrets:/secrets" --volume "${prefix}data:/data" "${s3_credentials[@]}" \
  "${prefix}level3" -test.v -test.run '^Test(Serve|FullVolume)$' >/dev/null
until docker exec "${prefix}level3" test -e /secrets/ready 2>/dev/null; do
  if [[ $(docker inspect --format '{{.State.Running}}' "${prefix}level3") != true ]]; then
    docker logs "${prefix}level3" >&2
    exit 1
  fi
  sleep 1
done
docker run --detach --name "${prefix}runner" --network "${prefix}network" --tmpfs /scratch \
  --volume "${prefix}secrets:/secrets:ro" --volume "${prefix}data:/data" \
  --env GRUNTLED_REPO=example/infrastructure --env GRUNTLED_GITHUB_APP_ID=12345 \
  --env GRUNTLED_GITHUB_API_URL=http://github:8080 --env GRUNTLED_GIT_URL=http://github:8080/git/example/infrastructure.git \
  --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid --env GRUNTLED_POLL_INTERVAL=1s \
  "${prefix}image" serve >/dev/null

# It gets the results read-only and nothing else: no secrets, no capabilities and no other directory it could write to.
docker run --detach --name "${prefix}ui" --network "${prefix}network" --network-alias ui --read-only --cap-drop ALL \
  --mount "type=volume,source=${prefix}data,target=/data/results,volume-subpath=results,readonly" \
  --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid "${prefix}image" ui >/dev/null

docker logs --follow "${prefix}level3" 2>&1
failed=$(docker wait "${prefix}level3")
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
