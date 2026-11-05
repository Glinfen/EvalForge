//go:build integration

package api_test

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"github.com/google/uuid"
)

const batchesPath = "/api/v1/evaluation-batches"

// Fixed grading-error/retry results exercise aggregation independently of model
// behavior. Production fake protocol_error remains verdict=not_run.
type batchFixtureRunner struct {
	runner.Runner
	errorCase string
}

func (f batchFixtureRunner) EnsureResult(ctx context.Context, e runner.Execution) (runner.Result, error) {
	r, err := f.Runner.EnsureResult(ctx, e)
	if err != nil {
		return r, err
	}
	if e.Attempt.Ordinal > 1 {
		zero := 0
		r.State, r.Verdict, r.ErrorCategory = domain.Succeeded, domain.Passed, nil
		r.CLIExitCode, r.VerifierExitCode = &zero, &zero
	} else if e.Task.CaseID == f.errorCase && e.Snapshot.Config.Scenarios[e.Task.CaseID] == "protocol_error" {
		category := "verifier_error"
		r.State, r.Verdict, r.ErrorCategory = domain.Failed, domain.Error, &category
	}
	return r, nil
}
func createBatch(t *testing.T, s *api.Server, input service.BatchInput, key string) service.BatchCreated {
	t.Helper()
	var b service.BatchCreated
	call(t, s, "POST", batchesPath, input, key, 202, &b)
	return b
}
func getBatch(t *testing.T, s *api.Server, id string) service.BatchView {
	t.Helper()
	var b service.BatchView
	call(t, s, "GET", batchesPath+"/"+id, nil, "", 200, &b)
	return b
}
func assertBatchCounts(t *testing.T, b service.BatchView) {
	t.Helper()
	s := b.Summary
	if s.Total != len(b.Items) || s.Total != s.Pending+s.Passed+s.Failed+s.Error+s.NotRun || s.KnownCostSamples+s.UnknownCostSamples != s.Total || s.PassRateDenominator != s.Total {
		t.Fatalf("inconsistent counts: %+v", s)
	}
	counts := map[domain.Verdict]int{}
	pending := 0
	for _, item := range b.Items {
		if !item.State.Terminal() {
			pending++
		} else {
			counts[item.Verdict]++
		}
	}
	if pending != s.Pending || counts[domain.Passed] != s.Passed || counts[domain.TestFailed] != s.Failed || counts[domain.Error] != s.Error || counts[domain.NotRun] != s.NotRun {
		t.Fatalf("details and summary are from different snapshots: %+v", b)
	}
	if s.Pending > 0 && s.PassRate != nil {
		t.Fatal("unfinished batch exposed final pass rate")
	}
}

