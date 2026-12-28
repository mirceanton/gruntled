#!/usr/bin/env bash
# Runs the Docker Compose example with an image that it builds, next to a fake GitHub and encrypted state in a RustFS container. First as it is,
# then with applies turned on, as the docs say. Removes everything it created. Needs only Docker, with Docker Compose.
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, networks, volume and images. It must start with
# gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
docs=$root/docs/deployment.md
project=${prefix}example
remove_on_exit example-server example-ui-1 example-prepare-1 compose rustfs example_default network example_data image level3
dir=$(mktemp -d "${TMPDIR:-/tmp}/${prefix}XXXXXX")
trap 'cleanup; rm -rf "$dir"' EXIT
cd "$dir"

start_rustfs &
docker build --quiet --tag "${prefix}image" "$root" >/dev/null
docker build --quiet --tag "${prefix}level3" --target level3 "$root" >/dev/null
wait $!
docker run --detach --init --name "${prefix}compose" --memory 4g --network "${prefix}network" --network-alias github \
  --tmpfs /turns --tmpfs /secrets "${s3_credentials[@]}" "${prefix}level3" -test.v -test.run '^TestCompose$' >/dev/null

fail() {
  echo "FAIL: $1" >&2
  # The tests use nothing real, so all of it can be shown.
  docker logs "${prefix}compose" >&2 || true
  docker logs "${prefix}example-server" >&2 || true
  exit 1
}
# wait_for <what> <seconds> <command>...: waits until a command succeeds.
wait_for() {
  local end=$((SECONDS + $2))
  until "${@:3}" >/dev/null 2>&1; do
    if [[ $(docker inspect --format '{{.State.Running}}' "${prefix}compose") != true ]]; then
      fail "the tests ended before there was $1"
    fi
    if ((SECONDS > end)); then
      fail "there was never $1"
    fi
    sleep 0.5
  done
}
is_healthy() { [[ $(docker inspect --format '{{.State.Health.Status}}' "${prefix}example-$1") == healthy ]]; }
logged() { [[ $(docker logs "${prefix}example-server" 2>&1) == *"$1"* ]]; }
# turn <name>: waits until the tests ask for something. done_with <name> tells them that it is done.
turn() { wait_for "a turn to $1" 600 docker exec "${prefix}compose" test -e "/turns/$1"; }
done_with() { docker exec "${prefix}compose" touch "/turns/$1-done"; }

# The directory is as in the docs, with the secrets that the tests have made.
wait_for "a set of secrets" 120 docker exec "${prefix}compose" test -e /secrets/ready
eval "$(documented "$docs" '## Before you start' 1)"
for secret in app/private-key.pem terragrunt/AWS_ACCESS_KEY_ID terragrunt/AWS_SECRET_ACCESS_KEY terragrunt/TF_ENCRYPTION; do
  (umask 077 && docker exec "${prefix}compose" cat "/secrets/$secret" >"secrets/$secret")
done
# Port 8080 can be taken on this machine, so Docker chooses another. That is the only change in the file.
sed 's/"127\.0\.0\.1:8080:8080"/"127.0.0.1:0:8080"/' "$root/examples/compose.yaml" >compose.yaml
if [[ $(diff "$root/examples/compose.yaml" compose.yaml | grep --count '^>') != 1 ]]; then
  fail "the example doesn't publish the UI on 127.0.0.1:8080 any more"
fi
# What makes it use this image, the fake GitHub and names with the prefix. Everything else is up to the example.
cat >test.yaml <<END
services:
  prepare: { image: "${prefix}image" }
  ui: { image: "${prefix}image" }
  server:
    image: ${prefix}image
    container_name: ${prefix}example-server
    environment:
      GRUNTLED_REPO: example/infrastructure
      GRUNTLED_GITHUB_API_URL: http://github:8080
      GRUNTLED_GIT_URL: http://github:8080/git/example/infrastructure.git
      GRUNTLED_POLL_INTERVAL: 1s
    networks: [default, github]
networks:
  github: { name: "${prefix}network", external: true }
END
export COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=compose.yaml:test.yaml
up=$(documented "$docs" '## Docker Compose' 1)
eval "$up"

wait_for "a healthy server" 120 is_healthy server
wait_for "a healthy UI" 120 is_healthy ui-1
# No port of the project is published on another address than 127.0.0.1, and only the UI has one.
published=$(docker inspect --format '{{range $port, $on := .HostConfig.PortBindings}}{{range $on}}{{$.Name}} {{.HostIp}} {{$port}}{{println}}{{end}}{{end}}' \
  "${prefix}example-server" "${prefix}example-ui-1" | grep .)
if [[ $published != "/${prefix}example-ui-1 127.0.0.1 8080/tcp" ]]; then
  fail "the wrong ports are published: $published"
