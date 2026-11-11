//go:build integration && linux

package service_test

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func gradeDockerSource(t *testing.T) *harborEnv {
	t.Helper()
	e := harborTestEnvWithTask(t, "", "../../testdata/vnext/regrade/original", func(task string, c *domain.CatalogRegistration) {
		// The agent succeeds and captures its output; the initial verifier exits
		// before producing a reward. Recovery must not turn this into false.
		if err := os.WriteFile(filepath.Join(task, "tests/test.sh"), []byte("#!/bin/sh\nexit 2\n"), 0644); err != nil {
			t.Fatal(err)
		}
		c.Evaluators[0].Config = json.RawMessage(`{"reward_mapping":"binary_reward_v1"}`)
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		rows, err := e.s.Pool.Query(ctx, `SELECT g.id FROM grade_runs g JOIN grade_work w ON w.grade_run_id=g.id WHERE attempt_id=$1`, e.e.Attempt.ID)
		if err != nil {
			t.Error(err)
			return
		}
		ids := []string{}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				t.Error(err)
				break
			}
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			g, err := store.New(e.s.Pool).Grade(ctx, id)
			if err != nil {
				t.Error(err)
				continue
			}
			work, err := store.New(e.s.Pool).GradeExecution(ctx, g)
			if err != nil {
				t.Error(err)
				continue
			}
			if !g.State.Terminal() {
				if ok, err := e.h.Stop(ctx, work); err != nil || !ok {
					t.Errorf("grade cleanup %s: %v", id, err)
					continue
				}
				work, err = store.New(e.s.Pool).GradeExecution(ctx, g)
				if err != nil {
					t.Error(err)
					continue
				}
				r, ready, err := e.h.Recover(ctx, work)
				if err != nil || !ready {
					t.Errorf("grade stop proof unavailable %s: %v", id, err)
					continue
				}
				if err = e.s.FinalizeGrade(ctx, work, r, noComplete); err != nil {
					t.Error(err)
					continue
				}
			}
			if err = e.h.Remove(ctx, work); err != nil {
				t.Error(err)
			}
		}
	})
	if err := e.execute(e.ctx, noComplete); err != nil {
		t.Fatal(err)
	}
	if e.terminal(t).State != domain.Succeeded {
		t.Fatal("verifier failure changed agent outcome")
	}
	initial, err := e.s.Grade(e.ctx, e.e.Run.InitialGradeID, "", 100)
	if err != nil || initial.State != domain.Failed || len(initial.Scores) != 0 {
		t.Fatal(initial, err)
	}
	e.starts(t, 1)
	return e
}

