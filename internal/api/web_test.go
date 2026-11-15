package api_test

import (
	"agentcontrolplane/internal/api"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebRoutingAndIsolation(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "index.html"), []byte("<html>workspace</html>"), 0600)
	os.Mkdir(filepath.Join(root, "assets"), 0700)
	os.WriteFile(filepath.Join(root, "assets", "app.js"), []byte("export {}"), 0600)
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(404)
		w.Write([]byte(`{"detail":"not found"}`))
	})
	handler := api.WithWeb(fallback, root)
	for _, tc := range []struct {
		path string
		code int
		html bool
	}{{"/", 200, true}, {"/experiments/fixture", 200, true}, {"/attempts/fixture", 200, true}, {"/assets/app.js", 200, false}, {"/api/v2/missing", 404, false}, {"/assets/missing.js", 404, false}, {"/.env", 404, false}, {"/assets/../.env", 404, false}} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
			if w.Code != tc.code || strings.Contains(w.Body.String(), "<html>") != tc.html {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	w := httptest.NewRecorder()
	api.WithWeb(fallback, filepath.Join(root, "absent")).ServeHTTP(w, httptest.NewRequest("GET", "/api/v2/catalog", nil))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestWebNullableResponseContract(t *testing.T) {
	s := server(t, nil)
	for _, field := range [][2]string{{"AssessmentReport", "comparison"}, {"Score", "target_ref"}} {
		property := s.API.OpenAPI().Components.Schemas.Map()[field[0]].Properties[field[1]]
		if len(property.AnyOf) != 2 || property.AnyOf[0].Ref == "" || property.AnyOf[1].Type != "null" {
			t.Fatalf("%s.%s must allow its object reference or null", field[0], field[1])
		}
	}
}
