package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
)

type badCaseBackend struct {
	stubBackend
	calls   int
	failure bool
	notes   string
}

func (b *badCaseBackend) CreateBadCase(_ context.Context, _ string, in service.BadCaseInput) (service.BadCaseCreatedResponse, error) {
	b.calls++
	b.notes = in.Notes
	return service.BadCaseCreatedResponse{Status: 202, Body: service.BadCaseCreated{ID: testID, RevisionID: testID}}, nil
}
func (b *badCaseBackend) ReviseBadCase(_ context.Context, _, _ string, in service.BadCasePatch) (service.BadCaseCreatedResponse, error) {
	b.calls++
	if b.failure {
		return service.BadCaseCreatedResponse{}, &service.Error{Status: 409, Code: "revision_conflict", Message: "case has changed"}
	}
	if in.Notes != nil {
		b.notes = *in.Notes
	}
	return service.BadCaseCreatedResponse{Status: 202, Body: service.BadCaseCreated{ID: testID, RevisionID: testID}}, nil
}
func (b *badCaseBackend) BadCase(context.Context, string, string) (service.BadCaseView, error) {
	return service.BadCaseView{ID: testID, Revision: service.BadCaseRevisionView{ID: testID, Annotation: domain.BadCaseAnnotation{Notes: testToken}}}, nil
}
func (b *badCaseBackend) ExportBadCase(context.Context, string, string) (service.BadCaseExport, error) {
	return service.BadCaseExport{BadCaseID: testID, Revision: service.BadCaseRevisionView{ID: testID, Annotation: domain.BadCaseAnnotation{Notes: testToken}}}, nil
}
func (b *badCaseBackend) BadCases(context.Context, service.BadCaseQuery) (service.BadCasePage, error) {
	return service.BadCasePage{Items: []service.BadCaseListItem{{ID: testID, Notes: testToken}}}, nil
}
func (b *badCaseBackend) BadCaseRevisions(context.Context, string, service.PageInput) (service.BadCaseRevisionPage, error) {
	return service.BadCaseRevisionPage{Items: []service.BadCaseRevisionView{{ID: testID, Annotation: domain.BadCaseAnnotation{Notes: testToken}}}}, nil
}
func TestBadCaseRoutesAuthenticationValidationAndExport(t *testing.T) {
	b := &badCaseBackend{}
	s := server(t, b)
	base := "/api/v2/bad-cases"
	item := base + "/" + testID
	for _, path := range []string{base, item, item + "/revisions", item + "/export"} {
		if w := request(s, "GET", path, "", "", "", false); w.Code != 401 {
			t.Fatal(w.Code)
		}
		w := request(s, "GET", path, "", "Bearer "+testToken, "", false)
		if w.Code != 200 || strings.Contains(w.Body.String(), testToken) || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	body := fmt.Sprintf(`{"attempt_id":"%s","category":"tool","notes":"%s"}`, testID, testToken)
	if w := request(s, "POST", base, body, "Bearer "+testToken, "", false); w.Code != 422 || b.calls != 0 {
		t.Fatal(w.Code)
	}
	if w := request(s, "POST", base, body, "Bearer "+testToken, "create", false); w.Code != 202 || strings.Contains(b.notes, testToken) {
		t.Fatal(w.Code, w.Body.String())
	}
	patch := fmt.Sprintf(`{"expected_revision_id":"%s","notes":"%s"}`, testID, testToken)
	if w := request(s, "PATCH", item, patch, "Bearer "+testToken, "patch", false); w.Code != 202 || strings.Contains(b.notes, testToken) {
		t.Fatal(w.Code, w.Body.String())
	}
	b.failure = true
	if w := request(s, "PATCH", item, patch, "Bearer "+testToken, "conflict", false); w.Code != 409 || !strings.Contains(w.Body.String(), "revision_conflict") {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, path := range []string{base + "?status=archived", base + "?category=other", base + "?limit=101", item + "?revision_id=invalid", item + "/revisions?limit=0"} {
		if w := request(s, "GET", path, "", "Bearer "+testToken, "", false); w.Code != 422 {
			t.Fatal(path, w.Code, w.Body.String())
		}
	}
	if w := request(s, "PATCH", item, `{"notes":"no version"}`, "Bearer "+testToken, "no-version", false); w.Code != 422 {
		t.Fatal(w.Code)
	}
	if w := request(s, "GET", item+"/export", "", "Bearer "+testToken, "", false); !strings.Contains(w.Header().Get("Content-Disposition"), "attachment;") || !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		t.Fatal(w.Header())
	}
}
