#!/usr/bin/env bash
# Runs the level 3 tests: the real image as a server and as the private UI, next to a fake GitHub and encrypted state in a RustFS container.
# Builds the images first, and removes everything it created. Needs only Docker.
# Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, network, volumes and images. It must start with
# gruntled-test-.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit runner second bound-first bound-second ui level3 crashing crashes rustfs network network2 secrets secrets2 data data2 downloads killed network3 secrets3 data3 filled small network4 secrets4 data4 tight tiny network5 secrets5 data5 applies applying applying-ui network6 secrets6 data6 stops stopping hurried network7 secrets7 data7 schedules scheduled scheduled-often scheduled-again scheduled-ui network8 secrets8 data8 schedule-stops timed-rare timed-often network9 secrets9 data9 limit-stops limited network10 secrets10 data10 image

start_rustfs &
docker build --quiet --tag "${prefix}image" "$root" >/dev/null
docker build --quiet --tag "${prefix}level3" --target level3 "$root" >/dev/null
wait $!

# The tests play GitHub, own the secrets and look into the server's volume.
# start_tests <name> <number> <tests>: starts some of them. Each number has a volume, secrets and a network of its own.
start_tests() {
  docker run --detach --init --name "$prefix$1" --memory 4g --network "${prefix}network$2" --network-alias github \
    --tmpfs /small:size=20m --volume "${prefix}secrets$2:/secrets" --volume "${prefix}data$2:/data" "${s3_credentials[@]}" \
    "${prefix}level3" -test.v -test.run "^Test($3)\$" >/dev/null
  # The server can start once this file is there.
  wait_for_file "$1" /secrets/ready
}
# wait_for_file <name> <path> [<server>]: waits until the tests in a container have created a file. It fails if they or the server end first,
# and then prints both logs.
wait_for_file() {
  until docker exec "$prefix$1" test -e "$2" 2>/dev/null; do
    if [[ $(docker inspect --format '{{.State.Running}}' "$prefix$1") != true ||
      -n ${3:-} && $(docker inspect --format '{{.State.Running}}' "$prefix$3") != true ]]; then
      docker logs "$prefix$1" >&2
      if [[ -n ${3:-} ]]; then
        echo "FAIL: the tests '$1' or their server '$3' ended before there was $2. The server's log:" >&2
        docker logs "$prefix$3" >&2
      fi
      return 1
    fi
    sleep 1
  done
}
start_tests level3 "" 'Serve|FullVolume|FullResults|TimeLimit'
# start_runner <name> [<number> <option>...]: starts a server for the tests with that number, with more options for Docker.
start_runner() {
  docker run --detach --name "$prefix$1" --network "${prefix}network${2:-}" --network-alias runner --tmpfs /scratch \
    --health-cmd "gruntled health serve" --health-interval 2s \
    --volume "${prefix}secrets${2:-}:/secrets:ro" --volume "${prefix}data${2:-}:/data" \
    --env GRUNTLED_REPO=example/infrastructure --env GRUNTLED_GITHUB_APP_ID=12345 \
    --env GRUNTLED_GITHUB_API_URL=http://github:8080 --env GRUNTLED_GIT_URL=http://github:8080/git/example/infrastructure.git \
    --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid --env GRUNTLED_POLL_INTERVAL=1s \
    --env 'GRUNTLED_INFRA_PATHS=root.hcl,modules/**' "${@:3}" \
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
# The tests have left two unsaved states. Nothing tells gruntled unblock where the server keeps its blocks.
if output=$(docker exec "${prefix}runner" gruntled unblock 2>&1) || [[ $output != *"there is still a file with an unsaved state"* ]]; then
  echo "FAIL: unblock ignored the unsaved states: $output" >&2
  failed=1
fi
docker exec "${prefix}runner" find /data/work -name errored.tfstate -delete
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
for part in check comment; do
  if [[ $log != *"posted the $part"* ]]; then
    echo "FAIL: the server's log doesn't mention a $part" >&2
    failed=1
  fi
done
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

# A pull request that crashes the server gets a few attempts, and the others are planned in between. The memory is a small part
# of what the links in one of them would need.
docker network create "${prefix}network2" >/dev/null
docker network connect --alias rustfs "${prefix}network2" "${prefix}rustfs"
start_tests crashes 2 Attempts
start_runner crashing 2 --memory 2g --memory-swap 2g --env 'GRUNTLED_INFRA_PATHS=root.hcl,modules/**,shared/**'
for attempt in {1..5}; do
  wait_for_file crashes "/data/kill-$attempt"
  docker kill --signal KILL "${prefix}crashing" >/dev/null
  docker start "${prefix}crashing" >/dev/null
done
docker logs --follow "${prefix}crashes" 2>&1
if [[ $(docker wait "${prefix}crashes") != 0 || $(docker inspect --format '{{.State.Running}} {{.RestartCount}}' "${prefix}crashing") != "true 0" ]]; then
  echo "FAIL: a pull request that crashes the server wasn't dealt with:" >&2
  docker logs "${prefix}crashing" >&2
  exit 1
fi
# It must not try again after a restart either.
planned=$(docker logs "${prefix}crashing" 2>&1 | grep --count 'msg=planning pr=1 ')
docker restart "${prefix}crashing" >/dev/null
wait_for_log crashing "watching pull requests" 7
sleep 3
if [[ $planned != 5 || $(docker logs "${prefix}crashing" 2>&1 | grep --count 'msg=planning pr=1 ') != 5 ]]; then
  echo "FAIL: a pull request that crashes the server didn't get 5 attempts, but $planned" >&2
  exit 1
fi
docker stop "${prefix}crashing" >/dev/null

# expect_tests <name> <server>: waits for the tests in a container. The server must still run, without a restart.
expect_tests() {
  # The tests would wait long for a server that is dead.
  while [[ $(docker inspect --format '{{.State.Running}}' "$prefix$1") == true ]]; do
    if [[ $(docker inspect --format '{{.State.Running}}' "$prefix$2") != true ]]; then
      echo "FAIL: the server '$2' ended during the tests '$1': $(docker inspect --format '{{json .State}}' "$prefix$2")" >&2
      docker logs "$prefix$1" >&2
      docker logs "$prefix$2" >&2
      return 1
    fi
    sleep 1
  done
  docker logs "$prefix$1" 2>&1
  if [[ $(docker wait "$prefix$1") != 0 || $(docker inspect --format '{{.State.Running}} {{.RestartCount}}' "$prefix$2") != "true 0" ]]; then
    echo "FAIL: the server '$2' didn't pass the tests '$1':" >&2
    docker logs "$prefix$2" >&2
    return 1
  fi
  docker stop "$prefix$2" >/dev/null
}
# A commit that the server can't download, because the kernel kills git for its memory, and an outage.
docker network create "${prefix}network3" >/dev/null
docker network connect --alias rustfs "${prefix}network3" "${prefix}rustfs"
start_tests downloads 3 Downloads
start_runner killed 3 --memory 450m --memory-swap 450m --env GRUNTLED_POLL_INTERVAL=200ms
wait_for_file downloads /data/downloaded killed
# git that was killed must not stay as a zombie, because gruntled is the first process of its container.
# docker top doesn't show those.
zombies=$(docker exec "${prefix}killed" sh -c "cat /proc/[0-9]*/stat 2>/dev/null || true" | grep ') Z ' || true)
if [[ -n $zombies ]]; then
  echo "FAIL: the server left zombies behind: $zombies" >&2
  exit 1
fi
docker exec "${prefix}downloads" touch /data/checked
expect_tests downloads killed

# A pull request that fills the volume with everything on it.
docker network create "${prefix}network4" >/dev/null
docker network connect --alias rustfs "${prefix}network4" "${prefix}rustfs"
docker volume create --opt type=tmpfs --opt device=tmpfs --opt o=size=300m "${prefix}data4" >/dev/null
start_tests filled 4 FilledVolume
start_runner small 4 --memory 2g --memory-swap 2g --env GRUNTLED_POLL_INTERVAL=200ms
expect_tests filled small

# A pull request whose objects leave no space for main, and one that prints without end.
docker network create "${prefix}network5" >/dev/null
docker network connect --alias rustfs "${prefix}network5" "${prefix}rustfs"
docker volume create --opt type=tmpfs --opt device=tmpfs --opt o=size=64m "${prefix}data5" >/dev/null
start_tests tight 5 SmallVolume
start_runner tiny 5 --memory 2g --memory-swap 2g --env GRUNTLED_POLL_INTERVAL=200ms
expect_tests tight tiny

# expect_stop <name>: fails unless a server has stopped normally.
expect_stop() {
  if [[ $(docker inspect --format '{{.State.Running}} {{.State.ExitCode}}' "$prefix$1") != "false 0" ]]; then
    echo "FAIL: the server '$1' didn't stop normally:" >&2
    docker logs "$prefix$1" >&2
    return 1
  fi
}

# The scenarios with schedules mostly wait for the next minute, so they run in the background, next to the others.
# start_scheduled <name> <schedule>: starts a server that applies then, checks for drift every minute and has an issue about it.
start_scheduled() {
  start_runner "$1" 8 --memory 2g --memory-swap 2g --env "GRUNTLED_APPLY_SCHEDULE=$2" \
    --env 'GRUNTLED_DRIFT_SCHEDULE=* * * * *' --env GRUNTLED_DRIFT_ISSUE=true \
    --env GRUNTLED_HEARTBEAT_URL=http://github:9200/ping/fake-heartbeat-token
}
# replace_scheduled <name> <new name> <schedule> <file>: replaces a server, and tells the tests once the new one is healthy.
replace_scheduled() {
  docker stop "$prefix$1" >/dev/null
  start_scheduled "$2" "$3"
  wait_until_healthy "$2"
  docker exec "${prefix}schedules" touch "$4"
}
# run_schedules: an apply without a push, and drift checks with an issue about their result.
run_schedules() {
  local log name private
  docker network create "${prefix}network8" >/dev/null
  docker network connect --alias rustfs "${prefix}network8" "${prefix}rustfs"
  start_tests schedules 8 Schedules
  # Every part takes as long as it needs, so a slow machine misses nothing. The first and the last server only apply on a leap day.
  start_scheduled scheduled '0 0 29 2 *'
  docker run --detach --name "${prefix}scheduled-ui" --memory 512m --network "${prefix}network8" --network-alias ui --read-only --cap-drop ALL \
    --mount "type=volume,source=${prefix}data8,target=/data/results,volume-subpath=results,readonly" \
    --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid "${prefix}image" ui >/dev/null
  wait_for_file schedules /data/unapplied scheduled
  replace_scheduled scheduled scheduled-often '*/3 * * * *' /data/often
  wait_for_file schedules /data/applied scheduled-often
  replace_scheduled scheduled-often scheduled-again '0 0 29 2 *' /data/again
  expect_tests schedules scheduled-again
  log=$(for name in scheduled scheduled-often scheduled-again; do docker logs "$prefix$name" 2>&1; done)
  for private in FAKE-SENSITIVE-MARKER terraform_data gruntled-test-fake-secret fake-heartbeat-token; do
    if [[ $log == *"$private"* ]]; then
      echo "FAIL: the log of a server with schedules contains '$private'" >&2
      exit 1
    fi
  done
}
run_schedules &
schedules=$!

# start_timed <name> <schedule>: starts a server that only applies then, or starts it again.
start_timed() {
  if docker inspect "$prefix$1" >/dev/null 2>&1; then
    docker start "$prefix$1" >/dev/null
    return
  fi
  start_runner "$1" 9 --memory 2g --memory-swap 2g --env "GRUNTLED_APPLY_SCHEDULE=$2" --env GRUNTLED_RETRY_INITIAL_BACKOFF=1s \
    --env GRUNTLED_SHUTDOWN_TIMEOUT=20s --env 'GRUNTLED_DRIFT_SCHEDULE=0 0 29 2 *'
}
rare() { start_timed timed-rare '0 0 29 2 *'; }
often() { start_timed timed-often '* * * * *'; }
# turn <file> <command>...: does something once the tests have asked for it, and tells them that it is done.
turn() {
  wait_for_file schedule-stops "/data/$1"
  "${@:2}"
  docker exec "${prefix}schedule-stops" touch "/data/$1-done"
}
stop_timed() {
  docker stop --time 20 "${prefix}timed-$1" >/dev/null
  expect_stop "timed-$1"
}
kill_timed() { docker kill "${prefix}timed-$1" >/dev/null; }
swap_to_often() {
  stop_timed rare
  often
}
unblock_timed() {
  docker exec "${prefix}timed-rare" gruntled unblock >/dev/null
  swap_to_often
}
# run_schedule_stops: servers that are stopped or killed during a drift check and during scheduled applies. Whatever has to be done again is up to
# one whose own schedule never comes.
run_schedule_stops() {
  docker network create "${prefix}network9" >/dev/null
  docker network connect --alias rustfs "${prefix}network9" "${prefix}rustfs"
  start_tests schedule-stops 9 ScheduleStops
  turn begin rare
  turn drift-kill kill_timed rare
  turn drift-killed rare
  turn drift-stop stop_timed rare
  turn drift-stopped rare
  turn plan swap_to_often
  turn plan-kill kill_timed often
  turn plan-killed rare
  turn apply swap_to_often
  turn apply-stop stop_timed often
  turn apply-stopped rare
  turn lose swap_to_often
  turn lose-kill kill_timed often
  turn lose-killed rare
  turn unblock unblock_timed
  expect_tests schedule-stops timed-often
  wait_for_log timed-often "the scheduled apply is skipped"
}
run_schedule_stops &
schedule_stops=$!

# run_limit_stops: a server that is stopped while an apply that has reached the time limit still can't save its state, without a hook in the
# repo and with one.
run_limit_stops() {
  local round=0 repo stop
  docker network create "${prefix}network10" >/dev/null
  docker network connect --alias rustfs "${prefix}network10" "${prefix}rustfs"
  start_tests limit-stops 10 LimitStops
  start_runner limited 10 --memory 2g --memory-swap 2g --env GRUNTLED_APPLY_ON_PUSH=true --env GRUNTLED_RETRY_INITIAL_BACKOFF=1s \
    --env GRUNTLED_RUN_TIMEOUT=60s --env GRUNTLED_SHUTDOWN_TIMEOUT=10s
  for repo in plain hooked; do
    wait_for_file limit-stops "/data/$repo-held" limited
    docker stop --time 60 "${prefix}limited" >/dev/null &
    stop=$!
    wait_for_log limited "GRUNTLED_SHUTDOWN_TIMEOUT is almost over" $((++round))
    sleep 2
    docker exec "${prefix}limit-stops" touch "/data/$repo-release"
    wait "$stop"
    expect_stop limited
    docker start "${prefix}limited" >/dev/null
    docker exec "${prefix}limit-stops" touch "/data/$repo-restarted"
  done
  expect_tests limit-stops limited
}
run_limit_stops &
limit_stops=$!

# Applies during which the server is stopped or killed.
docker network create "${prefix}network7" >/dev/null
docker network connect --alias rustfs "${prefix}network7" "${prefix}rustfs"
start_tests stops 7 Stops
# A crash or an interrupt doesn't use up the only attempt. After one that has failed, nothing takes a lock any more.
start_stopping() {
  start_runner "$1" 7 --memory 2g --memory-swap 2g --env GRUNTLED_APPLY_ON_PUSH=true --env GRUNTLED_RETRY_INITIAL_BACKOFF=1s \
    --env GRUNTLED_RETRY_MAX_ATTEMPTS=1 "${@:2}"
}
start_stopping stopping
wait_for_file stops /data/stop-started stopping
docker stop --time 120 "${prefix}stopping" >/dev/null &
stop=$!
wait_for_log stopping "the server finishes the apply that is running before it stops"
sleep 2
docker exec "${prefix}stops" touch /data/stop-finish
wait "$stop"
expect_stop stopping

start_stopping hurried --env GRUNTLED_SHUTDOWN_TIMEOUT=20s
wait_for_file stops /data/hurry-started hurried
docker stop --time 20 "${prefix}hurried" >/dev/null
expect_stop hurried
wait_for_log hurried "GRUNTLED_SHUTDOWN_TIMEOUT is almost over"
docker exec "${prefix}stops" touch /data/hurried
wait_for_file stops /data/state-checked

docker start "${prefix}stopping" >/dev/null
wait_for_file stops /data/locked stopping
docker kill "${prefix}stopping" >/dev/null
docker exec "${prefix}stops" touch /data/killed
wait_for_file stops /data/restart
docker start "${prefix}stopping" >/dev/null
for hook in hook-plan hook-apply hook-killed; do
  wait_for_file stops "/data/$hook" stopping
  if [[ $hook != hook-killed ]]; then
    docker kill "${prefix}stopping" >/dev/null
    docker start "${prefix}stopping" >/dev/null
  fi
  # Until the server has found out what happened, it is too early for this.
  until docker exec "${prefix}stops" grep -q '"gave_up": true' /data/state/last-applied.json; do sleep 0.5; done
  if ! output=$(docker exec "${prefix}stopping" gruntled unblock 2>&1); then
    echo "FAIL: unblock didn't clear the block after $hook: $output" >&2
    exit 1
  fi
  docker exec "${prefix}stops" touch "/data/$hook-unblocked"
done
# The server that interrupts an apply after 10 seconds takes over for a while.
wait_for_file stops /data/swap stopping
docker stop --time 120 "${prefix}stopping" >/dev/null
docker start "${prefix}hurried" >/dev/null
docker exec "${prefix}stops" touch /data/swapped
wait_for_file stops /data/asking hurried
docker stop --time 20 "${prefix}hurried" >/dev/null
expect_stop hurried
docker exec "${prefix}stops" touch /data/asked
wait_for_file stops /data/ask-again
docker start "${prefix}hurried" >/dev/null
wait_for_file stops /data/hook-hidden hurried
docker stop --time 20 "${prefix}hurried" >/dev/null
docker start "${prefix}stopping" >/dev/null
wait_for_file stops /data/locked-again stopping
docker kill "${prefix}stopping" >/dev/null
docker exec "${prefix}stops" touch /data/killed-again
wait_for_file stops /data/restart-again
docker start "${prefix}stopping" >/dev/null
# The rest takes over 5 minutes, because OpenTofu waits that long for a lock. It goes on during the next tests.

# readme <text> <n>: prints the nth block of commands after the line with that text in the README. The heading after that ends the search.
readme() {
  awk -v text="$1" -v n="$2" 'index($0, text) { on = 1; next } !on { next } /^##/ { exit }
    /^ *```sh$/ { block++; inside = 1; next } /^ *```$/ { inside = 0; next } inside && block == n { sub(/^ {4}/, ""); print }' "$root/README.md"
}

# Applies: a first start, a push, a state that can't be saved, and everything after that until it is recovered.
docker network create "${prefix}network6" >/dev/null
docker network connect --alias rustfs "${prefix}network6" "${prefix}rustfs"
# It is small, because the tests fill it.
docker volume create --opt type=tmpfs --opt device=tmpfs --opt o=size=600m "${prefix}data6" >/dev/null
start_tests applies 6 Applies
start_runner applying 6 --memory 2g --memory-swap 2g --env GRUNTLED_APPLY_ON_PUSH=true
docker run --detach --name "${prefix}applying-ui" --memory 512m --network "${prefix}network6" --network-alias ui --read-only --cap-drop ALL \
  --mount "type=volume,source=${prefix}data6,target=/data/results,volume-subpath=results,readonly" \
  --env GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid "${prefix}image" ui >/dev/null
wait_for_file applies /data/unrecovered applying
if output=$(docker exec "${prefix}applying" gruntled unblock 2>&1) || [[ $output != *"there is still a file with an unsaved state"* ]]; then
  echo "FAIL: unblock ignored the unsaved state of an apply: $output" >&2
  exit 1
fi
# The failed apply couldn't release its lock either, so the first push fails and says how to go on.
# shellcheck disable=SC2016 # The container's shell expands these.
if ! output=$(docker exec --interactive "${prefix}applying" sh -e 2>&1 <<EOF
$(readme '### Recovering a state' 1)
unsaved=\$(find /data/work/apply -name errored.tfstate)
cd /data/work/apply/infrastructure/database
$(readme '### Recovering a state' 2 | sed 's|^file=.*|file=\$unsaved|')
if TG_NO_COLOR=true $(readme '### Recovering a state' 3) 2>"\$dir/error"; then echo "FAIL: the state wasn't locked"; exit 1; fi
terragrunt force-unlock -force "\$(sed -nE 's/^.* ID: +([0-9a-f-]+)\$/\1/p' "\$dir/error" | head -n 1)"
$(readme '### Recovering a state' 3)
# The server deletes the checkout as soon as applies aren't blocked any more.
touch /data/recovered
until [ -e /data/compared ]; do sleep 0.1; done
$(readme '### Recovering a state' 4)
EOF
) || [[ $output != *"Applies can start again."*"doesn't apply that commit again"* ]]; then
  echo "FAIL: the README's recovery doesn't work in the server's container: $output" >&2
  exit 1
fi
wait_for_file applies /data/killable applying
docker kill "${prefix}applying" >/dev/null
docker exec "${prefix}applies" touch /data/killed
wait_for_file applies /data/down
docker start "${prefix}applying" >/dev/null
wait_for_log applying "GitHub is unavailable"
if ! output=$(docker exec "${prefix}applying" gruntled unblock 2>&1); then
  echo "FAIL: unblock didn't clear the block of an apply that was killed: $output" >&2
  exit 1
fi
docker exec "${prefix}applies" touch /data/unblocked
expect_tests applies applying
log=$(docker logs "${prefix}applying" 2>&1)
for private in FAKE-SENSITIVE-MARKER terraform_data random_ gruntled-test-fake-secret errored.tfstate; do
  if [[ $log == *"$private"* ]]; then
    echo "FAIL: the log of a server that applies contains '$private'" >&2
    exit 1
  fi
done

# The end of the tests that began before those about applies. First, an operator removes the locks that the killed server left. What stands for a
# value is all that is replaced in the commands, and OpenTofu asks for a yes.
wait_for_file stops /data/locks-left stopping
locks=$(docker exec "${prefix}stops" cat /data/locks)
while read -r unit id commit repo <&3; do
  own="#### A checkout in the server's container"
  checkout=$(readme "$own" 1)
  if [[ $unit == database ]]; then
    # As if the server had deleted its clone. The operator has one of their own.
    send=$(readme "$own" 3)
    send=${send//<commit>/$commit}
    clone=$(mktemp -d "${TMPDIR:-/tmp}/${prefix}XXXXXX")
    docker cp --quiet "${prefix}stops:$repo/.git" "$clone/.git"
    sent=0
    (cd "$clone" && eval "${send//<container>/${prefix}stopping}") || sent=$?
    rm -rf "$clone"
    if [[ $sent != 0 ]]; then
      echo "FAIL: the README's commands don't send a checkout to the server's container" >&2
      exit 1
    fi
    checkout="$(readme "$own" 4)
$(tail -n +5 <<<"$checkout")"
  fi
  commands="$(readme '### Recovering a state' 1)
$checkout
$(readme 'you often have to remove a lock yourself' 1)
$(readme "$own" 2)"
  commands=${commands//<unit>/$unit}
  commands=${commands//<commit>/$commit}
  commands=${commands//<ID>/$id}
  if ! output=$(docker exec --interactive "${prefix}stopping" sh -ec "$commands" 2>&1 <<<yes); then
    echo "FAIL: the README's commands don't remove the lock of $unit: $output" >&2
    exit 1
  fi
done 3<<<"$locks"
docker exec "${prefix}stops" touch /data/unlocked
expect_tests stops stopping
wait_for_log stopping "the state of a unit is locked"
if [[ $(docker logs "${prefix}stopping" 2>&1) == *"$(docker inspect --format '{{.Config.Hostname}}' "${prefix}stopping")"* ]]; then
  echo "FAIL: the server's log says who holds a lock" >&2
  exit 1
fi
# The tests that ran in the background.
wait "$schedules"
wait "$schedule_stops"
wait "$limit_stops"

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
