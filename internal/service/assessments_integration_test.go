//go:build integration

package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
)

func assessmentInput(t *testing.T, e *executionEnvV2) service.AssessmentInput {
	t.Helper()
	experiment, err := store.New(e.s.Pool).SampleExperiment(e.ctx, e.e.Attempt.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return service.AssessmentInput{ExperimentID: experiment.ID}
}
func assessmentReport(t *testing.T, e *executionEnvV2, key string, in service.AssessmentInput) evaluation.AssessmentReport {
	t.Helper()
	created, err := e.s.CreateAssessment(e.ctx, key, in)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.s.Assessment(e.ctx, created.Body.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := domain.CanonicalJSON(r.Manifest)
	if domain.SHA256(raw) != r.ManifestSHA256 || r.ManifestSHA256 != created.Body.ManifestSHA256 {
		t.Fatal("manifest hash")
	}
	return r
}
func assessmentRule(t *testing.T, e *executionEnvV2, id string, job int64, cost string) {
	t.Helper()
	e.s.Harbor = &controlLifecycleV2{ensure: func(ctx context.Context, work runner.ExecutionV2) (runner.ResultV2, error) {
		for _, action := range []runner.ControlAction{runner.ControlLaunch, runner.ControlStop} {
			if err := e.s.GuardExecutionV2(ctx, work, action, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
				return runner.ObservationV2{State: map[runner.ControlAction]string{runner.ControlLaunch: "prepared", runner.ControlStop: "stopped"}[action]}, nil
			}); err != nil {
				return runner.ResultV2{}, err
			}
		}
		r := ruleResult(t, work)
		base := r.InitialEvaluation.Scores[0]
		for key, v := range map[string]struct {
			Type  string
			Value string
			Unit  string
		}{"cost.known_usd": {"decimal", `"` + cost + `"`, "USD"}, "cost.known_units": {"number", "1", "count"}, "cost.unknown_units": {"number", "0", "count"}, "cost.coverage_state": {"category", `"complete"`, "category"}, "latency.agent_ms": {"number", "10", "ms"}} {
			s := base
			s.ID = uuid.NewString()
			s.MetricKey = key
			s.ValueType = v.Type
			s.Value = json.RawMessage(v.Value)
			s.Unit = v.Unit
			r.InitialEvaluation.Scores = append(r.InitialEvaluation.Scores, s)
		}
		return runner.SealResultV2(r, work.Run)
	}}
	if err := e.s.ExecuteGrade(e.ctx, id, job, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
}
func finishAssessmentRule(t *testing.T, e *executionEnvV2, cost string) {
	t.Helper()
	g, _, job := automaticGrade(t, e)
	assessmentRule(t, e, g.ID, job, cost)
}
func stableAssessment(t *testing.T, e *executionEnvV2, old evaluation.AssessmentReport) {
	t.Helper()
	now, err := e.s.Assessment(e.ctx, old.ID)
	if err != nil || !reflect.DeepEqual(old, now) {
		t.Fatal("sealed response drifted", err)
	}
}

func TestAssessmentPartialFreezeMetricSelectionAndConcurrentReplay(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", false)
	in := assessmentInput(t, e)
	if _, err := e.s.CreateAssessment(e.ctx, "pending", in); err == nil {
		t.Fatal("running execution sealed")
	}
	in.Partial = true
	partial := assessmentReport(t, e, "partial", in)
	s := partial.Summaries[e.e.Run.Snapshot.ProfileID]
	if s.Buckets["pending"] != 1 || s.Planned.Value != nil || partial.Manifest.Items[0].State != domain.Running {
		t.Fatal(s)
	}
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	in.Partial = false
	if _, err := e.s.CreateAssessment(e.ctx, "pending-rule", in); err == nil {
		t.Fatal("queued rule sealed")
	}
	finishAssessmentRule(t, e, "0.10")
	full := assessmentReport(t, e, "full", in)
	exports := func(id string) map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, format := range []string{"markdown", "json"} {
			file, err := e.s.AssessmentExport(e.ctx, id, format)
			if err != nil {
				t.Fatal(err)
			}
			out[format] = string(file.Data)
		}
		return out
	}
	partialBytes, fullBytes := exports(partial.ID), exports(full.ID)
	if !strings.Contains(partialBytes["markdown"], "（部分结果）") || !strings.Contains(partialBytes["json"], `"partial": true`) {
		t.Fatal("partial export missing cutoff state")
	}
	s = full.Summaries[e.e.Run.Snapshot.ProfileID]
	if s.F != 1 || s.P != 0 || s.SelectedCost.KnownUSD != "0.1" || s.OperationCost.KnownUSD != "0.1" || s.OtherCosts["deterministic_verification"].Coverage != "unknown" {
		t.Fatal(s)
	}
	stableAssessment(t, e, partial)
	g, run, _ := automaticGrade(t, e)
	created, err := e.s.CreateGrade(e.ctx, e.e.Attempt.ID, "new-rule", service.GradeInput{Mode: "trace_rule", EvaluatorID: g.EvaluatorRevisionID, TraceRevisionID: run.Run.Grading.Trace.ID, ParentID: g.ID, Reason: "corrected cost"})
	if err != nil {
		t.Fatal(err)
	}
	var job int64
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT river_job_id FROM grade_work WHERE grade_run_id=$1`, created.Body.ID).Scan(&job); err != nil {
		t.Fatal(err)
	}
	assessmentRule(t, e, created.Body.ID, job, "0.20")
	in.Selections = []service.AssessmentSelection{{SampleID: e.e.Attempt.TaskID, Metrics: []service.MetricOverride{{Metric: "cost.known_usd", GradeID: created.Body.ID, Reason: "corrected accounting"}}}}
	changed := assessmentReport(t, e, "cost-replacement", in)
	page, err := e.s.ReportHistory(e.ctx, in.ExperimentID, service.PageInput{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != changed.ID || page.NextCursor == "" {
		t.Fatal("sealed report history", page, err)
	}
	page, err = e.s.ReportHistory(e.ctx, in.ExperimentID, service.PageInput{Limit: 2, Cursor: page.NextCursor})
	if err != nil || len(page.Items) != 2 || page.Items[0].ID != full.ID || page.Items[1].ID != partial.ID || !page.Items[1].Partial || page.NextCursor != "" {
		t.Fatal("older sealed reports", page, err)
	}
	if changed.Summaries[e.e.Run.Snapshot.ProfileID].SelectedCost.KnownUSD != "0.2" || changed.Manifest.Items[0].Metric("cost.known_usd").DefaultGradeID != g.ID {
		t.Fatal("metric selection", changed)
	}
	stableAssessment(t, e, full)
	if !reflect.DeepEqual(partialBytes, exports(partial.ID)) || !reflect.DeepEqual(fullBytes, exports(full.ID)) || reflect.DeepEqual(fullBytes, exports(changed.ID)) {
		t.Fatal("later scoring changed a sealed export or the new selection was ignored")
	}
	in.Selections = nil
	var wg sync.WaitGroup
	ids := make(chan string, 2)
	failures := make(chan error, 2)
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := e.s.CreateAssessment(e.ctx, "concurrent", in)
			ids <- v.Body.ID
			failures <- err
		}()
	}
	wg.Wait()
	close(ids)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	id := ""
	for v := range ids {
		if id != "" && v != id {
			t.Fatal("duplicate assessment")
		}
		id = v
	}
	in.Partial = true
	if _, err = e.s.CreateAssessment(e.ctx, "concurrent", in); err == nil {
		t.Fatal("idempotency conflict accepted")
	}
	for _, query := range []string{`UPDATE assessments SET cutoff=now() WHERE id=$1`, `DELETE FROM assessments WHERE id=$1`, `UPDATE assessment_items SET missing_state='changed' WHERE assessment_id=$1`, `DELETE FROM assessment_metric_selections WHERE assessment_id=$1`} {
		if _, err = e.s.Pool.Exec(e.ctx, query, full.ID); err == nil {
			t.Fatal("mutable assessment", query)
		}
	}
	bad := full
	bad.ID = uuid.NewString()
	bad.Manifest.Items = append([]evaluation.AssessmentItem{}, full.Manifest.Items...)
	bad.Manifest.Items[0].AttemptID = uuid.NewString()
	tx, err := e.s.Pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.New(tx).InsertAssessment(e.ctx, bad); err == nil {
		t.Fatal("foreign selection inserted")
	}
	_ = tx.Rollback(e.ctx)
	var count int
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM assessments WHERE state='draft'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("partial database publication", count, err)
	}
	server, err := api.NewServer("assessment-test-token", e.s, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v2/assessments/"+full.ID, nil)
	req.Header.Set("Authorization", "Bearer assessment-test-token")
	rec := httptest.NewRecorder()
	server.Handler.ServeHTTP(rec, req)
	var fromAPI evaluation.AssessmentReport
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &fromAPI) != nil || !reflect.DeepEqual(full, fromAPI) {
		t.Fatal("API/database report mismatch", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "credential_ref") {
		t.Fatal("private config exposed")
	}
	// The acceptance client's four-cell fixture consumes this exact cost projection.
	sample, err := os.ReadFile("../../testdata/vnext/acceptance/operation-costs.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := domain.CanonicalJSON(fromAPI.OperationCosts)
	if err != nil {
		t.Fatal(err)
	}
	want, err := domain.CanonicalJSON(json.RawMessage(sample))
	if err != nil || string(got) != string(want) {
		t.Fatalf("acceptance cost fixture differs from the sealed HTTP report: %s", got)
	}
	t.Run("acceptance_client", func(t *testing.T) {
		python := "python3"
		if runtime.GOOS == "windows" {
			python = "python"
		}
		if _, err := exec.LookPath(python); err != nil {
			t.Skip("Python 3 is required for the real acceptance client")
		}
		client := exec.CommandContext(e.ctx, python, "-c", `import json, sys
from verify_vnext_real import cost_fact
known, complete = cost_fact(json.load(sys.stdin))
print(known, complete)`)
		client.Dir = "../../scripts"
		client.Stdin = bytes.NewReader(rec.Body.Bytes())
		output, err := client.CombinedOutput()
		if err != nil || strings.TrimSpace(string(output)) != "0.1 True" {
			t.Fatalf("acceptance client on sealed HTTP response: %s (%v)", output, err)
		}
	})
}

func TestAssessmentFirstAttemptAndOperationCostsRemainFixed(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", false)
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	finishAssessmentRule(t, e, "0.10")
	in := assessmentInput(t, e)
	old := assessmentReport(t, e, "first", in)
	firstAttempt := e.e.Attempt.ID
	retry, err := e.s.RetrySample(e.ctx, e.e.Attempt.TaskID, "retry")
	if err != nil {
		t.Fatal(err)
	}
	during := assessmentReport(t, e, "during-retry", in)
	s := during.Summaries[e.e.Run.Snapshot.ProfileID]
	if s.F != 1 || !s.OperationInProgress || s.OperationCost.NTotal != 2 || s.OperationCost.KnownUSD != "0.1" || s.OperationCost.Coverage != "unknown" {
		t.Fatal(s)
	}
	a, err := store.New(e.s.Pool).Attempt(e.ctx, retry.Body.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	e.e, _, err = store.New(e.s.Pool).ExecutionV2(e.ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	e, result = gradeFixture(t, "succeeded", true, e)
	if err = e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	finishAssessmentRule(t, e, "0.20")
	defaultView := assessmentReport(t, e, "default-after-retry", in)
	if defaultView.Manifest.Items[0].AttemptID != firstAttempt || defaultView.Summaries[e.e.Run.Snapshot.ProfileID].F != 1 {
		t.Fatal("latest attempt silently selected")
	}
	in.Selections = []service.AssessmentSelection{{SampleID: e.e.Attempt.TaskID, AttemptID: e.e.Attempt.ID}}
	if _, err = e.s.CreateAssessment(e.ctx, "missing-reason", in); err == nil {
		t.Fatal("replacement without reason")
	}
	in.Selections[0].Reason = "inspect the explicit rerun"
	selected := assessmentReport(t, e, "rerun-view", in)
	s = selected.Summaries[e.e.Run.Snapshot.ProfileID]
	if s.P != 1 || s.N != 1 || s.SelectedCost.KnownUSD != "0.2" || s.OperationCost.KnownUSD != "0.3" || s.OperationCost.NTotal != 2 {
		t.Fatal("G03", s)
	}
	stableAssessment(t, e, old)
	stableAssessment(t, e, during)
}

func TestAssessmentExecutionPoliciesAndInterventionEvidence(t *testing.T) {
	for _, name := range []string{"timeout", "cancelled", "intervened", "verifier_error"} {
		t.Run(name, func(t *testing.T) {
			state := "succeeded"
			if name == "verifier_error" {
				state = "failed"
			}
			e, result := gradeFixture(t, state, true)
			if name == "timeout" {
				result.AgentExecution = &runner.AgentExecutionV2{State: domain.TimedOut, Error: &runner.ProtocolErrorV2{Category: "timeout", Stage: "agent", Message: "fixture"}}
				result, _ = runner.SealResultV2(result, e.e.Run)
			}
			if name == "cancelled" {
				if err := store.New(e.s.Pool).RequestCancellation(e.ctx, e.e.Attempt.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
				t.Fatal(err)
			}
			finishAssessmentRule(t, e, "0")
			in := assessmentInput(t, e)
			if name == "intervened" {
				in.Selections = []service.AssessmentSelection{{SampleID: e.e.Attempt.TaskID, Interventions: []evaluation.Intervention{{Kind: "manual_code_change", Reason: "human supplied correction", Evidence: []domain.EvidenceRef{{Kind: "input_manifest", ID: e.e.Attempt.ID, SHA256: e.e.Run.InputSHA256}}}}}}
			}
			r := assessmentReport(t, e, "policy", in)
			s := r.Summaries[e.e.Run.Snapshot.ProfileID]
			want := map[string]string{"timeout": "passed", "cancelled": "cancelled", "intervened": "intervened", "verifier_error": "error"}[name]
			if s.N != 1 || s.Buckets[want] != 1 {
				t.Fatal(s)
			}
			if name == "intervened" {
				next := assessmentReport(t, e, "later-default", assessmentInput(t, e))
				if next.Outcomes[e.e.Attempt.TaskID].Bucket != "intervened" {
					t.Fatal("intervention disappeared")
				}
				if _, err := e.s.Pool.Exec(e.ctx, `DELETE FROM attempt_interventions WHERE attempt_id=$1`, e.e.Attempt.ID); err == nil {
					t.Fatal("intervention mutable")
				}
				in.Selections[0].Interventions[0].Evidence[0].SHA256 = strings.Repeat("a", 64)
				if _, err := e.s.CreateAssessment(e.ctx, "foreign-evidence", in); err == nil {
					t.Fatal("unbound intervention accepted")
				}
			}
		})
	}
}

func TestAssessmentReadSnapshotDoesNotMixFinalization(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", true)
	tx, err := store.BeginRead(e.ctx, e.s.Pool)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	st := store.New(tx)
	if _, err = st.AssessmentCutoff(e.ctx); err != nil {
		t.Fatal(err)
	}
	before, err := st.AssessmentAttempts(e.ctx, e.e.Attempt.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	after, err := st.AssessmentAttempts(e.ctx, e.e.Attempt.TaskID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("mixed transaction snapshot", err)
	}
	live, err := store.New(e.s.Pool).AssessmentAttempts(e.ctx, e.e.Attempt.TaskID)
	if err != nil || live[0].Attempt.State == before[0].Attempt.State || len(live[0].Grades) == len(before[0].Grades) {
		t.Fatal("fixture did not advance", err)
	}
}
