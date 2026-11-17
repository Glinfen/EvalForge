package api_test

import (
	"agentcontrolplane/internal/service"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type experimentBackend struct {
	stubBackend
	calls int
}

func (b *experimentBackend) CreateExperiment(_ context.Context, _ string, in service.ExperimentInput) (service.ExperimentCreatedResponse, error) {
	b.calls++
	return service.ExperimentCreatedResponse{Status: 202, Body: service.ExperimentCreated{ExperimentID: testID, Purpose: in.Purpose, Total: len(in.CaseIDs) * len(in.ProfileIDs) * in.RepeatCount}}, nil
}
func TestExperimentHTTPContract(t *testing.T) {
	b := &experimentBackend{}
	s := server(t, b)
	body := `{"dataset_version_id":"` + testID + `","profile_ids":["` + testID + `"],"case_ids":["tiny-fix"]}`
	for _, tt := range []struct {
		name, body, key string
		status          int
	}{
		{"valid", body, "key", 202}, {"missing key", body, "", 422}, {"unknown", strings.TrimSuffix(body, "}") + `,"credential_ref":"SECRET"}`, "key", 422},
		{"repeats", strings.TrimSuffix(body, "}") + `,"repeat_count":3}`, "key", 202},
		{"two runs", strings.TrimSuffix(body, "}") + `,"repeat_count":2}`, "key", 422},
		{"too many repeats", strings.TrimSuffix(body, "}") + `,"repeat_count":101}`, "key", 422},
		{"zero repeat", strings.TrimSuffix(body, "}") + `,"repeat_count":0}`, "key", 422},
		{"empty cases", strings.Replace(body, `["tiny-fix"]`, `[]`, 1), "key", 422}, {"oversize", strings.Repeat("x", 65537), "key", 413},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := request(s, "POST", "/api/v2/experiments", tt.body, "Bearer "+testToken, tt.key, true)
			if w.Code != tt.status || strings.Contains(w.Body.String(), "SECRET") {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	if b.calls != 2 {
		t.Fatal("invalid requests reached backend", b.calls)
	}
	for _, tt := range []struct{ method, path string }{{"POST", "/api/v2/experiments"}, {"GET", "/api/v2/experiments"}, {"GET", "/api/v2/experiments/" + testID}, {"GET", "/api/v2/experiments/" + testID + "/samples"}, {"GET", "/api/v2/attempts/" + testID}, {"POST", "/api/v2/attempts/" + testID + "/cancel"}, {"POST", "/api/v2/samples/" + testID + "/attempts"}} {
		if w := request(s, tt.method, tt.path, "{}", "", "", false); w.Code != 401 {
			t.Fatal(tt.path, w.Code)
		}
	}
	for _, path := range []string{"/api/v2/unknown", "/api/unknown"} {
		if w := request(s, "GET", path, "", "Bearer "+testToken, "", false); w.Code != 404 || !strings.Contains(w.Body.String(), `"code":"not_found"`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	w := request(s, "GET", "/openapi.json", "", "", "", false)
	var schema map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &schema); err != nil {
		t.Fatal(err)
	}
	paths := schema["paths"].(map[string]any)
	cancel := paths["/api/v2/attempts/{id}/cancel"].(map[string]any)["post"].(map[string]any)["responses"].(map[string]any)
	if cancel["200"] == nil || cancel["202"] == nil {
		t.Fatal("cancel statuses missing from OpenAPI")
	}
	for _, private := range []string{"credential_ref", "executor_image", "task_path"} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatal("private field in schema", private)
		}
	}
}
