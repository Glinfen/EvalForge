//go:build integration && linux

package integration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestHarborLifecycle runs the pinned Python/Harbor lifecycle gate. It has no
// provider, database, River, benchmark, or real-agent dependency. Missing setup
// after explicitly enabling the gate is a failure, never a successful skip.
func TestHarborLifecycle(t *testing.T) {
	if os.Getenv("ACP_HARBOR_TESTS") != "1" || os.Getenv("ACP_DOCKER_TESTS") != "1" {
		t.Skip("requires explicitly enabled isolated server Harbor lifecycle gate")
	}
	for _, name := range []string{"ACP_TEST_EXECUTOR_IMAGE", "ACP_HARBOR_EVIDENCE_ROOT"} {
		if os.Getenv(name) == "" {
			t.Fatalf("%s is required", name)
		}
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Fatal("uv is required for the frozen executor test environment")
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate source checkout")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, uv, "run", "--project", "executor", "--frozen", "--offline", "--no-sync",
		"pytest", "executor/tests/test_lifecycle_docker.py", "-v", "--tb=short",
		"--junitxml", filepath.Join(os.Getenv("ACP_HARBOR_EVIDENCE_ROOT"), "harbor-lifecycle.xml"))
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	t.Log(string(output))
	if err != nil {
		t.Fatalf("Harbor lifecycle gate failed: %v", err)
	}
}
