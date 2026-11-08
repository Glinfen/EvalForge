#!/bin/sh
set -eu
test ! -S /var/run/docker.sock
test "$(id -u)" = 10001
test "$(id -g)" = 10001
test "$(cat /tmp/workspace/answer.txt)" = lifecycle-ok
mkdir -p /logs/verifier
printf '1\n' > /logs/verifier/reward.txt