func TestHTTPBatchLifecycleAndComparison(t *testing.T) {
	e := testutil.New(t)
	e.Service.Runner = batchFixtureRunner{e.Service.Runner, e.Dataset.Manifest.Tasks[2].ID}
	s := server(t, e.Service)
	p := e.Profiles[1]
	p.Revision = "task07-regression"
	p.Config.Scenarios[e.Dataset.Manifest.Tasks[0].ID] = "test_failure"
	p, err := store.New(e.Service.Pool).SeedProfile(e.Context, p)
	if err != nil {
		t.Fatal(err)
	}
	input := service.BatchInput{DatasetVersionID: e.Dataset.ID, ProfileID: e.Profiles[0].ID}
	base := createBatch(t, s, input, "baseline")
	candidate := createBatch(t, s, service.BatchInput{DatasetVersionID: e.Dataset.ID, ProfileID: p.ID}, "candidate")
	before := getBatch(t, s, base.BatchID)
	assertBatchCounts(t, before)
	if before.State != "running" || before.Summary.Pending != 6 || before.Summary.NotRun != 0 || before.Summary.PassRate != nil || before.Summary.AverageDurationMS != nil {
		t.Fatal(before)
	}
	var comparison service.BatchComparison
	call(t, s, "GET", batchesPath+"/"+candidate.BatchID+"/compare?baseline_id="+base.BatchID, nil, "", 200, &comparison)
	if comparison.Complete || comparison.PassRateDelta != nil {
		t.Fatal("unfinished comparison looked final")
	}
	e.Start(t, nil)
	testutil.Await(t, func() bool {
		b, c := getBatch(t, s, base.BatchID), getBatch(t, s, candidate.BatchID)
		assertBatchCounts(t, b)
		assertBatchCounts(t, c)
		return b.State == "completed" && c.State == "completed"
	})
	final := getBatch(t, s, base.BatchID)
	if final.Summary.Passed != 2 || final.Summary.Failed != 2 || final.Summary.Error != 1 || final.Summary.NotRun != 1 || final.Summary.UnknownCostSamples != 6 || final.Summary.KnownCostUSD != "0" || final.Summary.DurationSamples != 6 || math.Abs(*final.Summary.PassRate-2.0/6) > 1e-10 {
		t.Fatalf("invalid six-case score: %+v", final.Summary)
	}
	call(t, s, "GET", batchesPath+"/"+candidate.BatchID+"/compare?baseline_id="+base.BatchID, nil, "", 200, &comparison)
	if !comparison.Complete || len(comparison.Cases) != 6 || len(comparison.PassToFail) != 1 || comparison.PassToFail[0] != e.Dataset.Manifest.Tasks[0].ID || len(comparison.FailToPass) != 1 || comparison.FailToPass[0] != e.Dataset.Manifest.Tasks[1].ID || comparison.Candidate.Passed != 4 || comparison.PassRateDelta == nil || math.Abs(*comparison.PassRateDelta-2.0/6) > 1e-10 {
		t.Fatalf("invalid comparison: %+v", comparison)
	}
	// Successful user retry changes the Task's latest Attempt, never this batch.
	var original service.BatchCase
	for _, item := range final.Items {
		if item.Verdict == domain.TestFailed {
			original = item
			break
		}
	}
	var retry service.Created
	call(t, s, "POST", "/api/v1/tasks/"+original.TaskID+"/retry", nil, "batch-retry", 202, &retry)
	awaitTerminal(t, e, retry.AttemptID)
	a, err := store.New(e.Service.Pool).Attempt(e.Context, retry.AttemptID)
	if err != nil || a.Verdict != domain.Passed || a.Ordinal != 2 {
		t.Fatalf("retry fixture did not pass: %+v %v", a, err)
	}
	after := getBatch(t, s, base.BatchID)
	if after.Summary.Passed != final.Summary.Passed || after.Summary.Failed != final.Summary.Failed {
		t.Fatal("retry changed original batch score")
	}
	for _, item := range after.Items {
		if item.TaskID == original.TaskID && (item.AttemptID != original.AttemptID || item.Verdict != domain.TestFailed) {
			t.Fatal("batch followed latest attempt")
		}
	}
	// Default and explicit reversed sets hash identically, including UUID casing.
	for i := len(e.Dataset.Manifest.Tasks) - 1; i >= 0; i-- {
		input.CaseIDs = append(input.CaseIDs, e.Dataset.Manifest.Tasks[i].ID)
	}
	input.DatasetVersionID = strings.ToUpper(input.DatasetVersionID)
	input.ProfileID = strings.ToUpper(input.ProfileID)
	if replay := createBatch(t, s, input, "baseline"); replay != base {
		t.Fatal("completion or case ordering changed idempotency replay")
	}
	w := call(t, s, "GET", batchesPath+"/"+base.BatchID+"/results.csv", nil, "", 200, nil)
	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil || len(rows) != 7 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || !strings.Contains(w.Header().Get("Content-Disposition"), base.BatchID) {
		t.Fatalf("invalid CSV response: %v %s", err, w.Body.String())
	}
	for _, row := range rows[1:] {
		if row[0] != base.BatchID || row[5] != "fake" || row[15] != "" || row[16] != "unknown" {
			t.Fatal("CSV lost provenance or changed unknown costs", row)
		}
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct{ Content map[string]any }
		}
	}
	call(t, s, "GET", "/openapi.json", nil, "", 200, &spec)
	if spec.Paths[batchesPath+"/{id}/results.csv"]["get"].Responses["200"].Content["text/csv"] == nil {
		t.Fatal("CSV contract missing from OpenAPI")
	}
}

