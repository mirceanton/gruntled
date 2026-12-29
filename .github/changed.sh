#!/usr/bin/env bash
# Decides which of the long jobs a change needs, and prints a line for each, such as "cli=true". Each list names what a job uses, minus what
# is known not to matter to it, so a new file counts until someone excludes it. If it can't tell what changed, everything runs.
# It reads what GitHub sets: GITHUB_EVENT_NAME, GITHUB_REF and, for a push, BEFORE with the commit that was there before.
set -euo pipefail

everything() {
  echo "Everything runs: $1" >&2
  printf '%s=true\n' cli server compose release
  exit
}

case $GITHUB_EVENT_NAME:$GITHUB_REF in
  pull_request:*) base=$(git rev-parse HEAD^1) ;; # GitHub checks out the merge of the pull request into its target.
  push:refs/heads/main) base=${BEFORE:-} ;;
  push:refs/heads/*) base=$(git merge-base origin/main HEAD) ;;
  *) everything "this is $GITHUB_EVENT_NAME of $GITHUB_REF" ;;
esac
git cat-file -e "$base^{commit}" 2>/dev/null || everything "the commit to compare with is missing"

# changed <path>...: whether any of these changed.
changed() {
  local files
  files=$(git diff --no-renames --name-only "$base" HEAD -- "$@") || exit 1
  [[ -n $files ]]
}

# What the tests read from the README: its commands, and the headings and paragraphs that they find them by.
commands() {
  git show "$1:README.md" | awk '
    /^ *```/ { inside = !inside; if (inside) print paragraph; paragraph = ""; next }
    inside || /^#/ { print; next }
    NF { paragraph = ended ? $0 : paragraph "\n" $0; ended = 0; next }
    { ended = 1 }'
}

# A new version of an action or a linter in ci.yml says nothing about gruntled, and the short jobs try it out anyway.
workflow=$(git diff --ignore-matching-lines='^ *(- )?uses: ' --ignore-matching-lines='^ *version: ' "$base" HEAD -- .github/workflows/ci.yml)
if [[ -n $workflow ]] || changed .github/changed.sh; then
  everything "the jobs themselves changed"
fi

# What ends up in the image.
code=(Dockerfile .dockerignore go.mod go.sum main.go version.go internal
  ':!*_test.go' ':!*/testdata/*' ':!internal/ui/css' ':!internal/ui/build-css.sh')
# Only the server and the UI use these, and levels 1 and 2 only run commands.
no_server=(':!internal/server' ':!internal/ui' ':!internal/forge' ':!internal/queue' ':!internal/cron' ':!internal/health' ':!internal/publicurl')
# Short jobs run these, or nothing in CI does.
tests=(test ':!test/alerts.sh' ':!test/alerts_test.yml' ':!test/values.sh' ':!test/compose.sh'
  ':!test/check.sh' ':!test/verify.sh' ':!test/summarise.jq' ':!test/Dockerfile')

cli=false server=false compose=false release=false
if changed "${code[@]}" "${no_server[@]}" || changed "${tests[@]}" ':!test/github' ':!test/level3.sh' ':!test/level1/level3_test.go'; then
  cli=true
fi
before=$(commands "$base")
after=$(commands HEAD)
if changed "${code[@]}" || changed "${tests[@]}" ':!test/level1.sh' ':!test/level2.sh' || [[ $before != "$after" ]]; then
  server=true
fi
if [[ $server == true ]] || changed test/compose.sh examples/compose.yaml docs/deployment.md; then compose=true; fi
if changed "${code[@]}" .goreleaser.yaml .github/check-unpublished.sh; then release=true; fi

printf '%s\n' "cli=$cli" "server=$server" "compose=$compose" "release=$release"
