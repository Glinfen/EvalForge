#!/bin/sh
set -eu
root=$(pwd -P)
case "$root" in /data/agent-control-plane/task-06-*) ;; *) printf '%s\n' 'run only in the isolated TASK-06 server directory' >&2; exit 2 ;; esac
cache=/data/agent-control-plane/task-01-03-20261104
database='postgres://postgres@postgres/acp_test?sslmode=disable'
image=$(docker image inspect --format '{{.Id}}' acp-runner:task0103)
mode=${1:-all}
case "$mode" in all|docker) packages='runner service' ;; runner|service) packages="$mode" ;; *) exit 2 ;; esac
docker run --rm --name acp-task06-build --network acp-task06 \
  -v "$root:/src" -v "$cache/.go-cache:/go" -v "$cache/.gobuild:/root/.cache/go-build" \
  -w /src -e GOTOOLCHAIN=local -e GIN_MODE=release -e ACP_TEST_DATABASE_URL="$database" \
  acp-verification:task06 sh -ec '
    gofmt -w cmd internal
    if [ "$1" = all ]; then
      go build ./cmd/...
      go test -race ./internal/config ./internal/runner
      go test -race -tags=integration ./internal/store ./internal/queue ./internal/api
    fi
    go test -race -tags=integration -c -o build/runner-integration.test ./internal/runner
    go test -race -tags=integration -c -o build/service-integration.test ./internal/service
  ' sh "$mode"
# Test processes and runner containers share the same UID and absolute host
# path, so the daemon sees exactly the files prepared by each test controller.
gid=$(stat -c '%g' /var/run/docker.sock)
pattern=${ACP_DOCKER_TEST_RUN:-'^(TestDockerControllerCrashRecovery|TestDockerConcurrentControllersAndTerminalLaunchGuard|TestDockerGracefulShutdownKeepsRunnerAndItsDeadline|TestDockerLostContainerNeverStartsAgain|TestDockerContainerExitFailureClassification|TestDockerRejectForeignContainerIdentity|TestDockerCancellationAndCleanupRecovery|TestDockerCancellationWinsResultCommitRace|TestDockerReconcileHardDeadlineAndQueueAbandonment|TestDockerCleanupAfterCommittedResultAndDeploymentBoundary|TestReconcileDeploymentScopeAndBoundedCursor)$'}
for package in $packages; do
  docker run --rm --name "acp-task06-$package-tests" --network acp-task06 \
    --user 10001:10001 --group-add "$gid" \
    -v "$root:$root" -v /var/run/docker.sock:/var/run/docker.sock -w "$root" \
    -e TMPDIR="$root/test-tmp" -e ACP_DOCKER_TESTS=1 -e ACP_TEST_RUNNER_IMAGE="$image" \
    -e ACP_TEST_DATABASE_URL="$database" acp-verification:task06 \
    "./build/$package-integration.test" -test.v -test.timeout=5m \
    -test.run "$pattern"
done
