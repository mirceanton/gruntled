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

# documented <file> <text> <n>: prints the nth block of commands after the line with that text in a page of the docs. The heading after that
# ends the search.
documented() {
  awk -v text="$2" -v n="$3" 'index($0, text) { on = 1; next } !on { next } /^##/ { exit }
    /^ *```sh$/ { block++; inside = 1; next } /^ *```$/ { inside = 0; next } inside && block == n { sub(/^ {4}/, ""); print }' "$1"
}

# recovery <unit> [<commands>]: prints the README's commands that recover the state of a unit in the container of a server whose apply couldn't
# save it. The storage is back, but the apply couldn't release its lock either. So the first push fails and says how to go on. What stands for a
# value is all that is replaced. The commands run before the files are deleted and gruntled unblock ends the block.
# shellcheck disable=SC2016 # The container's shell expands $unsaved.
recovery() {
  local readme here="### Recovering a state"
  readme=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/README.md
  cat <<EOF
$(documented "$readme" "$here" 1)
unsaved=\$(find /data/work/apply -name errored.tfstate)
cd /data/work/apply/infrastructure/$1
$(documented "$readme" "$here" 2 | sed 's|^file=.*|file=\$unsaved|')
if TG_NO_COLOR=true $(documented "$readme" "$here" 3) 2>"\$dir/error"; then echo "FAIL: the state wasn't locked"; exit 1; fi
terragrunt force-unlock -force "\$(sed -nE 's/^.* ID: +([0-9a-f-]+)\$/\1/p' "\$dir/error" | head -n 1)"
$(documented "$readme" "$here" 3)
${2:-}
$(documented "$readme" "$here" 4)
EOF
}
