#!/usr/bin/env bash
# Tests the example alert rules with promtool, with series that raise each alert and with some that don't. Needs only Docker.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=test/common.sh
source "$root/test/common.sh"
remove_on_exit promtool

image=prom/prometheus:v3.17.0@sha256:a6f2ddb4d32d78318cb4b13444db5bc15121785be19b74599ae1067a9a20761c
docker run --rm --name "${prefix}promtool" --network none --memory 512m --entrypoint promtool \
  --volume "$root/examples/prometheus-alerts.yml:/rules/prometheus-alerts.yml:ro" \
  --volume "$root/test/alerts_test.yml:/rules/alerts_test.yml:ro" \
  "$image" test rules /rules/alerts_test.yml
