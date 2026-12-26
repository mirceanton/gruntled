#!/bin/sh
# Stands in for OpenTofu.
env >"@CALLS@/$$-tofu"
case $1 in
  version) echo '{"terraform_version": "1.13.2"}' ;;
  show) echo "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH" ;;
esac
