//go:build integration

package api_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/service"
)

func TestV2DeploymentReadOnlyHistoryAndDrain(t *testing.T) {
	e := newExperimentEnv(t)
	created := e.create(t, "before-maintenance")
	e.backend.V2SubmissionsDisabled = true
	// Accepted retries replay their original result, but cannot create new work.
	if e.create(t, "before-maintenance").ExperimentID != created.ExperimentID {
		t.Fatal("replay changed")
	}
	raw, _ := json.Marshal(e.input)
	if w := request(e.http, "POST", "/api/v2/experiments", string(raw), "Bearer "+testToken, "new-during-maintenance", false); w.Code != 503 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(e.http, "GET", "/api/v2/experiments/"+created.ExperimentID, "", "Bearer "+testToken, "", false); w.Code != 200 {
		t.Fatal(w.Code)
	}
	preflight, _ := json.Marshal(e.input.PreflightInput)
	if w := request(e.http, "POST", "/api/v2/preflight", string(preflight), "Bearer "+testToken, "", false); w.Code != 200 || !strings.Contains(w.Body.String(), "submissions_disabled") {
		t.Fatal(w.Code, w.Body.String())
	}
	e.start(t)
	deadline := time.Now().Add(15 * time.Second)
	for {
		all := true
		for _, sample := range e.samples(t, created.ExperimentID) {
			if len(sample.Attempts) == 0 || !sample.Attempts[0].State.Terminal() {
				all = false
			}
		}
		if all {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("existing work did not drain")
		}
		time.Sleep(25 * time.Millisecond)
	}
	sample := e.samples(t, created.ExperimentID)[0]
	if w := request(e.http, "POST", "/api/v2/samples/"+sample.ID+"/attempts", "", "Bearer "+testToken, "retry-disabled", false); w.Code != 503 {
		t.Fatal(w.Code, w.Body.String())
	}
	in := service.GradeInput{Mode: "trace_rule", EvaluatorID: testID, ParentID: sample.Attempts[0].InitialGradeID, TraceRevisionID: testID, Reason: "fixture"}
	raw, _ = json.Marshal(in)
	if w := request(e.http, "POST", "/api/v2/attempts/"+sample.Attempts[0].ID+"/grade-runs", string(raw), "Bearer "+testToken, "grade-disabled", false); w.Code != 503 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(e.http, "GET", "/api/v2/grade-runs/"+sample.Attempts[0].InitialGradeID, "", "Bearer "+testToken, "", false); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}
