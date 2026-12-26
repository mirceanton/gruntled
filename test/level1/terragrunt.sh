#!/usr/bin/env bash
# Runs the real Terragrunt, then the commands in $TAMPER, which can change $report, $json and $exit_code.
/usr/local/bin/terragrunt "$@"
exit_code=$?

while (($# > 0)); do
  case $1 in
    --report-file) report=$2 ;;
    --json-out-dir) json=$2 ;;
  esac
  shift
done
if [[ -n ${report:-} && -n ${json:-} ]]; then
  eval "$TAMPER"
fi
exit "$exit_code"
