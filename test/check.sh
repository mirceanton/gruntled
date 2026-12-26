#!/usr/bin/env bash
# Checks the throwaway project and every scenario with Terragrunt alone, then removes everything it created.
# Needs only Docker. Set GRUNTLED_TEST_PREFIX to choose the prefix of the containers, network and image. It must start
# with gruntled-test-, because cleanup removes resources by name.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=test/common.sh
source "$here/common.sh"
remove_on_exit verify rustfs network tools

docker build --quiet --tag "${prefix}tools" "$here" >/dev/null
start_rustfs
docker run --init --name "${prefix}verify" --network "${prefix}network" --volume "$here:/test:ro" \
  "${s3_credentials[@]}" "${prefix}tools" /test/verify.sh
