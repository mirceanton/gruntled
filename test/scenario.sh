#!/usr/bin/env bash
# Applies a scenario to a copy of the throwaway project: scenario.sh <name> <project copy>
#
# A scenario is a directory in scenarios/ with:
#   change.patch   edits to the project's files
#   state.sh       edits to stored state, run from the copy. The copy must have been applied first
#   expected.json  what Terragrunt alone should report afterwards, starting from an applied project.
#                  For plans, .gruntled holds what only gruntled works out: the risk level and the provisional units
# Each has at least one of the first two.
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <name> <project copy>" >&2
  exit 2
fi
scenario=$(cd "$(dirname "$0")/scenarios/$1" && pwd)
project=$(cd "$2" && pwd)

if [[ -f $scenario/change.patch ]]; then
  # The ceiling stops git from using a repo that contains the copy, which would make it skip the patch silently.
  GIT_CEILING_DIRECTORIES=$(dirname "$project") git -C "$project" apply "$scenario/change.patch"
fi
if [[ -f $scenario/state.sh ]]; then
  (cd "$project" && "$scenario/state.sh")
fi
