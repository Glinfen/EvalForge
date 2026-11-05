#!/bin/sh
# Read-only checks only. Explicit provisioning and start are separate commands.
set -eu
exec python3 "$(dirname "$0")/preflight.py" "$@"
