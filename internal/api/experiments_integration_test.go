//go:build integration

package api_test

import (
	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type experimentEnv struct {
	backend *service.Service
	http    *api.Server
	ctx     context.Context
	input   service.ExperimentInput
}
type fixtureReadiness struct{ credentials bool }

func (p fixtureReadiness) HasCredential(string) bool { return p.credentials }
func (fixtureReadiness) CheckResources(context.Context, []string) (string, []string) {
	return "ready", []string{}
}
func newExperimentEnv(t *testing.T, configure ...func(*domain.CatalogRegistration)) *experimentEnv {
	t.Helper()
	pool, ctx := testutil.Database(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../testdata/vnext/catalog/fake.json")
	if err != nil {
		t.Fatal(err)
	}
	var c domain.CatalogRegistration
	if err = domain.DecodeStrict(raw, &c); err != nil {
		t.Fatal(err)
	}
	secondCase := c.Datasets[0].Manifest.Tasks[0]
	secondCase.ID = "tiny-fix-2"
	c.Datasets[0].Manifest.Tasks = append(c.Datasets[0].Manifest.Tasks, secondCase)
	manifest, _ := domain.CanonicalJSON(c.Datasets[0].Manifest)
	c.Profiles[0].Preparation.Evidence.DatasetManifestSHA256s = []string{domain.SHA256(manifest)}
	secondProfile := c.Profiles[0]
	secondProfile.Name = "fixture-second"
	c.Profiles = append(c.Profiles, secondProfile)
	for _, fn := range configure {
		fn(&c)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = store.New(tx).ImportCatalog(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	client, err := queue.NewInsertClient(pool)
	if err != nil {
		t.Fatal(err)
	}
	s := &service.Service{Pool: pool, Queue: client, DeploymentID: "task05-fixture"}
	if err = s.RefreshReadiness(ctx, fixtureReadiness{}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	datasets, err := st.DatasetsV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := st.ProfilesV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	http, err := api.NewServer(testToken, s, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return &experimentEnv{s, http, ctx, service.ExperimentInput{Name: "fake experiment", PreflightInput: service.PreflightInput{DatasetVersionID: datasets[0].ID, ProfileIDs: []string{profiles[0].ID, profiles[1].ID}, CaseIDs: []string{"tiny-fix", "tiny-fix-2"}}}}
}
func (e *experimentEnv) create(t *testing.T, key string) service.ExperimentCreated {
	t.Helper()
	raw, _ := json.Marshal(e.input)
	w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, key, false)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	var v service.ExperimentCreated
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func (e *experimentEnv) samples(t *testing.T, id string) []service.SampleView {
	t.Helper()
	w := request(e.http, "GET", "/api/v2/experiments/"+id+"/samples?limit=100", "", "Bearer "+testToken, "", false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var page service.SamplePage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page.Items
}
func (e *experimentEnv) counts(t *testing.T, plans, samples, attempts, keys int) {
	t.Helper()
	for table, want := range map[string]int{"experiments": plans, "experiment_samples": samples, "tasks": samples, "attempts": attempts, "execution_sessions": attempts, "grade_runs": attempts, "river_job": attempts, "api_idempotency": keys} {
		var n int
		if err := e.backend.Pool.QueryRow(e.ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil || n != want {
			t.Fatalf("%s=%d want %d: %v", table, n, want, err)
		}
	}
}
func (e *experimentEnv) start(t *testing.T) {
	t.Helper()
	worker, err := queue.NewWorkerClient(e.backend.Pool, e.backend, 2, e.backend.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	if err = worker.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := worker.StopAndCancel(ctx); err != nil {
			t.Error(err)
		}
	})
}

func TestHTTPExperimentAtomicityAndReplay(t *testing.T) {
	e := newExperimentEnv(t)
	raw, _ := json.Marshal(e.input)
	var wg sync.WaitGroup
	results := make(chan string, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "same", false)
			results <- fmt.Sprintf("%d:%s", w.Code, w.Body.String())
		}()
	}
	wg.Wait()
	close(results)
	var first string
	for got := range results {
		if !strings.HasPrefix(got, "202:") || first != "" && got != first {
			t.Fatal(first, got)
		}
		first = got
	}
	e.counts(t, 1, 4, 4, 1)
	// JSONB changes key order and whitespace. Fingerprints must survive that
	// round trip so recovery can validate the frozen plan in another process.
	rows, err := e.backend.Pool.Query(e.ctx, `SELECT resource_plan,resource_plan_sha256 FROM execution_sessions`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var raw []byte
		var hash string
		if err = rows.Scan(&raw, &hash); err != nil {
			t.Fatal(err)
		}
		canonical, err := domain.CanonicalJSON(json.RawMessage(raw))
		if err != nil || domain.SHA256(canonical) != hash {
			t.Fatal("resource plan fingerprint changed on storage", err)
		}
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	e.input.ProfileIDs[0], e.input.ProfileIDs[1] = e.input.ProfileIDs[1], e.input.ProfileIDs[0]
	e.input.CaseIDs[0], e.input.CaseIDs[1] = e.input.CaseIDs[1], e.input.CaseIDs[0]
	created := e.create(t, "same")
	if !strings.Contains(first, created.ExperimentID) {
		t.Fatal("reordered selection changed identity")
	}
	in := e.input
	in.Name = "different"
	raw, _ = json.Marshal(in)
	if w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "same", false); w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, tt := range []struct {
		name   string
		change func(*service.ExperimentInput)
	}{
		{"duplicate", func(in *service.ExperimentInput) { in.ProfileIDs = []string{in.ProfileIDs[0], in.ProfileIDs[0]} }},
		{"foreign case", func(in *service.ExperimentInput) { in.CaseIDs = []string{"foreign"} }},
		{"forged acceptance", func(in *service.ExperimentInput) {
			in.Purpose = "acceptance"
			in.AcceptanceManifestSHA256 = strings.Repeat("a", 64)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := e.input
			tt.change(&in)
			raw, _ := json.Marshal(in)
			if w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, tt.name, false); w.Code != 422 {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	e.counts(t, 1, 4, 4, 1)
	// Updates to readiness cannot invalidate an already committed idempotent response.
	if _, err := e.backend.Pool.Exec(e.ctx, "UPDATE deployment_readiness SET checked_at=now()-interval '3 minutes'"); err != nil {
		t.Fatal(err)
	}
	if got := e.create(t, "same"); got.ExperimentID != created.ExperimentID {
		t.Fatal("replay gated by fresh readiness")
	}
	raw, _ = json.Marshal(e.input)
	if w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "stale", false); w.Code != 422 || !strings.Contains(w.Body.String(), "worker_stale") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestHTTPExperimentRollback(t *testing.T) {
	for _, stage := range []string{"membership", "enqueue", "missing_repeat"} {
		t.Run(stage, func(t *testing.T) {
			e := newExperimentEnv(t)
			sql := `CREATE FUNCTION fail_task05() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.case_id='tiny-fix-2' THEN RAISE EXCEPTION 'fixture failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_task05 BEFORE INSERT ON experiment_samples FOR EACH ROW EXECUTE FUNCTION fail_task05()`
			if stage == "enqueue" {
				sql = `CREATE FUNCTION fail_task05() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF (SELECT count(*) FROM river_job)>0 THEN RAISE EXCEPTION 'fixture failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_task05 BEFORE INSERT ON river_job FOR EACH ROW EXECUTE FUNCTION fail_task05()`
			}
			if stage == "missing_repeat" {
				e.input.RepeatCount = 3
				sql = `CREATE FUNCTION skip_repeat() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
				    CREATE TRIGGER skip_repeat BEFORE INSERT ON experiment_samples FOR EACH ROW WHEN (NEW.repeat_index=2) EXECUTE FUNCTION skip_repeat()`
			}
			if _, err := e.backend.Pool.Exec(e.ctx, sql); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(e.input)
			w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "rollback", false)
			if w.Code != 503 {
				t.Fatal(w.Code, w.Body.String())
			}
			e.counts(t, 0, 0, 0, 0)
		})
	}
}

func TestHTTPExperimentIndependentRepeats(t *testing.T) {
	e := newExperimentEnv(t)
	e.input.RepeatCount = 3
	body, _ := json.Marshal(e.input.PreflightInput)
	w := request(e.http, "POST", "/api/v2/preflight", string(body), "Bearer "+testToken, "", false)
	var preflight service.PreflightView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preflight) != nil || !preflight.Ready || preflight.SampleCount != 12 || preflight.RepeatPolicy == nil {
		t.Fatal(w.Code, w.Body.String())
	}
	created := e.create(t, "repeat-plan")
	if created.Total != preflight.SampleCount || e.create(t, "repeat-plan") != created {
		t.Fatal("replayed plan", created)
	}
	e.counts(t, 1, 12, 12, 1)
	view, err := e.backend.Experiment(e.ctx, created.ExperimentID)
	if err != nil || view.Plan.RepeatCount != 3 || !reflect.DeepEqual(view.Plan.RepeatPolicy, preflight.RepeatPolicy) {
		t.Fatal("frozen plan", view, err)
	}
	changed := e.input
	changed.RepeatCount = 4
	body, _ = json.Marshal(changed)
	if w := request(e.http, "POST", "/api/v2/experiments", string(body), "Bearer "+testToken, "repeat-plan", false); w.Code != 409 {
		t.Fatal("repeat count missing from request identity", w.Code)
	}
	// Check the published order against the actual queue and the saved workspace identities.
	rows, err := e.backend.Pool.Query(e.ctx, `SELECT m.repeat_index,m.case_id,m.profile_id,x.trial_id,x.supervisor_name
		FROM experiment_samples m JOIN attempts a ON a.task_id=m.task_id JOIN execution_sessions x ON x.attempt_id=a.id
		WHERE m.experiment_id=$1 ORDER BY a.river_job_id`, created.ExperimentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	profiles := append([]string{}, e.input.ProfileIDs...)
	sort.Strings(profiles)
	trials, supervisors := map[string]bool{}, map[string]bool{}
	for repeat := 1; repeat <= 3; repeat++ {
		for _, wantCase := range e.input.CaseIDs {
			for offset := range profiles {
				var index int
				var caseID, profileID, trial, supervisor string
				if !rows.Next() || rows.Scan(&index, &caseID, &profileID, &trial, &supervisor) != nil || index != repeat || caseID != wantCase || profileID != profiles[(repeat-1+offset)%len(profiles)] || trials[trial] || supervisors[supervisor] {
					t.Fatal("incorrect queue order or shared execution identity", index, caseID, profileID, trial, supervisor)
				}
				trials[trial], supervisors[supervisor] = true, true
			}
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatal("unexpected queue entries", rows.Err())
	}
	rows.Close()
	items := e.samples(t, created.ExperimentID)
	snapshots := map[[2]string]string{}
	var second service.SampleView
	for _, item := range items {
		pair := [2]string{item.CaseID, item.ProfileID}
		if hash := snapshots[pair]; hash != "" && hash != item.SnapshotSHA256 {
			t.Fatal("repeats changed the frozen inputs", item)
		}
		snapshots[pair] = item.SnapshotSHA256
		if item.RepeatIndex == 2 {
			second = item
		}
		if len(item.Attempts) != 1 || item.Attempts[0].Ordinal != 1 {
			t.Fatal("repeat reused an attempt", item)
		}
	}
	if len(items) != 12 || second.ID == "" {
		t.Fatal("incorrect sample listing", len(items))
	}
	path := "/api/v2/attempts/" + second.Attempts[0].ID + "/cancel"
	if w := request(e.http, "POST", path, "{}", "Bearer "+testToken, "", false); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	retry, err := e.backend.RetrySample(e.ctx, second.ID, "retry")
	if err != nil || retry.Body.Ordinal != 2 || retry.Body.SampleID != second.ID {
		t.Fatal(retry, err)
	}
	e.counts(t, 1, 12, 13, 2)
	e.start(t)
	testutil.Await(t, func() bool {
		v, err := e.backend.Experiment(e.ctx, created.ExperimentID)
		return err == nil && v.Progress.Total == 12 && v.Progress.Active == 0
	})
	fixed, err := e.backend.CreateAssessment(e.ctx, "sealed-repeats", service.AssessmentInput{ExperimentID: created.ExperimentID})
	if err != nil {
		t.Fatal(err)
	}
	report, err := e.backend.Assessment(e.ctx, fixed.Body.ID)
	if err != nil || report.Manifest.RepeatCount != 3 || !reflect.DeepEqual(report.Manifest.RepeatPolicy, preflight.RepeatPolicy) || len(report.Manifest.Items) != 12 || report.Outcomes[second.ID].Bucket != "cancelled" {
		t.Fatal("sealed repeat assessment lost the original plan or first attempt", err)
	}
	for _, s := range report.Summaries {
		if s.Repeats == nil || s.Repeats.Classifications["incomplete"] != 2 || s.Repeats.Coverage.Denominator != 6 || s.Repeats.RunPassRate.Value != nil {
			t.Fatal("unscored fake repeats", s.Repeats)
		}
	}
	if pairs := report.Comparison.Pairs; len(pairs) != 6 || report.Comparison.Transitions["unpaired"] != 6 {
		t.Fatal("unscored repeat pairing", pairs)
	}
}

func TestHTTPExperimentFakeLifecycleAndRetry(t *testing.T) {
	e := newExperimentEnv(t)
	created := e.create(t, "create")
	items := e.samples(t, created.ExperimentID)
	if len(items) != 4 {
		t.Fatal(items)
	}
	first := items[0]
	id := first.Attempts[0].ID
	w := request(e.http, "POST", "/api/v2/attempts/"+id+"/cancel", "{}", "Bearer "+testToken, "", false)
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"state":"cancelled"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if w = request(e.http, "POST", "/api/v2/attempts/"+id+"/cancel", "{}", "Bearer "+testToken, "", false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	e.start(t)
	testutil.Await(t, func() bool {
		v, err := e.backend.Experiment(e.ctx, created.ExperimentID)
		return err == nil && v.State == "completed"
	})
	for _, item := range e.samples(t, created.ExperimentID) {
		a := item.Attempts[0]
		if a.ResourcesStopped == nil || !*a.ResourcesStopped || a.ScoreStatus != "missing" || a.TraceCompleteness != "unavailable" {
			t.Fatal(a)
		}
		if a.ID != id && a.State != domain.Succeeded {
			t.Fatal(a)
		}
		w = request(e.http, "GET", "/api/v2/attempts/"+a.ID, "", "Bearer "+testToken, "", false)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		for _, secret := range []string{"credential_ref", "executor_image", "task_path", "/data/", "\"verdict\""} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("private/legacy field", secret)
			}
		}
	}
	// Queue redelivery reuses the original attempt and job, including terminal calls.
	original, err := store.New(e.backend.Pool).Attempt(e.ctx, items[1].Attempts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.backend.ExecuteAttemptV2(e.ctx, original.ID, *original.RiverJobID+1, func(context.Context, pgx.Tx) error { return nil }); err == nil {
		t.Fatal("wrong job identity accepted")
	}
	if err = e.backend.ExecuteAttemptV2(e.ctx, original.ID, *original.RiverJobID, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	e.counts(t, 1, 4, 4, 1)
	// First retry uses HTTP; duplicate keys replay even after a worker consumes it.
	path := "/api/v2/samples/" + first.ID + "/attempts"
	w = request(e.http, "POST", path, "{}", "Bearer "+testToken, "retry", false)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	var retry service.SampleCreated
	json.Unmarshal(w.Body.Bytes(), &retry)
	if retry.SampleID != first.ID || retry.AttemptID == id || retry.Ordinal != 2 {
		t.Fatal(retry)
	}
	repeated := request(e.http, "POST", path, "{}", "Bearer "+testToken, "retry", false)
	if repeated.Body.String() != w.Body.String() {
		t.Fatal("retry key did not replay")
	}
	testutil.Await(t, func() bool {
		a, err := e.backend.AttemptV2(e.ctx, retry.AttemptID)
		return err == nil && a.State == domain.Succeeded
	})
	repeated = request(e.http, "POST", path, "{}", "Bearer "+testToken, "retry", false)
	if repeated.Code != 202 || repeated.Body.String() != w.Body.String() {
		t.Fatal("response-loss retry after completion did not return the accepted attempt", repeated.Code)
	}
	history := e.samples(t, created.ExperimentID)
	for _, item := range history {
		if item.ID == first.ID && (len(item.Attempts) != 2 || item.SnapshotSHA256 != first.SnapshotSHA256 || item.Attempts[1].State != domain.Cancelled) {
			t.Fatal("retry changed original evidence", item)
		}
	}
	if w = request(e.http, "GET", "/api/v1/tasks/"+first.ID, "", "Bearer "+testToken, "", false); w.Code != 404 {
		t.Fatal("v1 exposed v2 task")
	}
	if w = request(e.http, "POST", "/api/v1/attempts/"+id+"/cancel", "{}", "Bearer "+testToken, "", false); w.Code != 404 {
		t.Fatal("v1 cancelled v2 attempt")
	}
}

func TestExperimentConcurrentRetryAndCompletionRollback(t *testing.T) {
	e := newExperimentEnv(t)
	created := e.create(t, "create")
	sample := e.samples(t, created.ExperimentID)[0]
	a, err := store.New(e.backend.Pool).Attempt(e.ctx, sample.Attempts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.backend.ExecuteAttemptV2(e.ctx, a.ID, *a.RiverJobID, func(context.Context, pgx.Tx) error { return errors.New("completion fixture failure") }); err == nil {
		t.Fatal("completion failure ignored")
	}
	a, err = store.New(e.backend.Pool).Attempt(e.ctx, a.ID)
	if err != nil || a.State != domain.Queued {
		t.Fatal(a, err)
	}
	var untouched bool
	if err = e.backend.Pool.QueryRow(e.ctx, `SELECT launch_requested_at IS NULL AND resources_stopped_at IS NULL FROM execution_sessions WHERE owner_id=$1`, a.ID).Scan(&untouched); err != nil || !untouched {
		t.Fatal("partial finalization survived", err)
	}
	if err = e.backend.ExecuteAttemptV2(e.ctx, a.ID, *a.RiverJobID, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := request(e.http, "POST", "/api/v2/samples/"+sample.ID+"/attempts", "{}", "Bearer "+testToken, fmt.Sprintf("retry-%d", i), false)
			codes <- w.Code
		}(i)
	}
	wg.Wait()
	close(codes)
	totals := map[int]int{}
	for code := range codes {
		totals[code]++
	}
	if totals[202] != 1 || totals[409] != 1 {
		t.Fatal(totals)
	}
	e.counts(t, 1, 4, 5, 2)
	var active int
	e.backend.Pool.QueryRow(e.ctx, `SELECT count(*) FROM attempts WHERE task_id=$1 AND state IN ('queued','running','cancelling','cleanup_required')`, sample.ID).Scan(&active)
	if active != 1 {
		t.Fatal(active)
	}
}

func TestExperimentStablePagesAndFrozenPlan(t *testing.T) {
	e := newExperimentEnv(t)
	first := e.create(t, "first")
	second := e.create(t, "second")
	w := request(e.http, "GET", "/api/v2/experiments?limit=1&state=running", "", "Bearer "+testToken, "", false)
	var page service.ExperimentPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].ID != second.ExperimentID || page.NextCursor == "" {
		t.Fatal(w.Code, w.Body.String())
	}
	e.create(t, "third")
	w = request(e.http, "GET", "/api/v2/experiments?limit=1&state=running&cursor="+url.QueryEscape(page.NextCursor), "", "Bearer "+testToken, "", false)
	var next service.ExperimentPage
	json.Unmarshal(w.Body.Bytes(), &next)
	if w.Code != 200 || len(next.Items) != 1 || next.Items[0].ID != first.ExperimentID {
		t.Fatal(w.Code, w.Body.String())
	}
	if w = request(e.http, "GET", "/api/v2/experiments?state=completed&cursor="+url.QueryEscape(page.NextCursor), "", "Bearer "+testToken, "", false); w.Code != 400 {
		t.Fatal("cross-filter cursor accepted")
	}
	path := "/api/v2/experiments/" + first.ExperimentID + "/samples?limit=1"
	w = request(e.http, "GET", path, "", "Bearer "+testToken, "", false)
	var samples service.SamplePage
	json.Unmarshal(w.Body.Bytes(), &samples)
	if len(samples.Items) != 1 || samples.NextCursor == "" {
		t.Fatal(w.Body.String())
	}
	w = request(e.http, "GET", "/api/v2/experiments/"+second.ExperimentID+"/samples?cursor="+url.QueryEscape(samples.NextCursor), "", "Bearer "+testToken, "", false)
	if w.Code != 400 {
		t.Fatal("cross-experiment cursor accepted")
	}
	for _, sql := range []string{`UPDATE experiments SET purpose='acceptance',acceptance_manifest_sha256=repeat('a',64) WHERE id=$1`, `UPDATE experiments SET name='changed' WHERE id=$1`, `DELETE FROM experiment_samples WHERE experiment_id=$1`} {
		if _, err := e.backend.Pool.Exec(e.ctx, sql, first.ExperimentID); err == nil {
			t.Fatal("frozen plan changed", sql)
		}
	}
}

func TestExperimentCancellationRollbackAndRace(t *testing.T) {
	e := newExperimentEnv(t)
	created := e.create(t, "create")
	sample := e.samples(t, created.ExperimentID)[0]
	id := sample.Attempts[0].ID
	_, err := e.backend.Pool.Exec(e.ctx, `CREATE FUNCTION fail_cancel_v2() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.state='cancelled' THEN RAISE EXCEPTION 'fixture failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_cancel_v2 BEFORE UPDATE ON river_job FOR EACH ROW EXECUTE FUNCTION fail_cancel_v2()`)
	if err != nil {
		t.Fatal(err)
	}
	if w := request(e.http, "POST", "/api/v2/attempts/"+id+"/cancel", "{}", "Bearer "+testToken, "", false); w.Code != 503 {
		t.Fatal(w.Code, w.Body.String())
	}
	a, err := store.New(e.backend.Pool).Attempt(e.ctx, id)
	if err != nil || a.State != domain.Queued || a.CancelRequestedAt != nil {
		t.Fatal("partial cancellation survived", a, err)
	}
	if _, err = e.backend.Pool.Exec(e.ctx, "DROP TRIGGER fail_cancel_v2 ON river_job"); err != nil {
		t.Fatal(err)
	}
	barrier := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-barrier
		results <- e.backend.ExecuteAttemptV2(e.ctx, id, *a.RiverJobID, func(context.Context, pgx.Tx) error { return nil })
	}()
	go func() { <-barrier; _, err := e.backend.CancelV2(e.ctx, id); results <- err }()
	close(barrier)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	v, err := e.backend.AttemptV2(e.ctx, id)
	if err != nil || !v.State.Terminal() || v.ResourcesStopped == nil || !*v.ResourcesStopped {
		t.Fatal(v, err)
	}
	if v.State == domain.Cancelled && (v.EvaluationState != "cancelled" || v.CancelRequestedAt == nil) {
		t.Fatal("cancelled result inconsistent", v)
	}
	if v.State == domain.Succeeded && (v.CancelRequestedAt != nil || v.EvaluationState != "succeeded") {
		t.Fatal("completed result overwritten", v)
	}
	again, err := e.backend.CancelV2(e.ctx, id)
	if err != nil || again.Status != 200 || again.Body.ResultSHA256 != v.ResultSHA256 {
		t.Fatal("terminal result changed", again, err)
	}
	e.counts(t, 1, 4, 4, 1)
}

func TestExperimentPreparedAndRealGates(t *testing.T) {
	for _, kind := range []string{"unregistered", "missing-mode", "codex", "patchloop", "native"} {
		t.Run(kind, func(t *testing.T) {
			blocked := kind == "unregistered" || kind == "missing-mode"
			var selected []string
			e := newExperimentEnv(t, func(seed *domain.CatalogRegistration) {
				if kind != "native" {
					return
				}
				if path := os.Getenv("ACP_TEST_NATIVE_CATALOG"); path != "" {
					raw, err := os.ReadFile(path)
					var imported domain.CatalogRegistration
					if err != nil || domain.DecodeStrict(raw, &imported) != nil || len(imported.Datasets) != 1 {
						t.Fatal("invalid native test catalog", err)
					}
					seed.Datasets, seed.Evaluators = imported.Datasets, imported.Evaluators
				} else {
					m := &seed.Datasets[0].Manifest
					m.Harbor = &domain.HarborInventory{Source: "test/native@1"}
					for _, c := range m.Tasks {
						m.Harbor.Members = append(m.Harbor.Members, domain.HarborMember{ID: c.ID, State: "prepared", SourceSHA256: c.BaselineSHA256, VerifierMode: "shared"})
					}
					m.Harbor.Members = append(m.Harbor.Members, domain.HarborMember{ID: "missing", State: "blocked", Reason: "image_required"})
				}
				m := seed.Datasets[0].Manifest
				for _, c := range m.Tasks {
					selected = append(selected, c.ID)
				}
				if len(selected) != 2 {
					t.Fatal("native contract fixture must prepare two cases")
				}
				raw, err := domain.CanonicalJSON(m)
				if err != nil {
					t.Fatal(err)
				}
				for i := range seed.Profiles {
					seed.Profiles[i].Preparation.Evidence.DatasetManifestSHA256s = []string{domain.SHA256(raw)}
				}
			})
			if kind == "native" {
				e.input.CaseIDs = selected
				view, err := e.backend.CatalogV2(e.ctx)
				if err != nil || len(view.Datasets) != 1 || view.Datasets[0].Harbor == nil ||
					len(view.Datasets[0].CaseIDs) != 2 || len(view.Datasets[0].Harbor.Members) < 3 {
					t.Fatal("native inventory did not survive catalog registration", err)
				}
				for _, m := range view.Datasets[0].Harbor.Members {
					if m.State == "blocked" {
						bad := e.input.PreflightInput
						bad.CaseIDs = []string{m.ID}
						check, err := e.backend.Preflight(e.ctx, bad)
						if err != nil || check.Ready || !strings.Contains(fmt.Sprint(check.Errors), m.Reason) {
							t.Fatal("missing case compatibility reason", check, err)
						}
						break
					}
				}
			}
			raw, err := os.ReadFile("../../testdata/vnext/catalog/prepared-real.json")
			if err != nil {
				t.Fatal(err)
			}
			var c domain.CatalogRegistration
			if err = domain.DecodeStrict(raw, &c); err != nil {
				t.Fatal(err)
			}
			if kind != "unregistered" {
				c.Profiles[0].Config.AgentKind = kind
				if kind == "native" {
					c.Profiles[0].Config.AgentKind = "codex"
					c.Profiles[0].Config.Network = true
				}
				c.Profiles[0].Config.ModelParameters.ReasoningEffort = "high"
				c.Profiles[0].Config.PermissionMode = "codex_exec"
				c.Profiles[0].Config.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.169.0", Adapter: "acp-codex-swe-rebench-0.169.0-1"}
				if kind == "patchloop" || kind == "missing-mode" {
					c.Profiles[0].Config.AgentKind = "patchloop"
					c.Profiles[0].Config.PermissionMode = "sandboxed_benchmark_v1"
					c.Profiles[0].Config.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.1.0", Adapter: "acp-patchloop-eval-a8ccc0667471-3"}
					if kind == "missing-mode" {
						c.Profiles[0].Config.PermissionMode = "autonomous"
					}
				}
				c.Profiles[0].Preparation.Evidence.Versions = c.Profiles[0].Config.Versions
			}
			st := store.New(e.backend.Pool)
			datasets, err := st.DatasetsV2(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			c.Datasets = nil
			c.Evaluators = nil
			c.Profiles[0].Preparation.Evidence.DatasetManifestSHA256s = []string{datasets[0].ManifestSHA256}
			tx, err := e.backend.Pool.Begin(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(e.ctx)
			if _, err = store.New(tx).ImportCatalog(e.ctx, c); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(e.ctx); err != nil {
				t.Fatal(err)
			}
			profiles, err := st.ProfilesV2(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			var real domain.ProfileV2
			for _, p := range profiles {
				if p.SourceKind == "real" {
					real = p
				}
			}
			e.backend.RealRunsEnabled = true
			e.backend.DeploymentID = "acceptance-task05"
			if err = e.backend.RefreshReadiness(e.ctx, fixtureReadiness{credentials: true}); err != nil {
				t.Fatal(err)
			}
			e.input.ProfileIDs = []string{real.ID}
			raw, _ = json.Marshal(e.input)
			w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "normal", false)
			expected := "template_unverified"
			if blocked {
				expected = "evaluation_mode_required"
			}
			if w.Code != 422 || !strings.Contains(w.Body.String(), expected) {
				t.Fatal(w.Code, w.Body.String())
			}
			e.backend.AcceptanceMode = true
			e.backend.AcceptanceManifest = &domain.AcceptancePlan{SchemaVersion: "2.0", DeploymentID: e.backend.DeploymentID, DatasetVersionID: datasets[0].ID, ManifestSHA256: datasets[0].ManifestSHA256, Profiles: []domain.AcceptanceProfile{{ID: real.ID, ConfigSHA256: real.ConfigSHA256}}, CaseIDs: e.input.CaseIDs}
			raw, _ = domain.CanonicalJSON(e.backend.AcceptanceManifest)
			e.backend.AcceptanceManifestSHA256 = domain.SHA256(raw)
			e.input.Purpose = "acceptance"
			e.input.AcceptanceManifestSHA256 = e.backend.AcceptanceManifestSHA256
			check, err := e.backend.Preflight(e.ctx, e.input.PreflightInput)
			if err != nil || check.Ready == blocked || check.SourceKind != "real" {
				t.Fatal("valid acceptance preflight failed", check, err)
			}
			raw, _ = json.Marshal(e.input)
			w = request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "acceptance", false)
			if blocked {
				if w.Code != 422 || !strings.Contains(w.Body.String(), "evaluation_mode_required") {
					t.Fatal("unregistered executor accepted", w.Code, w.Body.String())
				}
				e.counts(t, 0, 0, 0, 0)
			} else {
				if w.Code != 202 {
					t.Fatal("registered acceptance not queued", w.Code, w.Body.String())
				}
				var created service.ExperimentCreated
				if err = json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.SourceKind != "real" {
					t.Fatal("real experiment lost its source kind", created, err)
				}
				replayed := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "acceptance", false)
				if replayed.Code != 202 || replayed.Body.String() != w.Body.String() {
					t.Fatal("real experiment did not replay idempotently", replayed.Code, replayed.Body.String())
				}
				e.counts(t, 1, 2, 2, 1)
				// No worker/model is started. Missing Harbor must not simulate real work.
				var id string
				var job int64
				if err = e.backend.Pool.QueryRow(e.ctx, `SELECT id::text,river_job_id FROM attempts LIMIT 1`).Scan(&id, &job); err != nil {
					t.Fatal(err)
				}
				if err = e.backend.ExecuteAttemptV2(e.ctx, id, job, nil); err == nil || err.Error() != "real v2 executor unavailable" {
					t.Fatal("real task fell through to fake execution", err)
				}
				a, err := st.Attempt(e.ctx, id)
				if err != nil || a.State != domain.Queued {
					t.Fatal("unavailable real executor changed attempt state", a, err)
				}
				run, err := st.ExecutionRunV2(e.ctx, a)
				if err != nil || run.Snapshot.SourceKind != "real" || run.Snapshot.Config.AgentKind != real.Config.AgentKind {
					t.Fatal("real queued snapshot differs", run.Snapshot.SourceKind, err)
				}
				if kind == "native" {
					frozen := map[string]domain.CaseV2{}
					for _, sample := range e.samples(t, created.ExperimentID) {
						attempt, err := st.Attempt(e.ctx, sample.Attempts[0].ID)
						if err != nil {
							t.Fatal(err)
						}
						execution, err := st.ExecutionRunV2(e.ctx, attempt)
						if err != nil || execution.Snapshot.SourceSHA256 != datasets[0].SourceSHA256 {
							t.Fatal("native task source not frozen", sample.CaseID, err)
						}
						frozen[sample.CaseID] = execution.Snapshot.Case
					}
					for _, c := range datasets[0].Manifest.Tasks {
						if frozen[c.ID] != c {
							t.Fatal("wrong native case snapshot", c.ID)
						}
					}
				}
			}
		})
	}
}
