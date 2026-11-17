//go:build integration

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func gradeFixture(t *testing.T, verifierState string, passed bool, reuse ...*executionEnvV2) (*executionEnvV2, runner.ResultV2) {
	t.Helper()
	return gradeFixtureWithSchema(t, verifierState, passed, "ATIF-v1.8", "ATIF-v1.8", reuse...)
}

func gradeFixtureWithSchema(t *testing.T, verifierState string, passed bool, manifestSchema, artifactSchema string, reuse ...*executionEnvV2) (*executionEnvV2, runner.ResultV2) {
	t.Helper()
	return gradeFixtureRecord(t, verifierState, passed, manifestSchema, artifactSchema, nil, reuse...)
}

func gradeFixtureRecord(t *testing.T, verifierState string, passed bool, manifestSchema, artifactSchema string, nativeRewards json.RawMessage, reuse ...*executionEnvV2) (*executionEnvV2, runner.ResultV2) {
	t.Helper()
	var e *executionEnvV2
	if len(reuse) > 0 {
		e = reuse[0]
	} else {
		e = newExecutionEnvV2(t, func(c *domain.CatalogRegistration) {
			c.Evaluators[0].Config = json.RawMessage(`{"reward_mapping":"binary_reward_v1"}`)
			if nativeRewards != nil {
				c.Evaluators[0].Config = json.RawMessage(`{"reward_mapping":"harbor_rewards_v1"}`)
			}
		})
	}
	e.claim(t)
	e.s.Harbor = &controlLifecycleV2{}
	if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlLaunch, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
		return runner.ObservationV2{State: "prepared"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlStop, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
		return runner.ObservationV2{State: "stopped"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	root, err := traceingest.OwnerRoot(e.s.DataRoot, "mvp", e.e.Run.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(root, "shared", "snapshots", "grade"), 0750); err != nil {
		t.Fatal(err)
	}
	candidate := func(role, name string, data []byte) traceingest.Candidate {
		t.Helper()
		p := "shared/snapshots/grade/" + name
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(p)), data, 0600); err != nil {
			t.Fatal(err)
		}
		id := uuid.NewString()
		return traceingest.Candidate{Artifact: domain.ArtifactV2{ID: id, Owner: e.e.Run.Owner, Role: role, Path: "published/" + id, Size: int64(len(data)), SHA256: domain.SHA256(data), State: "staged", RedactionVersion: "fixture"}, Name: name, SourcePath: p}
	}
	trace := candidate("atif", "trace.json", []byte(`{"schema_version":"`+artifactSchema+`","session_id":"root","agent":{"name":"fixture","version":"1"},"steps":[{"step_id":1,"source":"agent","message":"done"}]}`))
	value := any(passed)
	reward := 0
	if passed {
		reward = 1
	}
	var category any
	if verifierState == "failed" {
		value = nil
		category = "verifier_error"
	}
	report, _ := domain.CanonicalJSON(map[string]any{"schema": "acp.verifier/1", "verifier_revision": e.e.Run.Snapshot.Case.VerifierRevision, "contract": "binary_reward_v1", "state": verifierState, "passed": value, "rewards": map[string]int{"reward": reward}, "measurements": map[string]int{"latency.agent_ms": 10}, "error_category": category})
	if nativeRewards != nil {
		report, _ = domain.CanonicalJSON(map[string]any{"schema": "acp.verifier/2", "verifier_revision": e.e.Run.Snapshot.Case.VerifierRevision, "contract": domain.HarborRewards, "state": verifierState, "rewards": nativeRewards, "measurements": map[string]int{}, "error_category": category})
	}
	verifier := candidate("verifier_record", "verifier.json", report)
	m := traceingest.Manifest{Schema: "acp.collection/1", AttemptID: e.e.Attempt.ID, Converter: "fixture-1", ATIFSchema: manifestSchema, NativeDelivery: "terminal", Coverage: "complete", Reasons: []string{}, GuardrailEvents: []json.RawMessage{}, Sources: []domain.TraceSource{}, Artifacts: []traceingest.Candidate{trace, verifier}, TraceArtifactID: trace.Artifact.ID}
	data, _ := domain.CanonicalJSON(m)
	if err = os.WriteFile(filepath.Join(root, "shared", "collection.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := (runner.FakeV2{}).Result(e.e.Run, false)
	if err != nil {
		t.Fatal(err)
	}
	return e, r
}
func completeGradeNoop(context.Context, pgx.Tx) error { return nil }

func TestNativeRewardPublication(t *testing.T) {
	rewards := json.RawMessage(`{"coverage":0.75,"tests":4}`)
	e, result := gradeFixtureRecord(t, "succeeded", false, "ATIF-v1.8", "ATIF-v1.8", rewards)
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	g, err := e.s.Grade(e.ctx, e.e.Run.InitialGradeID, "", 100)
	if err != nil || g.State != domain.Succeeded || len(g.Scores) != 1 || g.Scores[0].Status != "not_supported" || string(g.Scores[0].Value) != "null" {
		t.Fatal(g, err)
	}
	ref := g.Scores[0].Evidence[0]
	file, err := e.s.ArtifactV2(e.ctx, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var record map[string]json.RawMessage
	raw, err := io.ReadAll(file)
	if err != nil || json.Unmarshal(raw, &record) != nil || string(record["rewards"]) != string(rewards) || record["passed"] != nil || ref.Pointer != "/rewards" {
		t.Fatal(string(raw), err)
	}
}

func TestWorkerEvidenceFromConfiguredRoot(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", true)
	id := e.e.Attempt.ID
	root, err := traceingest.OwnerRoot(e.s.DataRoot, e.e.Attempt.DeploymentID, e.e.Run.Owner)
	if err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(root, "shared", "spool")
	if err = os.MkdirAll(spool, 0750); err != nil {
		t.Fatal(err)
	}
	event := []byte(`{"attempt_id":"` + id + `","source_id":"platform:agent:epoch-1","schema":"acp.trace/1","source_seq":0}` + "\n")
	if err = os.WriteFile(filepath.Join(spool, "agent.jsonl"), event, 0600); err != nil {
		t.Fatal(err)
	}
	if err = e.s.CollectLiveEvidence(e.ctx, e.e); err != nil {
		t.Fatal(err)
	}
	page, err := e.s.TraceEvents(e.ctx, id, 0, 10)
	if err != nil || len(page.Items) != 1 {
		t.Fatal(page, err)
	}
	if err = e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	view, err := e.s.AttemptV2(e.ctx, id)
	if err != nil || view.ScoreStatus != "valid" || len(view.Artifacts) == 0 {
		t.Fatal(view, err)
	}
	for _, a := range view.Artifacts {
		file, err := e.s.ArtifactV2(e.ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		file.Close()
	}
}
func automaticGrade(t *testing.T, e *executionEnvV2) (domain.GradeRun, runner.ExecutionV2, int64) {
	t.Helper()
	var id string
	var job int64
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT g.id,w.river_job_id FROM grade_runs g JOIN grade_work w ON w.grade_run_id=g.id WHERE attempt_id=$1 AND trigger='rule'`, e.e.Attempt.ID).Scan(&id, &job); err != nil {
		t.Fatal(err)
	}
	g, err := store.New(e.s.Pool).Grade(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.New(e.s.Pool).GradeExecution(e.ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	return g, run, job
}

func TestGradeATIF17AndHistoricalEvaluator(t *testing.T) {
	e, result := gradeFixtureWithSchema(t, "succeeded", true, "ATIF-v1.7", "ATIF-v1.7")
	st := store.New(e.s.Pool)
	current := evaluation.Rules(e.e.Run.ExecutorImage)
	legacy := current
	legacy.Revision = evaluation.RulesRevision + "-" + domain.SHA256([]byte(legacy.Image))[:12]
	legacy.ID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("acp/"+legacy.Revision)).String()
	legacy.Requirements = json.RawMessage(`{"atif":"ATIF-v1.8","offline":true}`)
	if err := st.RegisterEvaluator(e.ctx, legacy); err != nil {
		t.Fatal(err)
	}
	list, err := e.s.GradeEvaluators(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, ev := range list {
		counts[ev.ID]++
	}
	if current.ID == legacy.ID || counts[current.ID] != 1 || counts[legacy.ID] != 1 {
		t.Fatal("both immutable revisions must be selectable before the next attempt")
	}
	if err = e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	g, work, _ := automaticGrade(t, e)
	trace := work.Run.Grading.Trace
	if g.State != domain.Queued || g.EvaluatorRevisionID != current.ID || trace.ATIFSchema != "ATIF-v1.7" || len(work.Run.Grading.Nodes) != 1 {
		t.Fatal("automatic grade lost its evaluator, schema or step", g.State, trace)
	}
	in := service.GradeInput{Mode: "trace_rule", EvaluatorID: legacy.ID, TraceRevisionID: trace.ID, ParentID: e.e.Run.InitialGradeID, Reason: "Regrade frozen v1.7 input"}
	_, err = e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "legacy-rule-input", in)
	var failure *service.Error
	if !errors.As(err, &failure) || failure.Status != 422 || failure.Code != "evidence_insufficient" {
		t.Fatal("old evaluator must retain its v1.8-only contract", err)
	}
	in.EvaluatorID = current.ID
	created, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "compatible-rule-input", in)
	if err != nil || created.Body.State != domain.Queued {
		t.Fatal(created, err)
	}
}

func TestGradeUsesRulesInstalledInFrozenImage(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", true)
	registered := evaluation.Rules(e.e.Run.ExecutorImage)
	registered.CodeSHA256 = evaluation.RuleCodeHashes[1]
	registered.Revision = "acp-rules-3-" + domain.SHA256([]byte(registered.Image))[:12] + "-" + domain.SHA256(registered.Requirements)[:12]
	registered.ID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("acp/"+registered.Revision)).String()
	if err := store.New(e.s.Pool).RegisterEvaluator(e.ctx, registered); err != nil {
		t.Fatal(err)
	}
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	grade, _, _ := automaticGrade(t, e)
	if grade.EvaluatorRevisionID != registered.ID || grade.State != domain.Queued {
		t.Fatal("frozen image should receive its installed evaluator", grade)
	}
}

func TestGradeRejectsMismatchedATIFSchema(t *testing.T) {
	e, result := gradeFixtureWithSchema(t, "succeeded", true, "ATIF-v1.8", "ATIF-v1.7")
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	var category string
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT error_category FROM grade_runs WHERE attempt_id=$1 AND trigger='rule' AND state='failed'`, e.e.Attempt.ID).Scan(&category); err != nil || category != "evidence_insufficient" {
		t.Fatal("mislabeled evidence entered grading", category, err)
	}
}

func TestGradeInitialAtomicPublication(t *testing.T) {
	for _, tc := range []struct{ name, status, value string }{
		{"pass", "valid", "true"}, {"false", "valid", "false"}, {"unregistered_mapping", "not_supported", "null"},
		{"verifier_error", "missing", ""}, {"timeout_pass", "valid", "true"}, {"cancelled_pass", "valid", "true"},
	} {
		name := tc.name
		t.Run(name, func(t *testing.T) {
			state := "succeeded"
			if name == "verifier_error" {
				state = "failed"
			}
			var fixture []*executionEnvV2
			if name == "unregistered_mapping" {
				fixture = append(fixture, newExecutionEnvV2(t))
			}
			e, r := gradeFixture(t, state, name != "false", fixture...)
			if name == "timeout_pass" {
				r.AgentExecution = &runner.AgentExecutionV2{State: domain.TimedOut, Error: &runner.ProtocolErrorV2{Category: "timeout", Stage: "agent", Message: "fixture timeout"}}
				r, _ = runner.SealResultV2(r, e.e.Run)
			}
			if name == "cancelled_pass" {
				if err := store.New(e.s.Pool).RequestCancellation(e.ctx, e.e.Attempt.ID); err != nil {
					t.Fatal(err)
				}
			}
			failure := errors.New("injected commit-boundary failure")
			err := e.s.FinalizeV2(e.ctx, e.e, r, func(context.Context, pgx.Tx) error { return failure })
			if !errors.Is(err, failure) {
				t.Fatal(err)
			}
			var count int
			if err = e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM scores`).Scan(&count); err != nil || count != 0 {
				t.Fatal("partial publication", count, err)
			}
			if e.current(t).Attempt.State.Terminal() {
				t.Fatal("attempt escaped rollback")
			}
			if err = e.s.FinalizeV2(e.ctx, e.e, r, completeGradeNoop); err != nil {
				t.Fatal(err)
			}
			original := e.current(t).Attempt.Result
			if err = e.s.FinalizeV2(e.ctx, e.e, r, completeGradeNoop); err != nil {
				t.Fatal(err)
			}
			view, err := e.s.Grade(e.ctx, e.e.Run.InitialGradeID, "", 100)
			if err != nil {
				t.Fatal(err)
			}
			if string(view.State) != state || !view.ResourcesStopped {
				t.Fatal(view)
			}
			attempt, err := e.s.AttemptV2(e.ctx, e.e.Attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.ScoreStatus != tc.status {
				t.Fatalf("attempt score status %q, want %q", attempt.ScoreStatus, tc.status)
			}
			if name == "verifier_error" {
				if len(view.Scores) != 0 || e.current(t).Attempt.State != domain.Succeeded {
					t.Fatal("verifier failure contaminated execution", view)
				}
			} else if len(view.Scores) != 1 || view.Scores[0].Status != tc.status || string(view.Scores[0].Value) != tc.value {
				t.Fatal(view)
			}
			want := domain.Succeeded
			if name == "timeout_pass" {
				want = domain.TimedOut
			}
			if name == "cancelled_pass" {
				want = domain.Cancelled
			}
			if e.current(t).Attempt.State != want {
				t.Fatal("execution state lost")
			}
			g, _, _ := automaticGrade(t, e)
			if g.State != domain.Queued || e.s.Admission.Count() != 0 {
				t.Fatal("rules/capacity", g)
			}
			if string(original) != string(e.current(t).Attempt.Result) {
				t.Fatal("replay changed attempt")
			}
			if err = e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM grade_runs WHERE attempt_id=$1`, e.e.Attempt.ID).Scan(&count); err != nil || count != 2 {
				t.Fatal("duplicate grade", count, err)
			}
		})
	}
}

func ruleResult(t *testing.T, e runner.ExecutionV2) runner.ResultV2 {
	t.Helper()
	a := e.Run.Grading.Artifacts[0]
	r := runner.LostResultV2(e.Run, "execution_lost")
	r.InitialEvaluation = runner.EvaluationV2{GradeRunID: e.Run.Owner.ID, State: domain.Succeeded, Scores: []domain.Score{{ID: uuid.NewSHA1(uuid.MustParse(e.Run.Owner.ID), []byte("count")).String(), GradeRunID: e.Run.Owner.ID, MetricKey: "tool.call_count", MetricVersion: "1", TargetKind: "attempt", TargetKey: e.Run.AttemptID, Status: "valid", ValueType: "number", Value: json.RawMessage(`0`), Unit: "count", Source: "rule", ProducerRevision: e.Run.Grading.Evaluator.Name + "@" + e.Run.Grading.Evaluator.Revision, Evidence: []domain.EvidenceRef{{Kind: "artifact", ID: a.ID, SHA256: a.SHA256}}, CreatedAt: time.Now().UTC()}}}
	r.ArtifactManifest = e.Run.Grading.Artifacts
	r.Collection.State = "complete"
	for _, a := range r.ArtifactManifest {
		r.Collection.TotalBytes += a.Size
	}
	r, err := runner.SealResultV2(r, e.Run)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestGradeWorkerSharesCapacityPublishesOnceAndKeepsHistory(t *testing.T) {
	e, r := gradeFixture(t, "succeeded", true)
	if err := e.s.FinalizeV2(e.ctx, e.e, r, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	g, execution, job := automaticGrade(t, e)
	original := e.current(t).Attempt.Result
	old := observability.Default
	observability.Default = observability.New()
	defer func() { observability.Default = old }()
	ensures := 0
	e.s.Harbor = &controlLifecycleV2{ensure: func(ctx context.Context, work runner.ExecutionV2) (runner.ResultV2, error) {
		ensures++
		if work.Run.Owner.Kind != "grade" || work.Run.AttemptID != e.e.Attempt.ID {
			t.Fatal("agent execution changed")
		}
		if err := e.s.GuardExecutionV2(ctx, work, runner.ControlLaunch, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
			return runner.ObservationV2{State: "prepared"}, nil
		}); err != nil {
			return runner.ResultV2{}, err
		}
		if err := e.s.GuardExecutionV2(ctx, work, runner.ControlStop, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
			return runner.ObservationV2{State: "stopped"}, nil
		}); err != nil {
			return runner.ResultV2{}, err
		}
		return ruleResult(t, work), nil
	}}
	e.s.Admission.Acquire("attempt:" + uuid.NewString())
	if err := e.s.ExecuteGrade(e.ctx, g.ID, job, completeGradeNoop); err == nil || ensures != 0 {
		t.Fatal("capacity was exceeded", err)
	}
	for _, id := range e.s.Admission.KnownOwners() {
		e.s.Admission.Release(id)
	}
	failure := errors.New("commit failed")
	if err := e.s.ExecuteGrade(e.ctx, g.ID, job, func(context.Context, pgx.Tx) error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	before, err := store.New(e.s.Pool).Grade(e.ctx, g.ID)
	if err != nil || before.State != domain.Running {
		t.Fatal(before, err)
	}
	// Delivery recovers the sealed same-owner result; it must not create again.
	e.s.Harbor = &controlLifecycleV2{ensure: func(context.Context, runner.ExecutionV2) (runner.ResultV2, error) {
		return ruleResult(t, execution), nil
	}}
	if err = e.s.ExecuteGrade(e.ctx, g.ID, job, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	if err = e.s.ExecuteGrade(e.ctx, g.ID, job, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	view, err := e.s.Grade(e.ctx, g.ID, "", 100)
	if err != nil || view.State != domain.Succeeded || len(view.Scores) != 1 || e.s.Admission.Count() != 0 {
		t.Fatal(view, err)
	}
	metrics, err := observability.Default.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, metric := range metrics {
		if metric.GetName() == "acp_scores_published_total" && metric.Metric[0].GetCounter().GetValue() != 1 {
			t.Fatal("replay or rollback counted published scores", metric)
		}
	}
	var count int
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM attempts WHERE task_id=$1`, e.e.Attempt.TaskID).Scan(&count); err != nil || count != 1 || string(original) != string(e.current(t).Attempt.Result) {
		t.Fatal("regrade changed execution")
	}
	if _, err = e.s.Pool.Exec(e.ctx, `UPDATE scores SET value='1' WHERE grade_run_id=$1`, g.ID); err == nil {
		t.Fatal("score mutable")
	}
	if _, err = e.s.Pool.Exec(e.ctx, `UPDATE grade_runs SET input_sha256=repeat('c',64) WHERE id=$1`, g.ID); err == nil {
		t.Fatal("grade mutable")
	}
	in := service.GradeInput{Mode: "trace_rule", EvaluatorID: g.EvaluatorRevisionID, TraceRevisionID: execution.Run.Grading.Trace.ID, ParentID: g.ID, Reason: "Re-evaluate frozen evidence"}
	var wg sync.WaitGroup
	responses := make(chan service.GradeCreatedResponse, 2)
	failures := make(chan error, 2)
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "same-grade", in)
			responses <- out
			failures <- err
		}()
	}
	wg.Wait()
	close(responses)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	var createdID string
	for out := range responses {
		if createdID != "" && createdID != out.Body.ID {
			t.Fatal("duplicate request created two grades")
		}
		createdID = out.Body.ID
	}
	different, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "explicit-new-grade", in)
	if err != nil || different.Body.ID == createdID {
		t.Fatal("explicit new grade deduplicated", err)
	}
	in.Reason = "different body"
	if _, err = e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "same-grade", in); err == nil {
		t.Fatal("idempotency conflict accepted")
	}
	_, err = e.s.Grade(e.ctx, g.ID, createdID+"/"+view.Scores[0].ID, 10)
	if err == nil {
		t.Fatal("foreign cursor accepted")
	}
}

func TestGradeEvidenceRejectionAndFailedRetry(t *testing.T) {
	e, r := gradeFixture(t, "succeeded", true)
	if err := e.s.FinalizeV2(e.ctx, e.e, r, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	g, work, job := automaticGrade(t, e)
	e.s.Harbor = &controlLifecycleV2{ensure: func(ctx context.Context, work runner.ExecutionV2) (runner.ResultV2, error) {
		err := e.s.GuardExecutionV2(ctx, work, runner.ControlStop, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
			return runner.ObservationV2{State: "stopped"}, nil
		})
		if err != nil {
			return runner.ResultV2{}, err
		}
		return runner.SealResultV2(runner.LostResultV2(work.Run, "execution_lost"), work.Run)
	}}
	if err := e.s.ExecuteGrade(e.ctx, g.ID, job, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	in := service.GradeInput{Mode: "trace_rule", EvaluatorID: g.EvaluatorRevisionID, TraceRevisionID: work.Run.Grading.Trace.ID, ParentID: g.ID, Reason: "Retry failed grading", Retry: true}
	empty := in
	empty.TraceRevisionID = ""
	if _, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "missing-trace-selection", empty); err == nil {
		t.Fatal("missing trace selection accepted")
	} else {
		var failure *service.Error
		if !errors.As(err, &failure) || failure.Status != 422 || failure.Code != "invalid_input" {
			t.Fatal(err)
		}
	}
	// Registered schema revisions share the installed offline rule code but
	// freeze different configurations in new grade inputs.
	ev := work.Run.Grading.Evaluator
	ev.ID = uuid.NewString()
	ev.Revision += "-schemas"
	ev.Config = json.RawMessage(`{"mode":"trace_rule","tool_schemas":{"f":{"draft":"2020-12","version":"1","schema":{"type":"object"}}}}`)
	if err := store.New(e.s.Pool).RegisterEvaluator(e.ctx, ev); err != nil {
		t.Fatal(err)
	}
	variant := in
	variant.EvaluatorID = ev.ID
	variant.Retry = false
	registered, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "registered-rule-schema", variant)
	if err != nil {
		t.Fatal(err)
	}
	registeredGrade, err := store.New(e.s.Pool).Grade(e.ctx, registered.Body.ID)
	if err != nil {
		t.Fatal(err)
	}
	registeredWork, err := store.New(e.s.Pool).GradeExecution(e.ctx, registeredGrade)
	if err != nil || registeredWork.Run.Grading.Evaluator.ID != ev.ID {
		t.Fatal("schema revision not frozen", err)
	}
	created, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "retry-failed", in)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := store.New(e.s.Pool).Grade(e.ctx, created.Body.ID)
	if err != nil || retry.RetryOf == nil || *retry.RetryOf != g.ID || retry.ParentID == nil || *retry.ParentID != g.ID {
		t.Fatal(retry, err)
	}
	original, err := e.s.Grade(e.ctx, g.ID, "", 100)
	if err != nil || original.State != domain.Failed || len(original.Scores) != 0 {
		t.Fatal(original, err)
	}
	a := work.Run.Grading.Artifacts[0]
	root, _ := traceingest.OwnerRoot(e.s.DataRoot, "mvp", a.Owner)
	if err = os.Remove(filepath.Join(root, filepath.FromSlash(a.Path))); err != nil {
		t.Fatal(err)
	}
	if _, err = e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "missing-evidence", in); err == nil {
		t.Fatal("missing evidence accepted")
	} else {
		var failure *service.Error
		if !errors.As(err, &failure) || failure.Code != "evidence_insufficient" || failure.Status != 422 {
			t.Fatal(err)
		}
	}
	// Replaying an accepted request remains stable after evidence retention loss.
	same, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "retry-failed", in)
	if err != nil || same.Body.ID != created.Body.ID {
		t.Fatal(same, err)
	}
}

func TestGradeRiverCompletionAndQueuedRecoveryIsolation(t *testing.T) {
	e, r := gradeFixture(t, "succeeded", true)
	if err := e.s.FinalizeV2(e.ctx, e.e, r, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	g, _, job := automaticGrade(t, e)
	e.s.Harbor = &controlLifecycleV2{recover: func(context.Context, runner.ExecutionV2) (runner.ResultV2, bool, error) {
		return runner.ResultV2{}, false, &runner.CleanupError{}
	}}
	if _, err := e.s.ReconcileGrades(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	current, err := store.New(e.s.Pool).Grade(e.ctx, g.ID)
	if err != nil || current.State != domain.Queued || e.s.Admission.Count() != 0 {
		t.Fatal("queued inspection consumed capacity", current, err)
	}
	e.s.Harbor = &controlLifecycleV2{ensure: func(ctx context.Context, work runner.ExecutionV2) (runner.ResultV2, error) {
		err := e.s.GuardExecutionV2(ctx, work, runner.ControlStop, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
			return runner.ObservationV2{State: "stopped"}, nil
		})
		if err != nil {
			return runner.ResultV2{}, err
		}
		return ruleResult(t, work), nil
	}}
	client, err := queue.NewWorkerClient(e.s.Pool, e.s, 1)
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
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var state, jobState string
		var scores int
		var sealed bool
		err = e.s.Pool.QueryRow(e.ctx, `SELECT g.state,j.state,(SELECT count(*) FROM scores WHERE grade_run_id=g.id),w.result IS NOT NULL FROM grade_runs g JOIN grade_work w ON w.grade_run_id=g.id JOIN river_job j ON j.id=w.river_job_id WHERE g.id=$1 AND j.id=$2`, g.ID, job).Scan(&state, &jobState, &scores, &sealed)
		if err != nil {
			t.Fatal(err)
		}
		if state == "succeeded" {
			if jobState != "completed" || scores != 1 || !sealed {
				t.Fatal("grade and queue publication not atomic", state, jobState, scores, sealed)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("River grade did not complete")
}