fi
address=$(docker compose port ui 8080)
if [[ $address != 127.0.0.1:* || $(curl --silent --fail "http://localhost:${address##*:}/") != *"<title>"* ]]; then
  fail "the UI doesn't answer on $address"
fi
own=$({ hostname -I || ipconfig getifaddr en0; } 2>/dev/null | awk '{ print $1; exit }') || true
if [[ -n $own ]] && curl --silent --max-time 5 "http://$own:${address##*:}/healthz" >/dev/null; then
  fail "the UI answers on this machine's own address too"
fi
if [[ $(docker exec "${prefix}example-ui-1" sh -c 'ls -A /data /secrets 2>/dev/null; touch /data/results/new 2>/dev/null && echo written') != $'/data:\nresults' ]]; then
  fail "the UI has more than the results, read-only"
fi
if [[ $(docker inspect --format '{{.HostConfig.CapDrop}} {{.HostConfig.ReadonlyRootfs}}' "${prefix}example-ui-1") != "[ALL] true" ]]; then
  fail "the UI has capabilities, or can write to its container"
fi
if ! docker exec "${prefix}example-server" grep --quiet '^tmpfs /scratch tmpfs ' /proc/mounts; then
  fail "the plan files aren't in memory"
fi
if docker exec "${prefix}example-server" touch /secrets/terragrunt/new 2>/dev/null; then
  fail "the server can write to its secrets"
fi
if [[ $(docker logs "${prefix}example-ui-1" 2>&1) == *level=WARN* ]]; then
  fail "the UI warns about something: $(docker logs "${prefix}example-ui-1" 2>&1)"
fi
if [[ $(docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' "${prefix}example-server" "${prefix}example-ui-1" | sort --unique) != unless-stopped ]]; then
  fail "a container isn't started again after a crash"
fi
if docker compose up --detach --scale server=2 >/dev/null 2>&1; then
  fail "Compose can start two servers"
fi

turn turn-on
# Turned on like in the docs.
setting=$(sed -nE '/^## Turning on applies/,/^## When/ s/^ *(GRUNTLED_APPLY_ON_PUSH: .*)$/\1/p' "$docs")
awk -v setting="$setting" '{ print } /^      GRUNTLED_REPO:/ { print "      " setting; found++ } END { exit found != 1 }' compose.yaml >applying.yaml
mv applying.yaml compose.yaml
eval "$up"
# The first start applies nothing and checks for drift. What is pushed after that is applied.
wait_for "a first start" 120 logged "nothing is applied until the next change"
wait_for "a drift check" 120 logged "checked for drift"
wait_for "a healthy server" 120 is_healthy server
done_with turn-on

turn stop
before=$SECONDS
docker compose stop server
took=$((SECONDS - before))
state=$(docker inspect --format '{{.State.ExitCode}} {{.State.OOMKilled}}' "${prefix}example-server")
# It finished an apply that takes longer than Docker's usual 10 seconds.
if [[ $state != "0 false" ]] || ((took <= 10)) || ! logged "the server finishes the apply that is running before it stops" || logged "is almost over"; then
  fail "the server didn't stop cleanly, but with $state after $took seconds"
fi
if [[ $(docker inspect --format '{{.Config.StopTimeout}}' "${prefix}example-server") != 960 ]]; then
  fail "the server doesn't get 16 minutes to stop"
fi
eval "$up"
done_with stop

turn recover
if output=$(docker exec "${prefix}example-server" gruntled unblock 2>&1); then
  fail "unblock ignored the unsaved state: $output"
fi
# The docs say that these are the commands of the README, with the name of the container.
if [[ $(documented "$docs" '## When applies are blocked' 1) != "kubectl exec -it deployment/gruntled --container serve -- sh" ]] ||
  ! grep --quiet "container_name: gruntled$" compose.yaml; then
  fail "the docs or the example have another way into the container"
fi
commands=$(recovery database)
if ! output=$(docker exec --interactive "${prefix}example-server" sh -e 2>&1 <<<"$commands") || [[ $output != *"Applies can start again."* ]]; then
  fail "the README's recovery doesn't work with the example: $output"
fi
# The next commit is applied without the providers that were there.
eval "$(documented "$docs" '### Deleting old providers' 1)"
wait_for "a healthy server" 120 is_healthy server
done_with recover

docker logs --follow "${prefix}compose" 2>&1
if [[ $(docker wait "${prefix}compose") != 0 ]]; then
  fail "the example didn't pass the tests"
fi
docker compose down
if ! docker volume inspect "${prefix}example_data" >/dev/null; then
  fail "docker compose down deleted the volume"
fi
echo "The example passed."
