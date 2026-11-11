package api_test

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/service"
)

type assessmentBackend struct {
	stubBackend
	report  evaluation.AssessmentReport
	calls   int
	failure bool
}

func (b *assessmentBackend) Assessment(context.Context, string) (evaluation.AssessmentReport, error) {
	return b.report, nil
}
func (b *assessmentBackend) ProvisionalAssessment(context.Context, string) (evaluation.AssessmentReport, error) {
	v := b.report
	v.Provisional = true
	return v, nil
}
func (b *assessmentBackend) CreateAssessment(context.Context, string, service.AssessmentInput) (service.AssessmentCreatedResponse, error) {
	b.calls++
	if b.failure {
		return service.AssessmentCreatedResponse{}, &service.Error{Status: 409, Code: "assessment_pending", Message: "selected grading work has not stopped"}
	}
	return service.AssessmentCreatedResponse{Status: 202, Body: service.AssessmentCreated{ID: testID}}, nil
}
func TestAssessmentAPIUsesGoldenReports(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/vnext/evaluation/assessments.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name     string
		Manifest evaluation.AssessmentManifest
	}
	if err = json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	b := &assessmentBackend{}
	srv := server(t, b)
	for _, f := range fixtures {
		t.Run(f.Name, func(t *testing.T) {
			b.report, err = evaluation.BuildReport(testID, false, f.Manifest)
			if err != nil {
				t.Fatal(err)
			}
			w := request(srv, "GET", "/api/v2/assessments/"+testID, "", "Bearer "+testToken, "", false)
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			var got evaluation.AssessmentReport
			if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, b.report) {
				t.Fatal("API changed deterministic report")
			}
		})
	}
	for _, path := range []string{"/api/v2/assessments/" + testID, "/api/v2/experiments/" + testID + "/assessment-preview"} {
		if w := request(srv, "GET", path, "", "", "", false); w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	body := `{"experiment_id":"` + testID + `","partial":true}`
	if w := request(srv, "POST", "/api/v2/assessments", body, "Bearer "+testToken, "", false); w.Code != 422 || b.calls != 0 {
		t.Fatal(w.Code)
	}
	if w := request(srv, "POST", "/api/v2/assessments", body, "Bearer "+testToken, "save", false); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	b.failure = true
	if w := request(srv, "POST", "/api/v2/assessments", body, "Bearer "+testToken, "pending", false); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if w := request(srv, "GET", "/api/v2/experiments/"+testID+"/assessment-preview", "", "Bearer "+testToken, "", false); w.Code != 200 {
		t.Fatal(w.Code)
	}
}
