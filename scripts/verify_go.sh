#!/bin/sh
# Run only on the authorized Linux Docker host, from the source directory.
set -eu
root=$(pwd -P)
case "$root" in /data/agent-control-plane/*) ;; *) printf '%s\n' 'expected a dedicated /data/agent-control-plane directory' >&2; exit 2 ;; esac
mkdir -p build
# Populate the project-owned module cache before joining the isolated DB network.
docker run --rm --name acp-task0103-go-deps \
  -v "$root:/src:ro" -v "$root/.go-cache:/go" -w /src -e GOTOOLCHAIN=local \
  golang:1.26.6-bookworm@sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36 \
  go mod download
docker run --rm --name acp-task0103-go-check --network acp-task0103 \
  -v "$root:/src" -v "$root/.go-cache:/go" -v "$root/.gobuild:/root/.cache/go-build" \
  -w /src -e GOTOOLCHAIN=local -e ACP_TEST_DATABASE_URL=postgres://postgres@postgres/acp_test?sslmode=disable \
  -e ACP_TEST_RUN_INPUT_PATH=/src/build/go-run-input.json \
  golang:1.26.6-bookworm@sha256:116d58cbd88c1297624acc6e967a060012422bacf9930927e23fb719189c6f36 \
  sh -c 'gofmt -w cmd internal migrations datasets && go mod verify && go build ./cmd/... && go test ./internal/config ./internal/domain && go test -race -tags=integration ./internal/store -run TestMVPStorage -v'
