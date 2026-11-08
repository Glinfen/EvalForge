#!/bin/sh
set -eu
test ! -S /var/run/docker.sock
test "$(id -u)" = 10001
test "$(id -g)" = 10001
if [ "$(cat /tmp/workspace/answer.txt)" = "incorrect-expected" ]; then
  printf "1\n" > /logs/verifier/reward.txt
else
  printf "0\n" > /logs/verifier/reward.txt
fi
