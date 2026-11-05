//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/testutil"
)

func TestHTTPArtifactAuthorizationAndPersistence(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	var c service.Created
	call(t, s, "POST", "/api/v1/tasks", e.Input(0), "artifact", 202, &c)
	path := "/api/v1/attempts/" + c.AttemptID + "/artifacts/agent.json"
	if w := request(s, "GET", path, "", "", "", false); w.Code != 401 {
		t.Fatal("artifact lacks auth")
	}
	call(t, s, "GET", path, nil, "", 409, nil)
	e.Start(t, nil)
	awaitTerminal(t, e, c.AttemptID)
	w := call(t, s, "GET", path, nil, "", 200, nil)
	if !json.Valid(w.Body.Bytes()) || strings.Contains(w.Body.String(), testToken) || w.Header().Get("ETag") == "" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("invalid artifact response")
	}
	before := w.Body.String()
	// Reconstructing the API uses only persisted state and the shared read-only root.
	s = server(t, e.Service)
	if after := call(t, s, "GET", path, nil, "", 200, nil); after.Body.String() != before {
		t.Fatal("API restart changed artifact")
	}
	for _, name := range []string{".env", "result.json", "launch.json", "..%2f..%2f.env", "%2e%2e%5c.env"} {
		w := request(s, "GET", "/api/v1/attempts/"+c.AttemptID+"/artifacts/"+name, "", "Bearer "+testToken, "", false)
		if w.Code < 400 {
			t.Fatalf("unregistered/traversal path accepted: %s", name)
		}
	}
	file := filepath.Join(e.Root, c.AttemptID, "output/agent.json")
	if err := os.WriteFile(file, []byte(`{"tampered":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	bad := call(t, s, "GET", path, nil, "", 409, nil)
	if strings.Contains(bad.Body.String(), "tampered") || strings.Contains(bad.Body.String(), e.Root) {
		t.Fatal("rejected artifact leaked bytes/path")
	}
}

func TestReadinessChecksSchemaAfterStartup(t *testing.T) {
	e := testutil.New(t)
	s, err := api.NewServer(testToken, e.Service, func(ctx context.Context) error {
		if err := e.Service.Pool.Ping(ctx); err != nil {
			return err
		}
		return platform.CheckSchema(ctx, e.Service.Pool)
	})
	if err != nil {
		t.Fatal(err)
	}
	call(t, s, "GET", "/readyz", nil, "", 200, nil)
	if _, err = e.Service.Pool.Exec(e.Context, "ALTER TABLE goose_db_version RENAME TO unavailable_version"); err != nil {
		t.Fatal(err)
	}
	call(t, s, "GET", "/healthz", nil, "", 200, nil)
	call(t, s, "GET", "/readyz", nil, "", 503, nil)
	if _, err = e.Service.Pool.Exec(e.Context, "ALTER TABLE unavailable_version RENAME TO goose_db_version"); err != nil {
		t.Fatal(err)
	}
	call(t, s, "GET", "/readyz", nil, "", 200, nil)
}
