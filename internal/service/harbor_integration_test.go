//go:build integration && linux

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type harborReadiness struct{}

func (harborReadiness) HasCredential(string) bool { return false }
func (harborReadiness) CheckResources(context.Context, []string) (string, []string) {
	return "ready", nil
}

type harborEnv struct {
	s          *service.Service
	h          *runner.Harbor
	ctx        context.Context
	e          runner.ExecutionV2
	root       string
	deliveries atomic.Int32
}

func harborTestEnv(t *testing.T, point string, hardMS ...int64) *harborEnv {
	return harborTestEnvWithTask(t, point, "../../testdata/harbor/lifecycle", nil, hardMS...)
}
func harborTestEnvWithTask(t *testing.T, point, source string, configure func(string, *domain.CatalogRegistration), hardMS ...int64) *harborEnv {
	t.Helper()
	if os.Getenv("ACP_HARBOR_TESTS") != "1" {
		t.Skip("requires isolated Harbor Docker verification")
	}
	base := os.Getenv("ACP_HARBOR_EVIDENCE_ROOT")
	if !strings.HasPrefix(base, "/data/agent-control-plane/vnext-task06-") && !strings.HasPrefix(base, "/data/agent-control-plane/vnext-task08-") && !strings.HasPrefix(base, "/data/agent-control-plane/vnext-task09-") && !regexp.MustCompile(`^/data/agent-control-plane/ci-vnext-[a-z0-9][a-z0-9-]{0,60}/build/(vnext/)?vnext-[a-z0-9]+/owners$`).MatchString(base) {
		t.Fatal("dedicated server evidence root required")
	}
	root, err := os.MkdirTemp(base, "owner-")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	pool, ctx := testutil.Database(t)
	if err = platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	client, err := queue.NewInsertClient(pool)
	if err != nil {
		t.Fatal(err)
	}
	s := service.New(config.Config{DataRoot: root, DeploymentID: "task06-" + uuid.NewString()[:8], V2SubmissionsEnabled: true}, pool)
	s.Queue = client
	h, err := runner.NewHarbor(root, root, s.DeploymentID, s.GuardExecutionV2)
	if err != nil {
		t.Fatal(err)
	}
	s.Harbor = h
	h.CollectLive = s.CollectLiveEvidence
	if err = s.RestoreAdmission(ctx, 1, h); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../testdata/vnext/catalog/fake.json")
	if err != nil {
		t.Fatal(err)
	}
	var c domain.CatalogRegistration
	if err = json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(root, "tasks", c.Datasets[0].SourceSHA256, c.Datasets[0].Manifest.Tasks[0].TaskPath)
	if err = os.CopyFS(task, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	if configure != nil {
		configure(task, &c)
	}
	files := []map[string]any{}
	err = filepath.WalkDir(task, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(path, 0755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(task, path)
		files = append(files, map[string]any{"path": filepath.ToSlash(name), "size": len(data), "sha256": domain.SHA256(data)})
		return os.Chmod(path, 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := domain.CanonicalJSON(files)
	c.Datasets[0].Manifest.Tasks[0].BaselineSHA256 = domain.SHA256(manifest)
	c.Datasets[0].Manifest.Tasks[0].EnvironmentImage = "python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c"
	c.Profiles[0].Config.ExecutorImage = os.Getenv("ACP_TEST_EXECUTOR_IMAGE")
	c.Profiles[0].Config.Budget.AgentMS = 30000
	c.Profiles[0].Config.Budget.VerifierMS = 30000
	c.Profiles[0].Config.Budget.HardMS = 120000
	if len(hardMS) > 0 {
		c.Profiles[0].Config.Budget.HardMS = hardMS[0]
		c.Profiles[0].Config.Budget.AgentMS = hardMS[0] / 3
		c.Profiles[0].Config.Budget.VerifierMS = hardMS[0] / 3
	}
	manifest, _ = domain.CanonicalJSON(c.Datasets[0].Manifest)
	c.Profiles[0].Preparation.Evidence.DatasetManifestSHA256s = []string{domain.SHA256(manifest)}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.New(tx).ImportCatalog(ctx, c); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.RefreshReadiness(ctx, harborReadiness{}); err != nil {
		t.Fatal(err)
	}
	datasets, err := store.New(pool).DatasetsV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := store.New(pool).ProfilesV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateExperiment(ctx, "harbor-test", service.ExperimentInput{Name: "Harbor lifecycle fixture", PreflightInput: service.PreflightInput{DatasetVersionID: datasets[0].ID, ProfileIDs: []string{profiles[0].ID}, CaseIDs: []string{"tiny-fix"}}})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = pool.QueryRow(ctx, `SELECT a.id::text FROM attempts a JOIN experiment_samples m ON m.task_id=a.task_id WHERE m.experiment_id=$1`, created.Body.ExperimentID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	a, err := store.New(pool).Attempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := store.New(pool).ExecutionV2(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	env := &harborEnv{s: s, h: h, ctx: ctx, e: e, root: filepath.Join(root, s.DeploymentID, "attempt", id)}
	control := h.Control
	h.Control = func(ctx context.Context, raw []byte) ([]byte, error) {
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(raw, &req)
		out, err := control(ctx, raw)
		if err == nil && req.Action == "prepare" && point != "" {
			data, _ := json.Marshal(map[string]string{"point": point})
			err = os.WriteFile(filepath.Join(env.root, "input/test-barrier.json"), data, 0444)
		}
		return out, err
	}
	t.Cleanup(func() {
		h.Control = control
		cleanup, done := context.WithTimeout(context.Background(), 45*time.Second)
		defer done()
		a, err := store.New(pool).Attempt(cleanup, id)
		if err != nil {
			t.Error(err)
			return
		}
		if !a.State.Terminal() {
			_, _ = s.CancelV2(cleanup, id)
			_, _ = s.ReconcileAttempts(cleanup, "")
		}
		a, err = store.New(pool).Attempt(cleanup, id)
		if err != nil || !a.State.Terminal() {
			t.Errorf("owner cleanup unconfirmed: %s %v %v", env.root, a.State, err)
			return
		}
		if err = h.Remove(cleanup, e); err != nil {
			t.Error(err)
		}
	})
	return env
}
func (e *harborEnv) execute(ctx context.Context, complete queue.Complete) error {
	e.deliveries.Add(1)
	return e.s.ExecuteAttemptV2(ctx, e.e.Attempt.ID, *e.e.Attempt.RiverJobID, complete)
}
func noComplete(context.Context, pgx.Tx) error { return nil }
func (e *harborEnv) start(t *testing.T) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { defer close(done); done <- e.execute(ctx, noComplete) }()
	t.Cleanup(func() { cancel(); <-done })
	return cancel, done
}
func (e *harborEnv) waitFile(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(70 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(e.root, name)); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("missing %s in %s", name, e.root)
}
func (e *harborEnv) release(t *testing.T, point string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.root, "shared/barriers", point+".release.json"), []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
}
func (e *harborEnv) starts(t *testing.T, want int) int {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(e.root, "shared/timeline/agent.jsonl"))
	count := strings.Count(string(raw), `"event": "agent_started"`)
	if count != want {
		t.Fatalf("agent starts %d, want %d", count, want)
	}
	return count
}

// Both ends of a duration come from the database clock. The adoption endpoint
// is the first observation after the guarded inventory transaction commits.
func (e *harborEnv) recordFault(t *testing.T, starts, redeliveries int, ready, adopted *time.Time) {
	t.Helper()
	a := e.terminal(t)
	var stopped time.Time
	var registered, removed int
	err := e.s.Pool.QueryRow(e.ctx, `SELECT s.resources_stopped_at, count(r.actual_id),
	count(*) FILTER (WHERE r.state='removed') FROM execution_sessions s
	LEFT JOIN execution_resources r USING(owner_kind,owner_id)
	WHERE s.owner_kind='attempt' AND s.owner_id=$1 GROUP BY s.resources_stopped_at`, a.ID).Scan(&stopped, &registered, &removed)
	if err != nil {
		t.Fatal(err)
	}
	repeats := int(e.deliveries.Load()) - 1
	if repeats != redeliveries {
		t.Fatalf("repeat execute deliveries %d, want %d", repeats, redeliveries)
	}
	record := map[string]any{"scenario": t.Name(), "deployment_id": e.s.DeploymentID, "attempt_id": a.ID, "state": a.State,
		"agent_starts": starts, "repeat_execute_deliveries": repeats, "registered_resources": registered,
		"removed_resources": removed, "cancel_requested_at": a.CancelRequestedAt, "resources_stopped_at": stopped,
		"finished_at": a.FinishedAt, "restored_worker_ready_at": ready, "adoption_observed_at": adopted}
	if a.CancelRequestedAt != nil {
		record["cancel_to_stop_ms"] = stopped.Sub(*a.CancelRequestedAt).Milliseconds()
	}
	if ready != nil && adopted != nil {
		record["ready_to_adoption_observed_ms"] = adopted.Sub(*ready).Milliseconds()
	}
	b, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("acp_fault_measurement %s", b)
	if err = os.WriteFile(filepath.Join(e.root, "fault-measurement.json"), b, 0644); err != nil {
		t.Fatal(err)
	}
}
func (e *harborEnv) terminal(t *testing.T) domain.Attempt {
	t.Helper()
	a, err := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if err != nil || !a.State.Terminal() {
		t.Fatal("nonterminal", a.State, err)
	}
	return a
}

func TestHarborProductionCommitRollbackReimports(t *testing.T) {
	e := harborTestEnv(t, "")
	if err := e.execute(e.ctx, func(context.Context, pgx.Tx) error { return errors.New("injected transaction rollback") }); err == nil {
		t.Fatal("rollback expected")
	}
	sealed, err := os.ReadFile(filepath.Join(e.root, "control/result.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if a.State.Terminal() || e.s.Admission.Count() != 1 {
		t.Fatal("rollback released business reservation")
	}
	if err = e.execute(e.ctx, noComplete); err != nil {
		t.Fatal(err)
	}
	a = e.terminal(t)
	if a.State != domain.Succeeded {
		t.Fatal(a.State, string(a.Result))
	}
	after, _ := os.ReadFile(filepath.Join(e.root, "control/result.json"))
	if string(after) != string(sealed) {
		t.Fatal("reimport changed sealed result")
	}
	if os.Getenv("ACP_TRACE_TESTS") == "1" {
		var events, artifacts, revisions int
		if err = e.s.Pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM trace_events WHERE attempt_id=$1),(SELECT count(*) FROM artifacts WHERE owner_id=$1),(SELECT count(*) FROM trace_revisions WHERE attempt_id=$1)`, e.e.Attempt.ID).Scan(&events, &artifacts, &revisions); err != nil {
			t.Fatal(err)
		}
		if events == 0 || artifacts == 0 || revisions != 1 {
			t.Fatalf("missing collected evidence: %d events %d artifacts %d revisions", events, artifacts, revisions)
		}
		var artifactID string
		if err = e.s.Pool.QueryRow(e.ctx, `SELECT id FROM artifacts WHERE owner_id=$1 LIMIT 1`, e.e.Attempt.ID).Scan(&artifactID); err != nil {
			t.Fatal(err)
		}
		file, err := e.s.ArtifactV2(e.ctx, artifactID)
		if err != nil {
			t.Fatal(err)
		}
		file.Close()
	}
	e.starts(t, 1)
}
func TestHarborWorkerShutdownAdopts(t *testing.T) {
	e := harborTestEnv(t, "agent.running")
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	cancel()
	if err := <-done; err == nil {
		t.Fatal("shutdown should interrupt wait")
	}
	a, _ := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if a.CancelRequestedAt != nil || a.State != domain.Running {
		t.Fatal("shutdown became user cancellation", a)
	}
	before, _, err := store.New(e.s.Pool).ExecutionV2(e.ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.s.RestoreAdmission(e.ctx, 1, e.h); err != nil {
		t.Fatal(err)
	}
	if e.s.Admission.Count() != 1 {
		t.Fatal("startup lost live owner")
	}
	var ready, adopted time.Time
	if err = e.s.Pool.QueryRow(e.ctx, "SELECT clock_timestamp()").Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if _, done, err := e.h.Recover(e.ctx, e.e); err != nil || done {
		t.Fatal("expected a running owner", err)
	}
	if err = e.s.Pool.QueryRow(e.ctx, "SELECT clock_timestamp()").Scan(&adopted); err != nil {
		t.Fatal(err)
	}
	e.release(t, "agent.running")
	if err = e.execute(e.ctx, noComplete); err != nil {
		t.Fatal(err)
	}
	a = e.terminal(t)
	after, _, _ := store.New(e.s.Pool).ExecutionV2(e.ctx, a)
	if !before.Launch.Deadline.Equal(after.Launch.Deadline) {
		t.Fatal("adoption extended deadline")
	}
	e.recordFault(t, e.starts(t, 1), 1, &ready, &adopted)
}
func TestHarborDeadSupervisorKeepsChildAndCapacity(t *testing.T) {
	e := harborTestEnv(t, "agent.running")
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	cancel()
	<-done
	name := runner.HarborProject(e.s.DeploymentID, e.e.Run.Owner, "supervisor")
	if _, err := (runner.DockerCLI{}).Run(e.ctx, nil, "kill", name); err != nil {
		t.Fatal(err)
	}
	if err := e.s.RestoreAdmission(e.ctx, 1, e.h); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.s.Admission.Acquire("grade:" + uuid.NewString()); ok {
		t.Fatal("dead creator released live child slot")
	}
	if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	a := e.terminal(t)
	if a.State != domain.Failed || !strings.Contains(string(a.Result), "execution_lost") {
		t.Fatal(a)
	}
	e.starts(t, 1)
}
func TestHarborCancelPreservesPublishedResult(t *testing.T) {
	e := harborTestEnv(t, "supervisor.published")
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/supervisor.published.reached.json")
	cancel()
	<-done
	before, err := os.ReadFile(filepath.Join(e.root, "shared/result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.s.CancelV2(e.ctx, e.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	a := e.terminal(t)
	r, err := runner.ParseResultV2(a.Result, e.e.Run)
	if err != nil || a.State != domain.Cancelled || r.AgentExecution.State != domain.Succeeded || r.InitialEvaluation.State != domain.Succeeded {
		t.Fatal(a.State, r, err)
	}
	after, _ := os.ReadFile(filepath.Join(e.root, "shared/result.json"))
	if string(before) != string(after) {
		t.Fatal("cancel rewrote native result")
	}
	e.starts(t, 1)
}
func TestHarborDaemonUnavailableStaysActive(t *testing.T) {
	e := harborTestEnv(t, "agent.running")
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	cancel()
	<-done
	control := e.h.Control
	e.h.Control = func(context.Context, []byte) ([]byte, error) { return nil, &runner.CleanupError{} }
	if _, err := e.s.CancelV2(e.ctx, e.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	_, _ = e.s.ReconcileAttempts(e.ctx, "")
	a, _ := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if a.State != domain.CleanupRequired || e.s.Admission.Count() != 1 {
		t.Fatal("unconfirmed stop released owner", a.State)
	}
	view, err := e.s.AttemptV2(e.ctx, a.ID)
	if err != nil || view.State != domain.CleanupRequired {
		t.Fatal("API hid cleanup", err)
	}
	if _, err = e.s.RetrySample(e.ctx, a.TaskID, "blocked"); err == nil {
		t.Fatal("cleanup allowed retry")
	}
	e.h.Control = control
	if _, err = e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if e.terminal(t).State != domain.Cancelled {
		t.Fatal("cancel not restored")
	}
	e.starts(t, 1)
}

func TestHarborChildResponseLossAndCancelBeforeVerifier(t *testing.T) {
	for _, point := range []string{"agent.create_response", "agent.start_response", "verifier.before_create"} {
		t.Run(point, func(t *testing.T) {
			e := harborTestEnv(t, point)
			cancel, done := e.start(t)
			e.waitFile(t, "shared/barriers/"+point+".reached.json")
			cancel()
			<-done
			if _, err := e.s.CancelV2(e.ctx, e.e.Attempt.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			if e.terminal(t).State != domain.Cancelled {
				t.Fatal("cancellation did not settle")
			}
			if point == "verifier.before_create" {
				e.recordFault(t, e.starts(t, 1), 0, nil, nil)
			} else {
				e.recordFault(t, e.starts(t, 0), 0, nil, nil)
			}
		})
	}
}

func TestHarborRiverCompletionAndSingleton(t *testing.T) {
	e := harborTestEnv(t, "")
	claim, err := e.s.ClaimWorker(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = claim.Conn().Close(context.Background()); claim.Release() }()
	if second, err := e.s.ClaimWorker(e.ctx); err == nil {
		_ = second.Conn().Close(context.Background())
		second.Release()
		t.Fatal("second worker acquired deployment")
	}
	client, err := queue.NewWorkerClient(e.s.Pool, e.s, 1, e.s.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.StopAndCancel(ctx); err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(80 * time.Second)
	for time.Now().Before(deadline) {
		a, _ := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
		if a.State.Terminal() {
			job, err := client.JobGet(e.ctx, *a.RiverJobID)
			if err != nil || string(job.State) != "completed" || a.State != domain.Succeeded {
				t.Fatal(a.State, job, err)
			}
			e.starts(t, 1)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("River execution did not complete")
}

func TestHarborPrunedQueueHistoryReconciles(t *testing.T) {
	e := harborTestEnv(t, "supervisor.published")
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/supervisor.published.reached.json")
	cancel()
	<-done
	if _, err := e.s.Queue.JobCancel(e.ctx, *e.e.Attempt.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Queue.JobDelete(e.ctx, *e.e.Attempt.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if a := e.terminal(t); a.State != domain.Succeeded || a.CancelRequestedAt != nil {
		t.Fatal("queue retention changed business facts", a)
	}
	e.starts(t, 1)
}

func TestHarborIndependentWatchdog(t *testing.T) {
	e := harborTestEnv(t, "agent.running", 20000)
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	// Suspend only Harbor's child process, leaving the parent watchdog alive.
	// Otherwise the shorter agent timeout would finish before the hard deadline.
	creator := runner.HarborProject(e.s.DeploymentID, e.e.Run.Owner, "supervisor")
	freeze := `import os,signal; from pathlib import Path; pids=[int(p.name) for p in Path('/proc').iterdir() if p.name.isdigit() and b'--trial' in (p/'cmdline').read_bytes().split(b'\0')]; assert len(pids)==1; os.kill(pids[0],signal.SIGSTOP)`
	if _, err := (runner.DockerCLI{}).Run(e.ctx, nil, "exec", creator, "python", "-c", freeze); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	e.waitFile(t, "shared/watchdog-cleanup.json")
	raw, err := os.ReadFile(filepath.Join(e.root, "shared/watchdog-cleanup.json"))
	var cleanup struct {
		State string `json:"state"`
	}
	if err != nil || json.Unmarshal(raw, &cleanup) != nil || cleanup.State != "children_stopped" {
		t.Fatalf("independent child cleanup failed: %s %v", raw, err)
	}
	// Inspect before invoking any Go recovery/stop operation: the watchdog must
	// stop the already-created child while the controller remains unavailable.
	name := runner.HarborProject(e.s.DeploymentID, e.e.Run.Owner, "agent") + "-main"
	state, err := (runner.DockerCLI{}).Run(e.ctx, nil, "inspect", "--format", "{{.State.Running}}", name)
	if err != nil || strings.TrimSpace(string(state)) != "false" {
		t.Fatalf("watchdog left child running: %s %v", state, err)
	}
	if e.s.Admission.Count() != 1 {
		t.Fatal("watchdog alone released occupancy")
	}
	if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	a := e.terminal(t)
	if a.State != domain.TimedOut {
		t.Fatal("fixed deadline not enforced", a.State, string(a.Result))
	}
	e.starts(t, 1)
}

func TestHarborTrialCrashIndependentCleanup(t *testing.T) {
	e := harborTestEnv(t, "agent.running", 30000)
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	cancel()
	<-done
	a, err := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err := store.New(e.s.Pool).ExecutionV2(e.ctx, a)
	if err != nil || current.Launch == nil {
		t.Fatal("missing launch", err)
	}
	creator := runner.HarborProject(e.s.DeploymentID, e.e.Run.Owner, "supervisor")
	killTrial := `import os,signal; from pathlib import Path; pids=[int(p.name) for p in Path('/proc').iterdir() if p.name.isdigit() and b'--trial' in (p/'cmdline').read_bytes().split(b'\0')]; assert len(pids)==1; os.kill(pids[0],signal.SIGKILL)`
	cli := runner.DockerCLI{}
	if _, err = cli.Run(e.ctx, nil, "exec", creator, "python", "-c", killTrial); err != nil {
		t.Fatal(err)
	}
	e.waitFile(t, "shared/watchdog-cleanup.json")
	for file, key := range map[string]string{"watchdog-cleanup.json": "state", "watchdog-stop.json": "reason"} {
		raw, err := os.ReadFile(filepath.Join(e.root, "shared", file))
		var observed map[string]any
		want := "children_stopped"
		if key == "reason" {
			want = "trial_exited"
		}
		if err != nil || json.Unmarshal(raw, &observed) != nil || observed[key] != want {
			t.Fatalf("independent exit cleanup failed: %s %s %v", file, raw, err)
		}
	}
	// Wait/inspect use Docker directly. No Go recovery may stop the children
	// before the watchdog's independent behavior has been verified.
	exit, err := cli.Run(e.ctx, nil, "wait", creator)
	if err != nil || strings.TrimSpace(string(exit)) != "247" {
		t.Fatalf("trial exit code changed: %s %v", exit, err)
	}
	states := map[string]json.RawMessage{}
	for role, name := range map[string]string{"supervisor": creator, "agent": runner.HarborProject(e.s.DeploymentID, e.e.Run.Owner, "agent") + "-main"} {
		raw, err := cli.Run(e.ctx, nil, "inspect", "--format", "{{json .State}}", name)
		var state struct {
			Running    bool
			FinishedAt time.Time
		}
		if err != nil || json.Unmarshal(raw, &state) != nil || state.Running || state.FinishedAt.IsZero() || !state.FinishedAt.Before(current.Launch.Deadline) {
			t.Fatalf("%s not stopped independently before deadline: %s %v", role, raw, err)
		}
		states[role] = raw
	}
	if e.s.Admission.Count() != 1 {
		t.Fatal("watchdog alone released occupancy")
	}
	proof, _ := json.MarshalIndent(map[string]any{"deadline": current.Launch.Deadline, "observed_at": time.Now().UTC(), "admission_count": e.s.Admission.Count(), "states": states}, "", "  ")
	evidence := filepath.Join(e.root, "evidence")
	if err = os.MkdirAll(evidence, 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(evidence, "trial-exit-regression.json"), proof, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if a = e.terminal(t); a.State != domain.Failed || !strings.Contains(string(a.Result), "execution_lost") || e.s.Admission.Count() != 0 {
		t.Fatalf("trial crash did not settle: state=%s owners=%d", a.State, e.s.Admission.Count())
	}
	if os.Getenv("ACP_TRACE_TESTS") == "1" {
		var coverage string
		if err = e.s.Pool.QueryRow(e.ctx, `SELECT coverage FROM trace_revisions WHERE attempt_id=$1`, a.ID).Scan(&coverage); err != nil || coverage == "complete" {
			t.Fatal("crashed collection must retain an incomplete revision", coverage, err)
		}
	}
	e.starts(t, 1)
}

func TestHarborMissingRegisteredResourceFinalizes(t *testing.T) {
	e := harborTestEnv(t, "agent.running")
	cancel, done := e.start(t)
	e.waitFile(t, "shared/barriers/agent.running.reached.json")
	cancel()
	<-done
	// Persist a positive observation of the live resources before simulating
	// external cleanup while the business controller is unavailable.
	if _, ready, err := e.h.Recover(e.ctx, e.e); err != nil || ready {
		t.Fatalf("running fixture unavailable: ready=%t err=%v", ready, err)
	}
	var created int
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM execution_resources WHERE owner_id=$1 AND state='created'`, e.e.Attempt.ID).Scan(&created); err != nil || created < 2 {
		t.Fatalf("live resource registration missing: count=%d err=%v", created, err)
	}
	a, err := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err := store.New(e.s.Pool).ExecutionV2(e.ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"stop", "remove"} {
		request, _ := json.Marshal(map[string]any{"action": action, "data_root": e.s.DataRoot, "deployment_id": e.s.DeploymentID, "run": current.Run, "launch": current.Launch})
		// The short control helper validates this isolated fixture's exact owner
		// and stops/removes by inspected ID. Bypass the Go guard only to model
		// external deletion; no SQL stop proof or resource update is performed.
		raw, err := e.h.Control(e.ctx, request)
		var observed runner.ObservationV2
		want := "stopped"
		if action == "remove" {
			want = "removed"
		}
		if err != nil || json.Unmarshal(raw, &observed) != nil || observed.State != want {
			t.Fatalf("external fixture cleanup failed: %s %s %v", action, raw, err)
		}
	}
	if _, err = e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if a = e.terminal(t); a.State != domain.Failed || !strings.Contains(string(a.Result), "execution_lost") || e.s.Admission.Count() != 0 {
		t.Fatalf("missing resources did not settle: state=%s owners=%d", a.State, e.s.Admission.Count())
	}
	var pending int
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM execution_resources WHERE owner_id=$1 AND state<>'removed'`, e.e.Attempt.ID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("resource rows did not converge: pending=%d err=%v", pending, err)
	}
	e.starts(t, 1)
}

func TestHarborDelayedCreateRetainsOccupancy(t *testing.T) {
	e := harborTestEnv(t, "")
	proxyEvidence := filepath.Join(e.root, "proxy-evidence")
	if err := os.MkdirAll(proxyEvidence, 0755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(os.Getenv("ACP_HARBOR_EVIDENCE_ROOT"), "p-"+uuid.NewString()[:8]+".sock")
	moduleRoot := os.Getenv("ACP_EXECUTOR_MODULE_ROOT")
	proxy := exec.Command("python3", filepath.Join(moduleRoot, "tests/docker_proxy.py"), "--socket", socket, "--evidence", proxyEvidence, "--target", runner.HarborProject(e.s.DeploymentID, e.e.Run.Owner, "verifier")+"-main")
	proxy.Env = []string{"PATH=" + os.Getenv("PATH"), "PYTHONPATH=" + moduleRoot, "HOME=/tmp"}
	if err := proxy.Start(); err != nil {
		t.Fatal(err)
	}
	proxyDone := make(chan error, 1)
	go func() { proxyDone <- proxy.Wait() }()
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(proxyEvidence, "stop.json"), []byte(`{}`), 0644)
		select {
		case err := <-proxyDone:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(35 * time.Second):
			_ = proxy.Process.Kill()
			t.Error("test relay did not stop")
		}
	})
	e.waitFile(t, "proxy-evidence/ready.json")
	control := e.h.Control
	e.h.Control = func(ctx context.Context, raw []byte) ([]byte, error) {
		out, err := control(ctx, raw)
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(raw, &req)
		if err == nil && req.Action == "prepare" {
			path := filepath.Join(e.root, "control/supervisor.json")
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil, readErr
			}
			var plan map[string]any
			if err = json.Unmarshal(data, &plan); err != nil {
				return nil, err
			}
			plan["mounts"].([]any)[2].(map[string]any)["source"] = socket
			data, _ = json.Marshal(plan)
			err = os.WriteFile(path, data, 0600)
		}
		return out, err
	}
	cancel, done := e.start(t)
	e.waitFile(t, "proxy-evidence/create-accepted.json")
	cancel()
	<-done
	if _, err := e.s.CancelV2(e.ctx, e.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, _ = e.s.ReconcileAttempts(e.ctx, "")
		a, _ := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
		if a.State != domain.CleanupRequired || e.s.Admission.Count() != 1 {
			t.Fatal("empty scan released delayed create", a.State)
		}
	}
	if _, err := e.s.RetrySample(e.ctx, e.e.Run.SampleID, "blocked-late-create"); err == nil {
		t.Fatal("late create allowed retry")
	}
	if err := os.WriteFile(filepath.Join(proxyEvidence, "release.json"), []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	e.waitFile(t, "proxy-evidence/create-returned.json")
	if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if e.terminal(t).State != domain.Cancelled {
		t.Fatal("late positive observation did not settle")
	}
	e.starts(t, 1)
}

func TestHarborCleanupDoesNotTouchAnotherOwner(t *testing.T) {
	first := harborTestEnv(t, "agent.running")
	second := harborTestEnv(t, "agent.running")
	cancelFirst, doneFirst := first.start(t)
	cancelSecond, doneSecond := second.start(t)
	first.waitFile(t, "shared/barriers/agent.running.reached.json")
	second.waitFile(t, "shared/barriers/agent.running.reached.json")
	cancelFirst()
	<-doneFirst
	cancelSecond()
	<-doneSecond
	cli := runner.DockerCLI{}
	foreign := runner.HarborProject(second.s.DeploymentID, second.e.Run.Owner, "agent") + "-main"
	before, err := cli.Run(second.ctx, nil, "inspect", "--format", "{{.Id}} {{.State.Running}}", foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = first.s.CancelV2(first.ctx, first.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = first.s.ReconcileAttempts(first.ctx, ""); err != nil {
		t.Fatal(err)
	}
	first.terminal(t)
	after, err := cli.Run(second.ctx, nil, "inspect", "--format", "{{.Id}} {{.State.Running}}", foreign)
	if err != nil || string(before) != string(after) || !strings.Contains(string(after), "true") {
		t.Fatal("another owner was changed", err)
	}
	second.release(t, "agent.running")
	if err = second.execute(second.ctx, noComplete); err != nil {
		t.Fatal(err)
	}
	second.terminal(t)
	first.starts(t, 1)
	second.starts(t, 1)
}

func TestHarborAdmissionIncludesLegacyResources(t *testing.T) {
	e := harborTestEnv(t, "")
	cli := runner.DockerCLI{}
	legacyID := uuid.NewString()
	raw, err := cli.Run(e.ctx, nil, "create", "--name", "acp-attempt-"+legacyID, "--label", "acp.deployment_id="+e.s.DeploymentID, "--label", "acp.attempt_id="+legacyID, "--network", "none", "--entrypoint", "python", e.e.Run.ExecutorImage, "-c", "pass")
	if err != nil {
		t.Fatal(err)
	}
	containerID := strings.TrimSpace(string(raw))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		label, err := cli.Run(ctx, nil, "inspect", "--format", `{{index .Config.Labels "acp.attempt_id"}}`, containerID)
		if err != nil || strings.TrimSpace(string(label)) != legacyID {
			t.Error("legacy fixture identity mismatch", err)
			return
		}
		if _, err = cli.Run(ctx, nil, "rm", containerID); err != nil {
			t.Error(err)
		}
	})
	if err = e.s.RestoreAdmission(e.ctx, 1, e.h); err != nil {
		t.Fatal(err)
	}
	if e.s.Admission.Count() != 1 {
		t.Fatal("v1 resource ignored at startup")
	}
	if err = e.execute(e.ctx, noComplete); err == nil {
		t.Fatal("v2 admission bypassed v1 occupancy")
	}
	a, err := store.New(e.s.Pool).Attempt(e.ctx, e.e.Attempt.ID)
	if err != nil || a.State != domain.Queued || a.LaunchRequestedAt != nil {
		t.Fatal("blocked owner acquired launch intent", a, err)
	}
	if _, err = e.s.CancelV2(e.ctx, a.ID); err != nil {
		t.Fatal(err)
	}
}
