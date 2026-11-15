//go:build integration && linux

package service_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/testutil"
)

// River delivers one fake Harbor attempt to the binary shipped as cmd/worker.
// The barrier holds the agent open until the API can read its live spool.
func TestWorkerEntryPublishesV2Evidence(t *testing.T) {
	if os.Getenv("ACP_HARBOR_TESTS") != "1" {
		t.Skip("requires isolated Harbor Docker verification")
	}
	binary := filepath.Join(t.TempDir(), "worker")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/worker")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building cmd/worker: %v\n%s", err, output)
	}
	e := harborTestEnvWithTask(t, "", "../../testdata/harbor/lifecycle", func(_ string, c *domain.CatalogRegistration) {
		c.Evaluators[0].Image = os.Getenv("ACP_TEST_EXECUTOR_IMAGE")
		c.Evaluators[0].Config = json.RawMessage(`{"reward_mapping":"binary_reward_v1"}`)
	})
	input := filepath.Join(e.root, "input")
	if err := os.MkdirAll(input, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(input, "test-barrier.json"), []byte(`{"point":"agent.running"}`), 0444); err != nil {
		t.Fatal(err)
	}

	db, err := url.Parse(os.Getenv("ACP_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal("invalid test database URL")
	}
	query := db.Query()
	query.Set("search_path", e.s.Pool.Config().ConnConfig.RuntimeParams["search_path"])
	db.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const token = "worker-evidence-fixture"
	worker := exec.CommandContext(ctx, binary)
	worker.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"ACP_EXECUTOR_MODULE_ROOT=" + os.Getenv("ACP_EXECUTOR_MODULE_ROOT"),
		"ACP_DATABASE_URL=" + db.String(), "ACP_API_TOKEN=" + token,
		"ACP_DATA_ROOT=" + e.s.DataRoot, "ACP_DEPLOYMENT_ID=" + e.s.DeploymentID,
		"ACP_RUNNER_IMAGE=" + os.Getenv("ACP_TEST_EXECUTOR_IMAGE"),
		"ACP_V2_SUBMISSIONS_ENABLED=true", "ACP_WORKER_CONCURRENCY=1",
	}
	worker.Stdout, worker.Stderr = os.Stdout, os.Stderr
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = worker.Process.Signal(os.Interrupt)
		if err := worker.Wait(); err != nil {
			t.Errorf("worker exit: %v", err)
		}
	}()

	app, err := api.NewServer(token, e.s, e.s.Pool.Ping)
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string, dest any) []byte {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v2/"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		app.Handler.ServeHTTP(response, req)
		if response.Code != 200 {
			t.Fatalf("%s returned %d", path, response.Code)
		}
		if dest != nil {
			if err := json.Unmarshal(response.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
		return response.Body.Bytes()
	}
	path := "attempts/" + e.e.Attempt.ID
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	var events domain.TracePage
	testutil.Await(t, func() bool {
		read(path+"/events", &events)
		for _, event := range events.Items {
			if event.SourceID == "platform:agent:epoch-1" {
				return true
			}
		}
		return false
	})
	liveCount := len(events.Items)
	e.release(t, "agent.running")

	// Wait for the attempt and any automatic grade to finish removing their
	// resources before stopping the worker. This database schema is test-owned.
	for {
		var done bool
		err := e.s.Pool.QueryRow(e.ctx, `SELECT finished_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM grade_runs WHERE finished_at IS NULL)
			AND NOT EXISTS (SELECT 1 FROM execution_resources WHERE state <> 'removed')
			FROM attempts WHERE id=$1`, e.e.Attempt.ID).Scan(&done)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	var view service.AttemptV2View
	read(path, &view)
	if view.State != domain.Succeeded || view.ResourcesStopped == nil || !*view.ResourcesStopped || view.ScoreStatus != "valid" {
		t.Fatalf("state=%s stopped=%v score_status=%s", view.State, view.ResourcesStopped, view.ScoreStatus)
	}
	read(path+"/events", &events)
	if len(events.Items) <= liveCount {
		t.Fatal("missing events after agent release")
	}
	var grade service.GradeView
	read("grade-runs/"+view.InitialGradeID, &grade)
	if grade.State != domain.Succeeded || len(grade.Scores) != 1 {
		t.Fatalf("initial grade %s has %d scores", grade.State, len(grade.Scores))
	}
	score := grade.Scores[0]
	if score.MetricKey != "task.pass" || score.TargetKey != view.ID || score.Status != view.ScoreStatus || string(score.Value) != "true" || len(score.Evidence) != 1 {
		t.Fatal("initial task.pass differs from the attempt or lacks verifier evidence")
	}
	for _, artifact := range view.Artifacts {
		if artifact.Role == "verifier_record" && artifact.ID == score.Evidence[0].ID {
			body := read("artifacts/"+artifact.ID, nil)
			if int64(len(body)) != artifact.Size || domain.SHA256(body) != artifact.SHA256 || artifact.SHA256 != score.Evidence[0].SHA256 {
				t.Fatal("download differs from the published verifier evidence")
			}
			e.starts(t, 1)
			t.Logf("attempt %s: %d live events, %d final events, %d published artifacts, initial task.pass=true", view.ID, liveCount, len(events.Items), len(view.Artifacts))
			return
		}
	}
	t.Fatal("initial score references no published verifier record")
}
