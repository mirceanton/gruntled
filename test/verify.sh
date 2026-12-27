#!/usr/bin/env bash
# Checks the throwaway project and every scenario using Terragrunt alone. Run it through check.sh, which provides the
# pinned tools and the S3 backend.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

# Committed lock files must already cover this platform.
export TF_CLI_ARGS_init=-lockfile=readonly
export TF_PLUGIN_CACHE_DIR=$work/providers
export TG_NO_COLOR=true TG_NON_INTERACTIVE=true
mkdir "$TF_PLUGIN_CACHE_DIR"
git init --quiet --bare "$work/git"

# check <name> <expected JSON> <actual JSON>
check() {
  local difference
  if difference=$(diff -u --label expected --label actual <(jq -S . <<<"$2") <(jq -S . <<<"$3")); then
    echo "ok    $1"
  else
    echo "FAIL  $1"
    echo "$difference"
    [[ ! -f $work/log ]] || tail -n 40 "$work/log"
    failures=$((failures + 1))
  fi
}

# Copies the project without its gitignored files, plus local state from an earlier copy if one is given.
copy_project() {
  rm -rf "$1"
  mkdir "$1"
  # The empty repo is only there so that git lists every file and applies the project's .gitignore.
  (cd "$here/project" && git --git-dir="$work/git" --work-tree=. ls-files --others --exclude-standard) >"$work/files"
  tar -C "$here/project" -cf - -T "$work/files" | tar -C "$1" -xf -
  if [[ -d ${2:-}/.state ]]; then
    cp -R "$2/.state" "$1/.state"
  fi
}

find_units() {
  terragrunt find --json --dependencies --working-dir "$1/infrastructure"
}

# run <plan|apply|interrupt|interrupt-plan> <project>: prints {exit_code, units}, plus replace_order for a plan that replaces something.
run() {
  local mode=$1 project=$2 exit_code=0 plans=null pid file units
  local -a planning=(--out-dir "$work/plans" --json-out-dir "$work/json" -- plan -lock=false)
  local report=$work/report.json json=$work/json
  local -a command=(terragrunt run --all --working-dir "$project/infrastructure" --report-file "$report" --report-format json)
  rm -rf "$report" "$json" "$work/plans"

  case $mode in
    plan)
      "${command[@]}" "${planning[@]}" >"$work/log" 2>&1 || exit_code=$?
      ;;
    apply)
      "${command[@]}" -- apply -auto-approve >"$work/log" 2>&1 || exit_code=$?
      ;;
    interrupt | interrupt-plan)
      # Only Terragrunt gets the signal. It waits about 15 seconds before stopping OpenTofu, so the slow resource must
      # take longer than that.
      if [[ $mode == interrupt ]]; then
        "${command[@]}" -- apply -auto-approve >"$work/log" 2>&1 &
      else
        "${command[@]}" "${planning[@]}" >"$work/log" 2>&1 &
      fi
      pid=$!
      while [[ -z $(find "$project/infrastructure" -name slow-started) ]] && kill -0 "$pid" 2>/dev/null; do sleep 0.1; done
      kill -TERM "$pid"
      wait "$pid" || exit_code=$?
      ;;
    *)
      echo "unknown run mode: $mode" >&2
      return 1
      ;;
  esac

  if [[ $mode == *plan ]]; then
    plans=$(cd "$json" && find . -name tfplan.json | while read -r file; do
      jq --arg unit "$(dirname "${file#./}")" '{($unit): .}' "$file"
    done | jq -s 'add // {}')
  fi
  units=$(find_units "$project")
  jq -n --argjson exit_code "$exit_code" --argjson units "$units" --argjson plans "$plans" \
    --argjson report "$(cat "$report")" "{exit_code: \$exit_code, units: ($(cat "$here/summarise.jq"))}
    + ([\$plans // {} | .[].resource_changes[]?.change.actions | select(length == 2)]
      | if . == [] then {} else {replace_order: .} end)"
}

all_units() {
  jq -n --arg status "$1" '{
    exit_code: 0,
    units: (["app/api", "app/web", "database", "dns", "network", "secrets", "standalone"] | map({(.): {status: $status}}) | add)
  }'
}

