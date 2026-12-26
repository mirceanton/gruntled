#!/usr/bin/env bash
# Changes a stored value behind the project's back, on either backend.
set -euo pipefail
cd infrastructure/dns
export TG_LOG_LEVEL=error

state=$(mktemp)
trap 'rm -f "$state"' EXIT
terragrunt state pull \
  | jq '.serial += 1
      | (.resources[] | select(.name == "apex").instances[0].attributes) |= (.input.value = "drifted" | .output.value = "drifted")' \
    >"$state"
terragrunt state push "$state" >/dev/null
