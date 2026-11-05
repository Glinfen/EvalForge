#!/bin/sh
set -eu
root=$(pwd -P)
case "$root" in /data/agent-control-plane/task-07-*) ;; *) printf '%s\n' 'run only in the isolated TASK-07 server directory' >&2; exit 2 ;; esac
cache=/data/agent-control-plane/task-01-03-20261104
# Reuse the pinned Go toolchain image/cache; no model or runner invocation here.
docker run --rm --name acp-task07-go --network acp-task07 \
  -v "$root:/src" -v "$cache/.go-cache:/go" -v "$cache/.gobuild:/root/.cache/go-build" \
  -w /src -e GOTOOLCHAIN=local -e GIN_MODE=release \
  -e ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable \
  acp-verification:task06 sh -ec '
    gofmt -w internal/service internal/store/batches.go internal/api
    go build ./cmd/...
    go test -race ./internal/service ./internal/api
    go test -race -tags=integration ./internal/api -run "^(TestHTTPBatch.*|TestHTTPConcurrentIdempotencyAndLifecycle)$" -v
  '