func TestHTTPBatchAtomicityAndConcurrentIdempotency(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	input := service.BatchInput{DatasetVersionID: e.Dataset.ID, ProfileID: e.Profiles[0].ID}
	// Fail after one complete task/attempt/job/item has been inserted, all in
	// this test's private schema. A failed batch must roll back every table.
	_, err := e.Service.Pool.Exec(e.Context, `CREATE FUNCTION fail_second_batch_item() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF (SELECT count(*) FROM batch_items WHERE batch_id=NEW.batch_id)=1 THEN RAISE EXCEPTION 'injected batch failure'; END IF; RETURN NEW; END; $$; CREATE TRIGGER test_fail_batch_item BEFORE INSERT ON batch_items FOR EACH ROW EXECUTE FUNCTION fail_second_batch_item()`)
	if err != nil {
		t.Fatal(err)
	}
	call(t, s, "POST", batchesPath, input, "same-batch", 503, nil)
	tables := []string{"evaluation_batches", "batch_items", "tasks", "attempts", "river_job", "api_idempotency"}
	for _, table := range tables {
		var count int
		if err = e.Service.Pool.QueryRow(e.Context, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("rollback left %s rows: %d %v", table, count, err)
		}
	}
	if _, err = e.Service.Pool.Exec(e.Context, "DROP TRIGGER test_fail_batch_item ON batch_items; DROP FUNCTION fail_second_batch_item()"); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(input)
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 6)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			responses <- request(s, "POST", batchesPath, string(raw), "Bearer "+testToken, "same-batch", false)
		}()
	}
	close(start)
	wg.Wait()
	close(responses)
	original := ""
	for response := range responses {
		if response.Code != 202 {
			t.Fatalf("concurrent create: %d %s", response.Code, response.Body.String())
		}
		if original == "" {
			original = response.Body.String()
		}
		if response.Body.String() != original {
			t.Fatal("concurrent requests created different batches")
		}
	}
	for _, table := range tables {
		expected := 6
		if table == "evaluation_batches" || table == "api_idempotency" {
			expected = 1
		}
		var count int
		if err = e.Service.Pool.QueryRow(e.Context, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != expected {
			t.Fatalf("duplicate %s rows: %d %v", table, count, err)
		}
	}
	input.ProfileID = e.Profiles[1].ID
	w := call(t, s, "POST", batchesPath, input, "same-batch", 409, nil)
	if !strings.Contains(w.Body.String(), "idempotency_conflict") {
		t.Fatal(w.Body.String())
	}
}

