#!/bin/sh
# Stands in for OpenTofu.
env >"@CALLS@/$$-tofu"
case $1 in
  --version) echo "OpenTofu v1.13.2" ;;
  show) echo "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH" ;;
esac
