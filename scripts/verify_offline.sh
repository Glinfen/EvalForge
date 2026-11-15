#!/bin/sh
# The same bounded offline suite is used by server acceptance and CI.
set -eu
root=$(pwd -P)
case "$root" in /data/agent-control-plane/task-08-09-*|/data/agent-control-plane/ci-*) ;; *) printf '%s\n' 'use an isolated Linux server/CI directory under /data/agent-control-plane' >&2; exit 2 ;; esac
mode=${1:-all}
if [ "$mode" = vnext ]; then
  shift
  exec python3 scripts/verify_vnext.py "$@"
fi
case "$mode" in all|go|docker|recovery|python) ;; *) exit 2 ;; esac
network=${ACP_TEST_DOCKER_NETWORK:?set the owned test network}
image=${ACP_TEST_RUNNER_IMAGE:?set a fixed runner image ID}
go_image=${ACP_VERIFICATION_IMAGE:-acp-verification:mvp}
cache=${ACP_GO_MODULE_CACHE:-$root/build/go-cache}
build_cache=${ACP_GO_BUILD_CACHE:-$root/build/go-build-cache}
database=${ACP_TEST_DATABASE_URL:-postgres://postgres@postgres/acp_test?sslmode=disable}
run_name=${ACP_TEST_RUN_NAME:-acp-offline}
if [ "$mode" != python ]; then
  docker run --rm --name "$run_name-build" --network "$network" \
    -v "$root:/src" -v "$cache:/go" -v "$build_cache:/root/.cache/go-build" \
    -w /src -e GOTOOLCHAIN=local -e GIN_MODE=release -e ACP_TEST_DATABASE_URL="$database" \
    "$go_image" sh -ec '
      test -z "$(gofmt -l cmd internal tests)"
      if [ "$1" = all ] || [ "$1" = go ]; then
        go mod verify
        go build ./cmd/...
        go test -race ./cmd/seed ./internal/...
        go test -race -tags=integration ./cmd/seed ./internal/store ./internal/queue ./internal/api
      fi
      if [ "$1" = all ] || [ "$1" = docker ]; then
        go test -race -tags=integration -c -o build/runner-integration.test ./internal/runner
        go test -race -tags=integration -c -o build/service-integration.test ./internal/service
      fi
      if [ "$1" != go ]; then
        go test -race -tags=integration -c -o build/recovery-integration.test ./tests/integration
      fi
    ' sh "$mode"
fi
if [ "$mode" = all ] || [ "$mode" = docker ] || [ "$mode" = recovery ]; then
  test -d "$root/build/test-tmp"
  gid=$(stat -c '%g' /var/run/docker.sock)
  packages='runner service recovery'
  if [ "$mode" = recovery ]; then packages=recovery; fi
  for package in $packages; do
    docker run --rm --name "$run_name-$package-tests" --network "$network" \
      --user 10001:10001 --group-add "$gid" -v "$root:$root" -w "$root" \
      -v /var/run/docker.sock:/var/run/docker.sock \
      -e TMPDIR="$root/build/test-tmp" -e ACP_DOCKER_TESTS=1 -e GIN_MODE=release \
      -e ACP_TEST_DATABASE_URL="$database" -e ACP_TEST_RUNNER_IMAGE="$image" \
      -e ACP_TEST_DOCKER_NETWORK="$network" "$go_image" \
      "./build/$package-integration.test" -test.v -test.timeout=6m -test.run '^(TestDocker|TestReconcile)'
  done
fi
if [ "$mode" = all ] || [ "$mode" = python ]; then
  docker run --rm --init --network none --entrypoint python "$image" \
    -m pytest /opt/acp/runner/tests -q --tb=short -p no:cacheprovider
  ACP_DEPLOYMENT_TESTS=1 ACP_TEST_RUNNER_IMAGE="$image" python3 -B -m unittest discover -s scripts/tests -v
fi