func gradeWork(t *testing.T, e *harborEnv, id string) (runner.ExecutionV2, int64, string) {
	t.Helper()
	g, err := store.New(e.s.Pool).Grade(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	w, err := store.New(e.s.Pool).GradeExecution(e.ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	var job int64
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT river_job_id FROM grade_work WHERE grade_run_id=$1`, id).Scan(&job); err != nil {
		t.Fatal(err)
	}
	return w, job, filepath.Join(e.s.DataRoot, e.s.DeploymentID, "grade", id)
}

func correctedVerifier(t *testing.T, e *harborEnv) domain.EvaluatorRevision {
	t.Helper()
	var path string
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT relative_path FROM artifacts WHERE owner_kind='attempt' AND owner_id=$1 AND role='replay_bundle'`, e.e.Attempt.ID).Scan(&path); err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(filepath.Join(e.root, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	var header struct {
		Identity string `json:"identity_sha256"`
	}
	for _, entry := range z.File {
		if entry.Name == "acp-replay.json" {
			f, err := entry.Open()
			if err != nil {
				t.Fatal(err)
			}
			err = json.NewDecoder(f).Decode(&header)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	z.Close()
	if header.Identity == "" {
		t.Fatal("replay identity missing")
	}
	source := domain.SHA256([]byte("corrected verifier fixture"))
	taskPath := e.e.Run.Snapshot.Case.TaskPath
	dir := filepath.Join(e.s.DataRoot, "tasks", source, filepath.FromSlash(taskPath))
	if err = os.CopyFS(dir, os.DirFS("../../testdata/vnext/regrade/corrected")); err != nil {
		t.Fatal(err)
	}
	files := []map[string]any{}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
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
		name, _ := filepath.Rel(dir, path)
		files = append(files, map[string]any{"path": filepath.ToSlash(name), "size": len(data), "sha256": domain.SHA256(data)})
		return os.Chmod(path, 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := domain.CanonicalJSON(files)
	config, _ := domain.CanonicalJSON(map[string]any{"mode": "verifier_replay", "reward_mapping": "binary_reward_v1", "source_sha256": source, "task_path": taskPath, "baseline_sha256": domain.SHA256(manifest), "replay_identity_sha256": header.Identity})
	ev := domain.EvaluatorRevision{ID: uuid.NewString(), Name: "fixture-corrected", Revision: "1", CodeSHA256: domain.SHA256(manifest), Image: e.e.Run.Snapshot.Case.EnvironmentImage, Config: config, Requirements: json.RawMessage(`{"offline":true}`), Metrics: json.RawMessage(`["task.pass"]`), TimeoutMS: 90000}
	if err = store.New(e.s.Pool).RegisterEvaluator(e.ctx, ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func createVerifierGrade(t *testing.T, e *harborEnv, ev domain.EvaluatorRevision, parent string, retry bool) string {
	t.Helper()
	created, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, uuid.NewString(), service.GradeInput{Mode: "verifier_replay", EvaluatorID: ev.ID, ParentID: parent, Reason: "Verify captured output with corrected verifier", Retry: retry})
	if err != nil {
		t.Fatal(err)
	}
	return created.Body.ID
}

func assertNoGradeAgent(t *testing.T, e *harborEnv, id, root string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, "shared/claims/agent.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("grade started an agent environment", err)
	}
	var count int
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM execution_resources WHERE owner_kind='grade' AND owner_id=$1 AND state<>'removed'`, id).Scan(&count); err != nil || count != 0 {
		t.Fatal("grade resources remain", count, err)
	}
	e.starts(t, 1)
}

func TestGradeDockerReplaysArtifactsWithoutAgentAndPreservesHistory(t *testing.T) {
	e := gradeDockerSource(t)
	original := e.terminal(t).Result
	var ruleID string
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT id FROM grade_runs WHERE attempt_id=$1 AND trigger='rule'`, e.e.Attempt.ID).Scan(&ruleID); err != nil {
		t.Fatal(err)
	}
	_, job, ruleRoot := gradeWork(t, e, ruleID)
	if err := e.s.ExecuteGrade(e.ctx, ruleID, job, noComplete); err != nil {
		t.Fatal(err)
	}
	view, err := e.s.Grade(e.ctx, ruleID, "", 100)
	if err != nil || view.State != domain.Succeeded || len(view.Scores) == 0 {
		t.Fatal(view, err)
	}
	for _, score := range view.Scores {
		if score.MetricKey == "usage.input_tokens" && (score.Status != "missing" || string(score.Value) != "null") {
			t.Fatal("unknown usage fabricated", score)
		}
	}
	assertNoGradeAgent(t, e, ruleID, ruleRoot)
	ev := correctedVerifier(t, e)
	id := createVerifierGrade(t, e, ev, e.e.Run.InitialGradeID, false)
	_, job, root := gradeWork(t, e, id)
	failure := errors.New("injected grade commit failure")
	if err = e.s.ExecuteGrade(e.ctx, id, job, func(context.Context, pgx.Tx) error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	view, err = e.s.Grade(e.ctx, id, "", 100)
	if err != nil || view.State != domain.Running || len(view.Scores) != 0 {
		t.Fatal("partial grade publication", view, err)
	}
	if err = e.s.ExecuteGrade(e.ctx, id, job, noComplete); err != nil {
		t.Fatal(err)
	}
	if err = e.s.ExecuteGrade(e.ctx, id, job, noComplete); err != nil {
		t.Fatal(err)
	}
	view, err = e.s.Grade(e.ctx, id, "", 100)
	if err != nil || view.State != domain.Succeeded || len(view.Scores) != 1 || string(view.Scores[0].Value) != "true" || !view.ResourcesStopped {
		t.Fatal(view, err)
	}
	if string(original) != string(e.terminal(t).Result) {
		t.Fatal("regrade changed attempt result")
	}
	initial, err := e.s.Grade(e.ctx, e.e.Run.InitialGradeID, "", 100)
	if err != nil || initial.State != domain.Failed || len(initial.Scores) != 0 {
		t.Fatal("initial grade changed", initial, err)
	}
	assertNoGradeAgent(t, e, id, root)
}

func TestGradeDockerKilledProcessRecoverySharesCapacity(t *testing.T) {
	e := gradeDockerSource(t)
	ev := correctedVerifier(t, e)
	id := createVerifierGrade(t, e, ev, e.e.Run.InitialGradeID, false)
	_, job, root := gradeWork(t, e, id)
	control := e.h.Control
	e.h.Control = func(ctx context.Context, raw []byte) ([]byte, error) {
		var req struct {
			Action string       `json:"action"`
			Run    runner.RunV2 `json:"run"`
		}
		_ = json.Unmarshal(raw, &req)
		out, err := control(ctx, raw)
		if err == nil && req.Action == "prepare" && req.Run.Owner.ID == id {
			err = os.WriteFile(filepath.Join(root, "input/test-barrier.json"), []byte(`{"point":"verifier.start_response"}`), 0444)
		}
		return out, err
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { defer close(done); done <- e.s.ExecuteGrade(ctx, id, job, noComplete) }()
	t.Cleanup(func() { cancel(); <-done; e.h.Control = control })
	gradeEnv := &harborEnv{root: root}
	gradeEnv.waitFile(t, "shared/barriers/verifier.start_response.reached.json")
	cancel()
	<-done
	work, _, _ := gradeWork(t, e, id)
	if work.Launch == nil || work.Launch.Deadline.Sub(work.Launch.StartedAt) != time.Duration(ev.TimeoutMS)*time.Millisecond {
		t.Fatal("evaluator deadline not frozen")
	}
	// Both admission keys share one slot, including while Go is disconnected.
	if e.s.Admission.Count() != 1 {
		t.Fatal("grade missing reservation")
	}
	if ok, _ := e.s.Admission.Acquire("attempt:" + uuid.NewString()); ok {
		t.Fatal("execute bypassed grade occupancy")
	}
	if err := e.s.RestoreAdmission(e.ctx, 1, e.h); err != nil {
		t.Fatal(err)
	}
	if e.s.Admission.Count() != 1 {
		t.Fatal("startup did not restore grade reservation")
	}
	creator := runner.HarborProject(e.s.DeploymentID, work.Run.Owner, "supervisor")
	killTrial := `import os,signal; from pathlib import Path; pids=[int(p.name) for p in Path('/proc').iterdir() if p.name.isdigit() and b'--trial' in (p/'cmdline').read_bytes().split(b'\0')]; assert len(pids)==1; os.kill(pids[0],signal.SIGKILL)`
	cli := runner.DockerCLI{}
	if _, err := cli.Run(e.ctx, nil, "exec", creator, "python", "-c", killTrial); err != nil {
		t.Fatal(err)
	}
	gradeEnv.waitFile(t, "shared/watchdog-cleanup.json")
	raw, err := os.ReadFile(filepath.Join(root, "shared/watchdog-cleanup.json"))
	if err != nil || !strings.Contains(string(raw), "children_stopped") {
		t.Fatal("independent cleanup failed", string(raw), err)
	}
	if _, err = cli.Run(e.ctx, nil, "wait", creator); err != nil {
		t.Fatal(err)
	}
	if e.s.Admission.Count() != 1 {
		t.Fatal("watchdog released unconfirmed capacity")
	}
	proof := map[string]json.RawMessage{}
	for _, role := range []string{"supervisor", "verifier"} {
		name := runner.HarborProject(e.s.DeploymentID, work.Run.Owner, role)
		if role != "supervisor" {
			name += "-main"
		}
		raw, err = cli.Run(e.ctx, nil, "inspect", "--format", "{{json .State}}", name)
		var state struct {
			Running    bool
			FinishedAt time.Time
		}
		if err != nil || json.Unmarshal(raw, &state) != nil || state.Running || state.FinishedAt.IsZero() {
			t.Fatal("Docker stop unproven", role, string(raw), err)
		}
		proof[role] = raw
	}
	data, _ := json.MarshalIndent(proof, "", "  ")
	if err = os.WriteFile(filepath.Join(root, "grade-kill-proof.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = e.s.ReconcileGrades(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	view, err := e.s.Grade(e.ctx, id, "", 100)
	if err != nil || view.State != domain.Failed || len(view.Scores) != 0 || !view.ResourcesStopped || e.s.Admission.Count() != 0 {
		t.Fatal(view, err)
	}
	if err = e.s.ExecuteGrade(e.ctx, id, job, noComplete); err != nil {
		t.Fatal(err)
	}
	assertNoGradeAgent(t, e, id, root)
	e.h.Control = control
	retry := createVerifierGrade(t, e, ev, id, true)
	_, job, retryRoot := gradeWork(t, e, retry)
	if err = e.s.ExecuteGrade(e.ctx, retry, job, noComplete); err != nil {
		t.Fatal(err)
	}
	view, err = e.s.Grade(e.ctx, retry, "", 100)
	if err != nil || view.State != domain.Succeeded || view.RetryOf == nil || *view.RetryOf != id || len(view.Scores) != 1 || string(view.Scores[0].Value) != "true" {
		t.Fatal(view, err)
	}
	assertNoGradeAgent(t, e, retry, retryRoot)
}
