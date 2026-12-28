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
