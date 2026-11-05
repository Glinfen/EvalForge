#!/bin/sh
set -eu
root=$(pwd -P)
case "$root" in /data/agent-control-plane/*) ;; *) printf '%s\n' 'run only in the dedicated server directory' >&2; exit 2 ;; esac
docker run --rm --init --name acp-task0103-runner-tests --network none \
  --entrypoint python acp-runner:task0103 \
  -m pytest /opt/acp/runner/tests/test_protocol.py /opt/acp/runner/tests/test_patchloop_adapter.py /opt/acp/runner/tests/test_grading.py \
  -q --tb=short -p no:cacheprovider
docker run --rm --network none --entrypoint patchloop acp-runner:task0103 run --help > patchloop-help.txt
