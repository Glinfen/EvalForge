package api_test

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"context"
	"fmt"
	"strings"
	"testing"
)

type gradeBackend struct {
	stubBackend
	calls   int
	failure bool
}

func (b *gradeBackend) CreateGrade(_ context.Context, id, key string, in service.GradeInput) (service.GradeCreatedResponse, error) {
	b.calls++
	if b.failure {
		return service.GradeCreatedResponse{}, &service.Error{Status: 422, Code: "evidence_insufficient", Message: "fixed evidence unavailable"}
	}
	return service.GradeCreatedResponse{Status: 202, Body: service.GradeCreated{ID: testID, AttemptID: id, State: domain.Queued, InputSHA256: strings.Repeat("a", 64)}}, nil
}
func (b *gradeBackend) Grade(context.Context, string, string, int) (service.GradeView, error) {
	return service.GradeView{ID: testID, Scores: []domain.Score{}}, nil
}
func (b *gradeBackend) Grades(context.Context, string, string, int) (service.GradePage, error) {
	return service.GradePage{Items: []service.GradeCreated{}}, nil
}
func (b *gradeBackend) GradeEvaluators(context.Context) ([]domain.EvaluatorRevision, error) {
	return []domain.EvaluatorRevision{}, nil
}
func TestGradeRoutesAuthenticationIdempotencyAndBounds(t *testing.T) {
	b := &gradeBackend{}
	s := server(t, b)
	path := "/api/v2/attempts/" + testID + "/grade-runs"
	body := fmt.Sprintf(`{"mode":"trace_rule","evaluator_revision_id":"%s","trace_revision_id":"%s","parent_grade_run_id":"%s","reason":"fixed evidence","retry":false}`, testID, testID, testID)
	for _, p := range []string{path, "/api/v2/grade-runs/" + testID, "/api/v2/evaluators"} {
		if w := request(s, "GET", p, "", "", "", false); w.Code != 401 {
			t.Fatal(w.Code)
		}
		if w := request(s, "GET", p, "", "Bearer "+testToken, "", false); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := request(s, "POST", path, body, "Bearer "+testToken, "", false); w.Code != 422 {
		t.Fatal(w.Code, w.Body.String())
	}
	if b.calls != 0 {
		t.Fatal("missing key reached backend")
	}
	if w := request(s, "POST", path, body, "Bearer "+testToken, "grade-key", false); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	b.failure = true
	if w := request(s, "POST", path, body, "Bearer "+testToken, "missing", false); w.Code != 422 || !strings.Contains(w.Body.String(), "evidence_insufficient") {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, q := range []string{"?limit=101", "?limit=0"} {
		if w := request(s, "GET", "/api/v2/grade-runs/"+testID+q, "", "Bearer "+testToken, "", false); w.Code != 422 {
			t.Fatal(w.Code)
		}
	}
}
