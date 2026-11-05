package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
)

const testToken = "api-unit-test-token"
const testID = "0b266e55-a6cd-4401-9dfc-9ffbc18ac66b"

type stubBackend struct {
	api.Backend
	submitCalls int
	submitErr   error
}

func (b *stubBackend) Submit(_ context.Context, _ string, _ service.SubmitInput) (service.CreatedResponse, error) {
	b.submitCalls++
	return service.CreatedResponse{Status: 202, Body: service.Created{TaskID: testID, AttemptID: testID, State: domain.Queued, SourceKind: "fake"}}, b.submitErr
}
func (b *stubBackend) Retry(context.Context, string, string) (service.CreatedResponse, error) {
	return service.CreatedResponse{Status: 202, Body: service.Created{TaskID: testID, AttemptID: testID, State: domain.Queued, SourceKind: "fake"}}, nil
}
func (b *stubBackend) Cancel(context.Context, string) (service.CancelResponse, error) {
	return service.CancelResponse{Status: 200, Attempt: domain.Attempt{ID: testID, TaskID: testID, State: domain.Cancelled, Verdict: domain.NotRun}, SourceKind: "fake"}, nil
}
func (b *stubBackend) Tasks(ctx context.Context, p service.PageInput) (service.TaskPage, error) {
	if p.Cursor != "" {
		return (&service.Service{}).Tasks(ctx, p)
	}
	return service.TaskPage{Items: []service.TaskView{}}, nil
}

func server(t *testing.T, b api.Backend) *api.Server {
	t.Helper()
	s, err := api.NewServer(testToken, b, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func request(s *api.Server, method, path, body, auth, key string, chunked bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if chunked {
		r.ContentLength = -1
	}
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, r)
	return w
}
func TestBusinessAuthenticationAndValidation(t *testing.T) {
	b := &stubBackend{}
	s := server(t, b)
	for _, path := range []string{"/api/v1/tasks", "/api/v1/tasks/" + testID, "/api/v1/attempts/" + testID, "/api/v1/datasets", "/api/v1/datasets/" + testID, "/api/v1/profiles"} {
		w := request(s, "GET", path, "", "", "", false)
		if w.Code != 401 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		if !strings.Contains(w.Body.String(), `"code":"unauthorized"`) {
			t.Fatal(w.Body.String())
		}
	}
	valid := `{"dataset_version_id":"` + testID + `","case_id":"calculator-division","profile_id":"` + testID + `"}`
	for _, tt := range []struct {
		name, body, key string
		status          int
		chunked         bool
	}{
		{"valid", valid, "key", 202, false}, {"missing-key", valid, "", 422, false}, {"syntax", "{", "key", 400, false},
		{"invalid-id", strings.Replace(valid, testID, "not-a-uuid", 1), "key", 422, false},
		{"unknown-field", strings.TrimSuffix(valid, "}") + `,"provider_url":"https://example.invalid"}`, "key", 422, false},
		{"limit", strings.Repeat("x", api.MaxBodyBytes+1), "key", 413, false}, {"chunked-limit", strings.Repeat("x", api.MaxBodyBytes+1), "key", 413, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := request(s, "POST", "/api/v1/tasks", tt.body, "Bearer "+testToken, tt.key, tt.chunked)
			if w.Code != tt.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if w.Code >= 400 {
				var p map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				if p["code"] == nil {
					t.Fatal("missing stable code")
				}
			}
		})
	}
	if b.submitCalls != 1 {
		t.Fatalf("invalid requests reached backend: %d", b.submitCalls)
	}
	for _, path := range []string{"/api/v1/tasks?limit=101", "/api/v1/tasks?state=invalid", "/api/v1/tasks?limit=0"} {
		if w := request(s, "GET", path, "", "Bearer "+testToken, "", false); w.Code != 422 {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	if w := request(s, "GET", "/api/v1/tasks?cursor=broken", "", "Bearer "+testToken, "", false); w.Code != 400 {
		t.Fatalf("bad cursor: %d %s", w.Code, w.Body.String())
	}
}

func TestEmptyActionBodiesAndErrorRedaction(t *testing.T) {
	b := &stubBackend{}
	s := server(t, b)
	if w := request(s, "POST", "/api/v1/tasks/"+testID+"/retry", "", "Bearer "+testToken, "retry-key", false); w.Code != 202 {
		t.Fatalf("retry: %d %s", w.Code, w.Body.String())
	}
	if w := request(s, "POST", "/api/v1/attempts/"+testID+"/cancel", "", "Bearer "+testToken, "", false); w.Code != 200 {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	b.submitErr = errors.New("postgres://user:should-not-leak@database/db")
	w := request(s, "POST", "/api/v1/tasks", `{"dataset_version_id":"`+testID+`","case_id":"x","profile_id":"`+testID+`"}`, "Bearer "+testToken, "key", false)
	if w.Code != 503 || strings.Contains(w.Body.String(), "should-not-leak") {
		t.Fatalf("unsafe dependency error: %s", w.Body.String())
	}
	if _, err := api.NewServer("", b, nil); err == nil {
		t.Fatal("empty API token accepted")
	}
}

func TestOpenAPIAndHealth(t *testing.T) {
	s := server(t, &stubBackend{})
	for _, path := range []string{"/healthz", "/readyz", "/openapi.json", "/docs"} {
		w := request(s, http.MethodGet, path, "", "", "", false)
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	w := request(s, "GET", "/openapi.json", "", "", "", false)
	var spec struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &spec); err != nil {
		t.Fatal(err)
	}
	for path, methods := range spec.Paths {
		if strings.HasPrefix(path, "/api/v1/") {
			for _, op := range methods {
				if op["security"] == nil {
					t.Fatalf("missing auth schema for %s", path)
				}
			}
		}
	}
	cancelResponses := spec.Paths["/api/v1/attempts/{id}/cancel"]["post"]["responses"].(map[string]any)
	for _, status := range []string{"200", "202"} {
		response, ok := cancelResponses[status].(map[string]any)
		if !ok || response["content"] == nil {
			t.Fatalf("cancel response %s missing from OpenAPI", status)
		}
	}
}
