#!/usr/bin/env bash
# Runs the real Terragrunt. After a plan it runs the commands in $TAMPER, which can change $report, $json and $exit_code.
# After an apply it runs those in $TAMPER_APPLY, without $json.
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
elif [[ -n ${report:-} ]]; then
  eval "${TAMPER_APPLY:-}"
fi
exit "$exit_code"
