#!/bin/sh
# Stands in for Terragrunt. Every directory with a plan.json is a unit, and an empty one makes the unit fail.
env >"@CALLS@/$$-terragrunt"
echo "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH" >&2
case $1 in
  --version) echo "terragrunt version v1.2.0" ;;
  find)
    separator=
    printf '['
    for file in */plan.json; do
      [ -e "$file" ] || continue
      printf '%s{"type": "unit", "path": "%s"}' "$separator" "${file%/plan.json}"
      separator=,
    done
    printf ']'
    ;;
  run)
    # Lets a test do something during a plan.
    touch "@CALLS@/started"
    while [ -e "@CALLS@/hold" ]; do sleep 0.05; done
    if [ -e "@CALLS@/broken" ]; then
      # shellcheck disable=SC2034 # For the commands in the file.
      calls="@CALLS@"
      # shellcheck source=/dev/null
      . "@CALLS@/broken"
    fi
    while [ $# -gt 0 ]; do
      case $1 in
        --json-out-dir) json=$2 ;;
        --report-file) report=$2 ;;
      esac
      shift
    done
    separator=
    printf '[' >"$report"
    for file in */plan.json; do
      [ -e "$file" ] || continue
      unit=${file%/plan.json}
      result=failed
      if [ -s "$file" ]; then
        result=succeeded
        mkdir -p "$json/$unit"
        cp "$file" "$json/$unit/tfplan.json"
      fi
      printf '%s{"Name": "%s", "Result": "%s", "Cause": "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"}' \
        "$separator" "$unit" "$result" >>"$report"
      separator=,
    done
    printf ']' >>"$report"
    ;;
esac
