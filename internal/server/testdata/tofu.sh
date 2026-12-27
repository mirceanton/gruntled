#!/bin/sh
# Stands in for OpenTofu.
env >"@CALLS@/$$-tofu"
case $1 in
  --version) echo "OpenTofu v1.13.2" ;;
  show) echo "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH" ;;
  apply)
    # A test can keep it from asking, and from ending after the answer.
    touch "@CALLS@/started-tofu"
    while [ -e "@CALLS@/hold-tofu" ]; do sleep 0.05; done
    echo "Only 'yes' will be accepted to approve."
    echo "Enter a value:"
    read -r answer
    [ "$answer" = yes ] || exit 1
    touch "@CALLS@/started-change"
    while [ -e "@CALLS@/hold-change" ]; do sleep 0.05; done
    ;;
  force-unlock)
    # A test says who holds the lock.
    echo "$4" >>"@CALLS@/unlocked"
    if [ "$4" = gruntled-asks ]; then
      cat "@CALLS@/lock" >&2
      exit 1
    fi
    ;;
esac
