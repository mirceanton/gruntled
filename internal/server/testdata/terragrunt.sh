#!/bin/sh
# Stands in for Terragrunt. Every directory with a plan.json is a unit, and an empty one makes the unit fail.
env >"@CALLS@/$$-terragrunt"
echo "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH" >&2
case $1 in
  --version)
    if [ -e "@CALLS@/version" ]; then
      # shellcheck source=/dev/null
      . "@CALLS@/version"
    fi
    echo "terragrunt version v1.2.0"
    ;;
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
  render)
    while [ "$1" != --out ]; do shift; done
    echo '{}' >"$2"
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
    command=plan
    while [ $# -gt 0 ]; do
      case $1 in
        apply) command=apply ;;
        --json-out-dir) json=$2 ;;
        --out-dir) plans=$2 ;;
        --tf-path) tofu=$2 ;;
        --download-dir) downloads=$2 ;;
        --report-file) report=$2 ;;
      esac
      shift
    done
    if [ $command = apply ]; then
      # A unit fails if it has a file called apply-fails.
      cat ./*/plan.json >>"@CALLS@/applied"
      touch "@CALLS@/started-apply"
      while [ -e "@CALLS@/hold-apply" ]; do sleep 0.05; done
      if [ -e "@CALLS@/broken-apply" ]; then
        # shellcheck source=/dev/null
        . "@CALLS@/broken-apply"
      fi
      if [ -e "@CALLS@/stand-in" ]; then
        # Terragrunt runs the stand-in for OpenTofu, which records what it does. Otherwise no test needs that.
        for file in */plan.json; do
          unit=${file%/plan.json}
          mkdir -p "$unit/.terraform" "$plans/$unit"
          echo '{"backend": {"type": "s3", "config": {"use_lockfile": true}}}' >"$unit/.terraform/terraform.tfstate"
          (cd "$unit" && "$tofu" apply -auto-approve "$plans/$unit/tfplan.tfplan") || touch "$unit/apply-fails"
        done
      fi
      separator=
      printf '[' >"$report"
      for file in */plan.json; do
        unit=${file%/plan.json}
        result=failed
        if ! [ -e "$unit/apply-fails" ]; then
          result=succeeded
          mkdir -p "$plans/$unit"
          printf ok >"$plans/$unit/tfplan.tfplan.apply"
        fi
        printf '%s{"Name": "%s", "Result": "%s", "Cause": "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"}' \
          "$separator" "$unit" "$result" >>"$report"
        separator=,
      done
      printf ']' >>"$report"
      exit
    fi
    # A module can have directories that are read-only.
    mkdir -p "$downloads/module"
    touch "$downloads/module/file"
    chmod 500 "$downloads/module"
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
        "$tofu" plan -lock=false "-out=$plans/$unit/tfplan.tfplan"
      fi
      printf '%s{"Name": "%s", "Result": "%s", "Cause": "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"}' \
        "$separator" "$unit" "$result" >>"$report"
      separator=,
    done
    printf ']' >>"$report"
    ;;
esac
