package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"agentcontrolplane/internal/service"
)

type catalogBackend struct {
	stubBackend
	calls   int
	failure error
}

func (b *catalogBackend) CatalogV2(context.Context) (service.CatalogView, error) {
	return service.CatalogView{SchemaVersion: "2.0"}, b.failure
}
func (b *catalogBackend) Preflight(_ context.Context, in service.PreflightInput) (service.PreflightView, error) {
	b.calls++
	return service.PreflightView{Ready: true, Purpose: in.Purpose}, b.failure
}

func TestCatalogV2HTTPContract(t *testing.T) {
	b := &catalogBackend{}
	s := server(t, b)
	valid := `{"dataset_version_id":"` + testID + `","profile_ids":["` + testID + `"],"case_ids":["fixture"]}`
	for _, path := range []string{"/api/v2/catalog", "/api/v2/preflight"} {
		method, body := "GET", ""
		if strings.HasSuffix(path, "preflight") {
			method, body = "POST", valid
		}
		if w := request(s, method, path, body, "", "", false); w.Code != 401 {
			t.Fatalf("auth %s: %d", path, w.Code)
		}
		w := request(s, method, path, body, "Bearer "+testToken, "", false)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("response %d %s", w.Code, w.Body.String())
		}
	}
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"empty profiles", strings.Replace(valid, `["`+testID+`"]`, `[]`, 1), 422},
		{"too many profiles", strings.Replace(valid, `["`+testID+`"]`, `["a","b","c"]`, 1), 422},
		{"empty cases", strings.Replace(valid, `["fixture"]`, `[]`, 1), 422},
		{"purpose", strings.TrimSuffix(valid, "}") + `,"purpose":"arbitrary"}`, 422},
		{"unknown field", strings.TrimSuffix(valid, "}") + `,"credential_ref":"PRIVATE_SECRET"}`, 422},
		{"oversize", strings.Repeat("x", 65537), 413},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := request(s, "POST", "/api/v2/preflight", tt.body, "Bearer "+testToken, "", true)
			if w.Code != tt.status || strings.Contains(w.Body.String(), "PRIVATE_SECRET") {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	if b.calls != 1 {
		t.Fatalf("invalid inputs reached backend: %d", b.calls)
	}
	b.failure = errors.New("PRIVATE_SECRET /private/host/path")
	if w := request(s, "GET", "/api/v2/catalog", "", "Bearer "+testToken, "", false); w.Code != 503 || strings.Contains(w.Body.String(), "PRIVATE_SECRET") || strings.Contains(w.Body.String(), "/private/") {
		t.Fatal(w.Body.String())
	}
}

func TestCatalogSchemaAndReadOnlySettings(t *testing.T) {
	s := server(t, &catalogBackend{})
	w := request(s, "GET", "/openapi.json", "", "", "", false)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	for _, private := range []string{"credential_ref", "executor_image", "task_path", "proof_sha256"} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatalf("private field in OpenAPI: %s", private)
		}
	}
	for _, path := range []string{"/settings", "/settings/catalog.js", "/settings/catalog.css"} {
		w = request(s, "GET", path, "", "", "", false)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("settings %s: %d", path, w.Code)
		}
		if w = request(s, "POST", path, "", "Bearer "+testToken, "", false); w.Code < 400 {
			t.Fatalf("settings writable %s: %d", path, w.Code)
		}
	}
}