func TestHTTPBatchValidationCancellationAndCompatibility(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	input := service.BatchInput{DatasetVersionID: e.Dataset.ID, ProfileID: e.Profiles[0].ID}
	for _, path := range []string{batchesPath, batchesPath + "/" + testID, batchesPath + "/" + testID + "/results.csv", batchesPath + "/" + testID + "/compare?baseline_id=" + testID} {
		if w := request(s, "GET", path, "", "", "", false); w.Code != 401 {
			t.Fatal("batch route lacks auth", path)
		}
	}
	for _, cases := range [][]string{{"missing-case"}, {e.Dataset.Manifest.Tasks[0].ID, e.Dataset.Manifest.Tasks[0].ID}, make([]string, 51)} {
		bad := input
		bad.CaseIDs = cases
		call(t, s, "POST", batchesPath, bad, uuid.NewString(), 422, nil)
	}
	call(t, s, "POST", batchesPath, map[string]any{"dataset_version_id": input.DatasetVersionID, "profile_id": input.ProfileID, "case_ids": []string{}}, "empty-set", 422, nil)
	call(t, s, "POST", batchesPath, input, "", 422, nil)
	for _, kind := range []string{"dataset", "profile"} {
		bad := input
		if kind == "dataset" {
			bad.DatasetVersionID = uuid.NewString()
		} else {
			bad.ProfileID = uuid.NewString()
		}
		call(t, s, "POST", batchesPath, bad, kind, 404, nil)
	}
	base := createBatch(t, s, input, "baseline")
	for _, item := range getBatch(t, s, base.BatchID).Items {
		call(t, s, "POST", "/api/v1/attempts/"+item.AttemptID+"/cancel", nil, "", 202, nil)
	}
	cancelled := getBatch(t, s, base.BatchID)
	if cancelled.State != "cancelled" || cancelled.Summary.NotRun != 6 || cancelled.Summary.PassRate == nil || *cancelled.Summary.PassRate != 0 || cancelled.Summary.DurationSamples != 0 {
		t.Fatal(cancelled)
	}
	assertBatchCounts(t, cancelled)
	partial := input
	partial.CaseIDs = []string{e.Dataset.Manifest.Tasks[0].ID}
	subset := createBatch(t, s, partial, "subset")
	checkIncompatible := func(id string) {
		t.Helper()
		w := call(t, s, "GET", batchesPath+"/"+id+"/compare?baseline_id="+base.BatchID, nil, "", 409, nil)
		if !strings.Contains(w.Body.String(), "incompatible_batches") {
			t.Fatal(w.Body.String())
		}
	}
	checkIncompatible(subset.BatchID)
	manifest := e.Dataset.Manifest
	manifest.Revision = "task07-different-dataset"
	raw, _ := json.Marshal(manifest)
	d, err := store.New(e.Service.Pool).SeedDataset(e.Context, raw, e.Dataset.SourceSHA256)
	if err != nil {
		t.Fatal(err)
	}
	different := input
	different.DatasetVersionID = d.ID
	checkIncompatible(createBatch(t, s, different, "different-dataset").BatchID)
	p := e.Profiles[0]
	p.Name = "real_metadata_only"
	p.SourceKind = "real"
	p.Config.Scenarios = nil
	p.Config.Provider = "test"
	p.Config.Model = "fixed"
	p.Config.CredentialEnv = "TEST_MODEL_API_KEY"
	p, err = store.New(e.Service.Pool).SeedProfile(e.Context, p)
	if err != nil {
		t.Fatal(err)
	}
	realInput := input
	realInput.ProfileID = p.ID
	w := call(t, s, "POST", batchesPath, realInput, "real-disabled", 409, nil)
	if !strings.Contains(w.Body.String(), "real_runs_disabled") {
		t.Fatal(w.Body.String())
	}
	// Registration/queued metadata only: this test never starts a Worker.
	e.Service.RealRunsEnabled = true
	realBatch := createBatch(t, s, realInput, "real-metadata")
	e.Service.RealRunsEnabled = false
	checkIncompatible(realBatch.BatchID)
	if _, err = e.Service.Pool.Exec(e.Context, "UPDATE agent_profiles SET enabled=false WHERE id=$1", input.ProfileID); err != nil {
		t.Fatal(err)
	}
	call(t, s, "POST", batchesPath, input, "disabled-profile", 422, nil)
	if replay := createBatch(t, s, input, "baseline"); replay != base {
		t.Fatal("disabled profile blocked original replay")
	}
	for _, suffix := range []string{"", "/results.csv", "/compare?baseline_id=" + base.BatchID} {
		call(t, s, "GET", batchesPath+"/"+uuid.NewString()+suffix, nil, "", 404, nil)
	}
	call(t, s, "GET", batchesPath+"/"+base.BatchID+"/compare", nil, "", 422, nil)
	call(t, s, "GET", batchesPath+"/"+base.BatchID+"/compare?baseline_id=bad", nil, "", 422, nil)
}
