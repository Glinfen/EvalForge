//go:build integration

package api_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
)

func TestHTTPReviewedRegressionVersionsAndReport(t *testing.T) {
	auth := "Bearer " + testToken
	e := newExperimentEnv(t, func(c *domain.CatalogRegistration) {
		c.Datasets[0].Role = "independent_evaluation"
		original := c.Datasets[0]
		task := original.Manifest.Tasks[0]
		task.ID, task.Instruction, task.TaskPath = "reviewed-variant", "Return the newly specified result", "harbor/reviewed"
		task.BaselineSHA256 = strings.Repeat("e", 64)
		authored := domain.DatasetRegistration{Manifest: domain.ManifestV2{SchemaVersion: domain.ProtocolV2, SuiteID: "z-reviewed", Revision: "1", Tasks: []domain.CaseV2{task}}, SourceSHA256: strings.Repeat("d", 64), Role: "development_source"}
		c.Datasets = append(c.Datasets, authored)
		raw, _ := domain.CanonicalJSON(authored.Manifest)
		c.Profiles[1].Preparation.Evidence.DatasetManifestSHA256s = append(slices.Clone(c.Profiles[0].Preparation.Evidence.DatasetManifestSHA256s), domain.SHA256(raw))
	})
	st := store.New(e.backend.Pool)
	datasets, err := st.DatasetsV2(e.ctx)
	if err != nil || len(datasets) != 2 {
		t.Fatal(datasets, err)
	}
	original, authored := datasets[0], datasets[1]
	profiles := slices.Clone(e.input.ProfileIDs)
	e.input.ProfileIDs = profiles[:1]
	before := e.create(t, "original")
	samples := e.samples(t, before.ExperimentID)
	createCase := func(sample service.SampleView, status string) service.BadCaseCreated {
		t.Helper()
		r, err := e.backend.CreateBadCase(e.ctx, "case-"+sample.ID, service.BadCaseInput{AttemptID: sample.Attempts[0].ID, Status: status, Category: "tool"})
		if err != nil {
			t.Fatal(err)
		}
		return r.Body
	}
	first, second := createCase(samples[0], "open"), createCase(samples[1], "triaged")
	publish := func(key string, in service.RegressionInput, want int) service.RegressionPublished {
		t.Helper()
		raw, _ := json.Marshal(in)
		w := request(e.http, "POST", "/api/v2/regression-sets", string(raw), auth, key, false)
		if w.Code != want {
			t.Fatalf("publish %s: %d %s", key, w.Code, w.Body.String())
		}
		var d service.RegressionPublished
		if want == 202 && json.Unmarshal(w.Body.Bytes(), &d) != nil {
			t.Fatal(w.Body.String())
		}
		return d
	}
	in := service.RegressionInput{BadCaseID: first.ID, BadCaseRevisionID: first.RevisionID, Name: "review-fixture", Selection: "original", ExpectedBehavior: "The verifier observes the reviewed output", Reviewed: true}
	publish("open", in, 422)
	triaged := "triaged"
	confirmed, err := e.backend.ReviseBadCase(e.ctx, first.ID, "confirm", service.BadCasePatch{ExpectedRevisionID: first.RevisionID, Status: &triaged})
	if err != nil {
		t.Fatal(err)
	}
	publish("stale-review", in, 409)
	in.BadCaseRevisionID = confirmed.Body.RevisionID
	in.Reviewed = false
	publish("unchecked", in, 422)
	in.Reviewed = true
	empty := in
	empty.ExpectedBehavior = "  "
	publish("no-expectation", empty, 422)
	r1 := publish("first", in, 202)
	if again := publish("first", in, 202); again.DatasetVersionID != r1.DatasetVersionID {
		t.Fatal("idempotent publication created a second version")
	}
	in.Name, in.ParentID = "", r1.DatasetVersionID
	in.BadCaseID, in.BadCaseRevisionID = second.ID, second.RevisionID
	in.Selection, in.TaskDatasetVersionID, in.TaskCaseID = "registered", authored.ID, "missing"
	publish("unknown-task", in, 422)
	in.TaskCaseID = authored.Manifest.Tasks[0].ID
	r2 := publish("second", in, 202)
	publish("stale-parent", in, 409)
	in.ParentID = r2.DatasetVersionID
	in.ExpectedBehavior = "Updated reviewed expectation"
	r3 := publish("edit", in, 202)
	if len(r1.CaseIDs) != 1 || len(r2.CaseIDs) != 2 || !slices.Equal(r2.CaseIDs, r3.CaseIDs) {
		t.Fatal("revision membership", r1, r2, r3)
	}
	old, err := st.DatasetV2(e.ctx, r2.DatasetVersionID)
	if err != nil || old.Members[in.TaskCaseID].ExpectedBehavior == in.ExpectedBehavior {
		t.Fatal("old revision changed", err)
	}
	again, err := st.DatasetV2(e.ctx, original.ID)
	if err != nil || !reflect.DeepEqual(again, original) {
		t.Fatal("original dataset changed", err)
	}
	if _, err := e.backend.Pool.Exec(e.ctx, `DELETE FROM regression_members WHERE dataset_version_id=$1`, r1.DatasetVersionID); err == nil {
		t.Fatal("lineage mutable")
	}
	e.input.PreflightInput = service.PreflightInput{DatasetVersionID: r3.DatasetVersionID, CaseIDs: r3.CaseIDs, ProfileIDs: profiles[:1], RepeatCount: 3}
	pre, err := e.backend.Preflight(e.ctx, e.input.PreflightInput)
	if err != nil || pre.Ready {
		t.Fatal("unprepared registered task allowed", pre, err)
	}
	subset := e.input.PreflightInput
	subset.CaseIDs = r1.CaseIDs
	pre, err = e.backend.Preflight(e.ctx, subset)
	if err != nil || !pre.Ready {
		t.Fatal("matching original preparation rejected", pre, err)
	}
	e.input.ProfileIDs = profiles[1:]
	after := e.create(t, "regression-run")
	for _, v := range e.samples(t, after.ExperimentID) {
		task, err := st.Task(e.ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		var snap domain.SnapshotV2
		if err := json.Unmarshal(task.InputSnapshot, &snap); err != nil {
			t.Fatal(err)
		}
		want := original.SourceSHA256
		if v.CaseID == in.TaskCaseID {
			want = authored.SourceSHA256
		}
		if snap.SourceSHA256 != want || snap.DatasetVersionID != r3.DatasetVersionID || snap.Case.ID != v.CaseID {
			t.Fatal("execution source", snap)
		}
	}
	e.start(t)
	testutil.Await(t, func() bool {
		v, err := e.backend.Experiment(e.ctx, after.ExperimentID)
		return err == nil && v.State == "completed"
	})
	fixed, err := e.backend.CreateAssessment(e.ctx, "fixed", service.AssessmentInput{ExperimentID: after.ExperimentID})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/assessments/" + fixed.Body.ID + "/report"
	w := request(e.http, "GET", path+"?format=json", "", auth, "", false)
	var doc evaluation.FixedReport
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc.DatasetRole != domain.RegressionRole || doc.Manifest.RepeatCount != 3 || len(doc.Manifest.Dataset.Members) != 2 || doc.Manifest.Partial || doc.ManifestSHA256 != fixed.Body.ManifestSHA256 {
		t.Fatal(w.Code, w.Body.String())
	}
	if s := doc.Summaries[profiles[1]]; s.N != 6 || s.Repeats == nil || s.Valid.Value != nil {
		t.Fatal(s)
	}
	if w.Header().Get("ETag") != `"`+domain.SHA256(w.Body.Bytes())+`"` || !strings.Contains(w.Header().Get("Content-Disposition"), ".json") {
		t.Fatal(w.Header())
	}
	for _, link := range doc.Evidence {
		if res := request(e.http, "GET", link.URL, "", auth, "", false); res.Code != 200 {
			t.Fatal(link, res.Code, res.Body.String())
		}
		if res := request(e.http, "GET", link.URL, "", "", "", false); res.Code != 401 {
			t.Fatal("unprotected evidence", link, res.Code)
		}
	}
	for _, query := range []struct {
		path string
		code int
	}{{path + "?format=pdf", 422}, {"/api/v2/assessments/" + after.ExperimentID + "/report", 404}} {
		if res := request(e.http, "GET", query.path, "", auth, "", false); res.Code != query.code {
			t.Fatal(query, res.Code)
		}
	}
	if res := request(e.http, "GET", path, "", "", "", false); res.Code != 401 {
		t.Fatal("unprotected export")
	}
	w = request(e.http, "GET", path, "", auth, "", false)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown") || !strings.Contains(w.Body.String(), fixed.Body.ManifestSHA256) || !strings.Contains(w.Body.String(), second.RevisionID) {
		t.Fatal(w.Code, w.Body.String())
	}
	caseView, err := e.backend.BadCase(e.ctx, second.ID, second.RevisionID)
	if err != nil || len(caseView.RegressionSets) != 2 || !slices.Contains(caseView.RegressionSets[0].ExperimentIDs, after.ExperimentID) || len(caseView.RegressionSets[1].ExperimentIDs) != 0 {
		t.Fatal("reverse lineage", caseView.RegressionSets, err)
	}
}
