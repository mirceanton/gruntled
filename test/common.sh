# shellcheck shell=bash
# Shared by the scripts that run tests in Docker. Sets $prefix, which starts the name of everything they create.
prefix=${GRUNTLED_TEST_PREFIX:-gruntled-test-$$-}
if [[ $prefix != gruntled-test-* ]]; then
  echo "GRUNTLED_TEST_PREFIX must start with gruntled-test-, got: $prefix" >&2
  exit 2
fi

# remove_on_exit <name>...: when the script ends, removes the containers, networks, volumes and images with these names.
remove_on_exit() {
  created=("${@/#/$prefix}")
  trap cleanup EXIT
  trap 'exit 130' INT TERM
}

cleanup() {
  # A second Ctrl-C must not stop the removal. Docker reacts to it even when told to ignore it, so job control puts the
  # removal in a process group of its own, which a terminal doesn't signal.
  trap '' INT TERM
  set -m
  # A background job ends when its containers are gone, but it could still create something.
  docker rm --force --volumes "${created[@]}" >/dev/null 2>&1 &
  wait
  {
    docker rm --force --volumes "${created[@]}" || true
    docker network rm "${created[@]}" || true
    docker volume rm "${created[@]}" || true
    docker image rm "${created[@]}" || true
  } >/dev/null 2>&1 &
  wait
}

# Starts an S3 backend on a new network, both named after the prefix. Containers on that network that are given
# "${s3_credentials[@]}" can reach it at http://rustfs:9000.
start_rustfs() {
  local image=rustfs/rustfs:1.1.0@sha256:2b7ab5b97481d4670de29826b09999ec809ad94e1825cec39642023477742620
  docker network create "${prefix}network" >/dev/null
  docker run --detach --name "${prefix}rustfs" --network "${prefix}network" --network-alias rustfs \
    --env RUSTFS_ACCESS_KEY="$access_key" --env RUSTFS_SECRET_KEY="$secret_key" "$image" >/dev/null
}

# Fake credentials for a storage container that only the tests can reach.
access_key=gruntled-test
secret_key=gruntled-test-fake-secret
# shellcheck disable=SC2034 # Used by the scripts that start RustFS.
s3_credentials=(--env AWS_ACCESS_KEY_ID="$access_key" --env AWS_SECRET_ACCESS_KEY="$secret_key")

# documented <name>: prints the block of commands that follows the line <!-- test: <name> --> in a page of docs/. It fails if there isn't
# exactly one. Bash ignores that inside a longer string, so assign the result to a variable first.
documented() {
  local docs
  docs=$(cd "$(dirname "${BASH_SOURCE[0]}")/../docs" && pwd) || return
  awk -v marker="<!-- test: $1 -->" '
    { line = $0; sub(/^ +/, "", line) }
    line == marker { found++; expected = 1; next }
    expected { expected = 0; if (line == "```sh") { blocks++; inside = 1; indent = length($0) - length(line) }; next }
    line == "```" { inside = 0 }
    inside { print substr($0, indent + 1) }
    END { exit !(found == 1 && blocks == 1) }' "$docs"/*.md || {
    echo "FAIL: docs/ must have exactly one block of sh commands right after the line <!-- test: $1 -->" >&2
    return 1
  }
}

# recovery <unit> [<commands>]: prints the documented commands that recover the state of a unit in the container of a server whose apply couldn't
# save it. The storage is back, but the apply couldn't release its lock either. So the first push fails and says how to go on. What stands for a
# value is all that is replaced. The commands run before the files are deleted and gruntled unblock ends the block.
# shellcheck disable=SC2016 # The container's shell expands $unsaved.
recovery() {
  local secrets recover push finish
  secrets=$(documented load-secrets) || return
  recover=$(documented recover-state) || return
  push=$(documented push-state) || return
  finish=$(documented finish-recovery) || return
  cat <<EOF
$secrets
unsaved=\$(find /data/work/apply -name errored.tfstate)
cd /data/work/apply/infrastructure/$1
$(printf '%s\n' "$recover" | sed 's|^file=.*|file=\$unsaved|')
if TG_NO_COLOR=true $push 2>"\$dir/error"; then echo "FAIL: the state wasn't locked"; exit 1; fi
terragrunt force-unlock -force "\$(sed -nE 's/^.* ID: +([0-9a-f-]+)\$/\1/p' "\$dir/error" | head -n 1)"
$push
${2:-}
$finish
EOF
}