# Every scenario the project must offer. Others can be added without listing them here.
required='["add-unit", "apply-failure", "create", "destroy", "drift", "edit-globals", "edit-module", "forget",
  "forget-and-create", "ignored-failure", "import", "move", "output-only", "plan-failure", "remove-unit", "replace-create-first",
  "replace-delete-first", "slow-apply", "slow-plan", "stack", "update"]'
present=$(find "$here/scenarios" -name expected.json | while read -r file; do basename "$(dirname "$file")"; done | jq -R . | jq -s .)
check "required scenarios: none missing" '[]' "$(jq -n --argjson required "$required" --argjson present "$present" '$required - $present')"

base=$work/base
copy_project "$base"

check "units and dependencies" '{
  "network": [], "secrets": [], "database": ["network", "secrets"],
  "app/api": ["database"], "app/web": ["database"], "dns": ["app/web"], "standalone": []
}' "$(find_units "$base" | jq 'map({(.path): (.dependencies // [] | sort)}) | add')"

# Before the first apply, units with mock outputs can be planned. dns has none, so it fails.
copy_project "$work/fresh"
check "clean copy: first plan" '{
  "exit_code": 1,
  "units": {
    "app/api": { "status": "changes", "create": 1, "output": 1 },
    "app/web": { "status": "changes", "create": 1, "output": 1 },
    "database": { "status": "changes", "create": 2, "output": 1 },
    "dns": { "status": "failed" },
    "network": { "status": "changes", "create": 2, "output": 2 },
    "secrets": { "status": "changes", "create": 2, "output": 2 },
    "standalone": { "status": "changes", "output": 1 }
  }
}' "$(run plan "$work/fresh")"

check "clean copy: apply" "$(all_units applied)" "$(run apply "$base")"
check "clean copy: second plan" "$(all_units no_changes)" "$(run plan "$base")"

check "secrets state contains the marker" true "$(jq '[.. | strings | select(. == "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH")] != []' \
  "$base/.state/infrastructure/secrets/terraform.tfstate")"

for scenario in "$here"/scenarios/*/; do
  name=$(basename "$scenario")
  copy_project "$work/copy" "$base"
  "$here/scenario.sh" "$name" "$work/copy"
  expected=$(jq 'del(.run, .then_plan, .gruntled)' "$scenario/expected.json")
  check "$name" "$expected" "$(run "$(jq -r .run "$scenario/expected.json")" "$work/copy")"
  if jq -e .then_plan "$scenario/expected.json" >/dev/null; then
    check "$name: plan afterwards" "$(jq .then_plan "$scenario/expected.json")" "$(run plan "$work/copy")"
  fi
done

# The same project with its state in S3. A second copy sees that state, so nothing depends on local files.
curl --silent --show-error --fail --retry 30 --retry-delay 1 --retry-all-errors --output /dev/null \
  --aws-sigv4 "aws:amz:us-east-1:s3" --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" \
  --request PUT http://rustfs:9000/gruntled-test

for copy in s3-first s3-second; do
  copy_project "$work/$copy"
  sed -i 's/= "local"/= "s3"/' "$work/$copy/backend.hcl"
done
check "S3 backend: apply" "$(all_units applied)" "$(run apply "$work/s3-first")"
check "S3 backend: plan from another copy" "$(all_units no_changes)" "$(run plan "$work/s3-second")"
"$here/scenario.sh" drift "$work/s3-second"
check "S3 backend: drift" "$(jq 'del(.run, .gruntled)' "$here/scenarios/drift/expected.json")" "$(run plan "$work/s3-first")"

if ((failures > 0)); then
  echo "$failures checks failed"
  exit 1
fi
echo "All checks passed"
