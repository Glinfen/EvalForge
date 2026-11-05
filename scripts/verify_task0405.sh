#!/bin/sh
set -eu
root=$(pwd -P)
case "$root" in /data/agent-control-plane/task-04-05-*) ;; *) printf '%s\n' 'expected isolated TASK-04/05 server directory' >&2; exit 2 ;; esac
# Reuse only the project's dependency cache, not prior test data or services.
cache=/data/agent-control-plane/task-01-03-20261104
docker run --rm --name acp-task0405-go --network acp-task0405 \
  -v "$root:/src" -v "$cache/.go-cache:/go" -v "$cache/.gobuild:/root/.cache/go-build" \
  -w /src -e GOTOOLCHAIN=local -e ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable \
  golang:1.26.6-bookworm@sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36 \
  sh -c 'gofmt -w cmd internal && go build ./cmd/... && go test -race ./internal/api ./internal/service ./internal/runner ./internal/queue && go test -race -tags=integration ./internal/queue ./internal/api ./internal/store'
