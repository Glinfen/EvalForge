#!/bin/sh
set -eu
exec /opt/acp/venv/bin/python /opt/acp/task_runtime.py verify-mvp /tests/definition.json
