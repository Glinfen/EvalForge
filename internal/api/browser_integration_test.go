//go:build integration

package api_test

import (
	"agentcontrolplane/internal/api"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Explicit opt-in fixture: real HTTP, real PostgreSQL and River, fake execution.
// ACP_TEST_ASSISTANT_PYTHON enables the actual SDK against a loopback scripted provider.
func TestBrowserFixture(t *testing.T) {
	ready := os.Getenv("ACP_BROWSER_READY")
	if ready == "" {
		t.Skip("browser fixture not requested")
	}
	e := newExperimentEnv(t)
	browserContext, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	e.ctx = browserContext
	if python := os.Getenv("ACP_TEST_ASSISTANT_PYTHON"); python != "" {
		enableBrowserAnalysis(t, e, python)
	}
	e.start(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("../../web/dist")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: api.WithWeb(e.http.Handler, root), ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(listener)
	defer server.Close()
	data, _ := json.Marshal(map[string]string{"url": "http://" + listener.Addr().String(), "token": testToken})
	if err = os.WriteFile(ready, data, 0600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(ready)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			t.Fatal("browser fixture timed out")
		case <-ticker.C:
			if _, err := os.Stat(ready + ".done"); err == nil {
				return
			}
		}
	}
}
