//go:build integration && linux

package integration_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type resultGate struct {
	runner.Lifecycle
	ready   chan struct{}
	release chan struct{}
}

func (g resultGate) EnsureResult(ctx context.Context, e runner.Execution) (runner.Result, error) {
	r, err := g.Lifecycle.EnsureResult(ctx, e)
	close(g.ready)
	select {
	case <-g.release:
	case <-ctx.Done():
		return r, ctx.Err()
	}
	return r, err
}

// Pause a dedicated Postgres container, never the suite's shared database. This
// exercises real connection failure after a real runner has published output.
func TestDockerDatabaseOutageRecovery(t *testing.T) {
	if os.Getenv("ACP_DOCKER_TESTS") != "1" {
		t.Skip("requires isolated server Docker configuration")
	}
	network := os.Getenv("ACP_TEST_DOCKER_NETWORK")
	if !strings.HasPrefix(network, "acp-") {
		t.Fatal("dedicated test network required")
	}
	cli := runner.DockerCLI{}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	name := "acp-db-outage-" + uuid.NewString()[:8]
	raw, err := cli.Run(ctx, nil, "run", "-d", "--name", name, "--label", "acp.verification="+name, "--network", network, "--network-alias", name, "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=acp_test", "postgres:18.0-bookworm@sha256:3f55f8895c4ed50603e2fbdfc72fffeeaba3173321fee5cb825bbbeb30d9d854")
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(raw))
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		labels, err := cli.Run(cleanup, nil, "inspect", "--format", `{{index .Config.Labels "acp.verification"}}`, id)
		if err != nil || strings.TrimSpace(string(labels)) != name {
			t.Error("outage database ownership mismatch")
			return
		}
		_, _ = cli.Run(cleanup, nil, "unpause", id)
		if _, err = cli.Run(cleanup, nil, "rm", "-f", "-v", id); err != nil {
			t.Error(err)
		}
	})
	testutil.Await(t, func() bool {
		_, err := cli.Run(ctx, nil, "exec", id, "pg_isready", "-h", "127.0.0.1", "-U", "postgres")
		return err == nil
	})
	t.Setenv("ACP_TEST_DATABASE_URL", "postgres://postgres@"+name+"/acp_test?sslmode=disable")
	e, d := testutil.DockerEnv(t)
	// Unpause before testutil drops its private schema, including on failure.
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_, _ = cli.Run(cleanup, nil, "unpause", id)
	})
	gate := resultGate{Lifecycle: d, ready: make(chan struct{}), release: make(chan struct{})}
	e.Service.Runner = gate
	execution := testutil.SubmitDocker(t, e, "success", 4)
	finished := make(chan error, 1)
	go func() {
		finished <- e.Service.ExecuteAttempt(ctx, execution.Attempt.ID, *execution.Attempt.RiverJobID, func(ctx context.Context, tx pgx.Tx) error {
			_, err := e.Service.Queue.JobCancelTx(ctx, tx, *execution.Attempt.RiverJobID)
			return err
		})
	}()
	select {
	case <-gate.ready:
	case <-time.After(15 * time.Second):
		t.Fatal("runner did not reach result barrier")
	}
	path := filepath.Join(e.Root, execution.Attempt.ID, "output/result.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cli.Run(ctx, nil, "pause", id); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	s, err := api.NewServer("outage-test-token", e.Service, func(ctx context.Context) error {
		if err := e.Service.Pool.Ping(ctx); err != nil {
			return err
		}
		return platform.CheckSchema(ctx, e.Service.Pool)
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, status := range map[string]int{"/healthz": 200, "/readyz": 503} {
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("finalization succeeded while database paused")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("database failure did not release execution")
	}
	if _, err = cli.Run(ctx, nil, "unpause", id); err != nil {
		t.Fatal(err)
	}
	testutil.Await(t, func() bool { return e.Service.Pool.Ping(ctx) == nil })
	if _, err = e.Service.ReconcileAttempts(ctx, ""); err != nil {
		t.Fatal(err)
	}
	a := testutil.Terminal(t, e, execution.Attempt.ID)
	if a.State != domain.Succeeded || a.Verdict != domain.Passed {
		t.Fatal(a)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatal("database outage rewrote durable result")
	}
	testutil.OneStart(t, e, a.ID)
	if c, err := d.Inspect(ctx, execution); err != nil || c != nil {
		t.Fatal(errors.New("committed runner was not cleaned"))
	}
}
