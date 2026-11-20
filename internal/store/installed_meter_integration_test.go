//go:build integration && linux

package store_test

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestInstalledAgentsThroughMeter(t *testing.T) {
	addr := os.Getenv("ACP_METER_GATE_BIND")
	if addr == "" {
		t.Skip("requires isolated Docker gate, Python and installed task image")
	}
	p, _ := testutil.Database(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, profile := v2Catalog(t, p, ctx)
	st := store.New(p)
	python := "/opt/acp/venv/bin/python"
	log := filepath.Join(t.TempDir(), "received.jsonl")
	up := exec.CommandContext(ctx, python, "../../testdata/vnext/task07/transport_stub.py", "meter", log)
	if err := up.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { up.Process.Kill(); up.Wait() }()
	for i := 0; i < 100; i++ {
		c, err := net.DialTimeout("tcp", "127.0.0.1:17891", time.Millisecond*100)
		if err == nil {
			c.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	proxy := &meter.Proxy{Ledger: st, Record: func(ctx context.Context, id string, e store.UsageEvidence) error {
		return store.RecordUsage(ctx, p, id, e)
	}, Transport: http.DefaultTransport, Deployment: "mvp", Provider: "fixture", Account: "ACP_FIXTURE_API_KEY", Key: "synthetic-selected", Upstream: "http://127.0.0.1:17891"}
	ln, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "tls")
	if out, err := exec.CommandContext(ctx, python, "../../scripts/prepare_meter_tls.py", dir, addr).CombinedOutput(); err != nil {
		t.Fatalf("prepare TLS: %v %s", err, out)
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(proxy)
	server.Listener.Close()
	server.Listener = ln
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	defer server.Close()
	for _, kind := range []string{"codex", "patchloop"} {
		t.Run(kind, func(t *testing.T) {
			_, a := v2TaskAttempt(t, p, ctx, d, profile)
			g := newGrade(t, p, ctx, a.ID, newEvaluator(t, p, ctx), "initial", nil)
			session(t, p, ctx, a.ID, g)
			mustSQL(t, p, ctx, `UPDATE execution_sessions SET launch_requested_at=now(),deadline=now()+interval '5 minutes' WHERE owner_id=$1`, a.ID)
			o := domain.Owner{Kind: "attempt", ID: a.ID}
			token := store.UsageToken("fixture-only", "mvp", o, "fixture")
			c := domain.ProfileConfigV2{AgentKind: kind, Provider: "fixture", Model: "fixture-model", CredentialRef: "ACP_FIXTURE_API_KEY", ModelParameters: domain.ModelParameters{ReasoningEffort: "high"}, Metering: &domain.Metering{URL: server.URL, IncludeUsage: true, Tariff: domain.Tariff{Revision: "test", Currency: "USD", Input: "1", Cached: "0.1", Output: "2", FX: "1", FXRevision: "test", Window: "all"}}}
			c.Metering.CAPEM = string(ca)
			if !c.Metering.Trusts([]string{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}) {
				t.Fatal("readiness rejected the registered CA or host")
			}
			if err := st.EnrollUsage(ctx, o, c, token); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, python, "../../executor/tests/meter_trial.py", kind, a.ID, server.URL)
			cmd.Env = append(os.Environ(), "ACP_FIXTURE_API_KEY="+token, "ACP_METER_TEST_CA="+string(ca))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("adapter: %v %s", err, out)
			}
			v, err := st.UsagePage(ctx, a.ID, time.Now(), 0, 30)
			if err != nil || v.Estimated != 1 || v.Pending != 0 || v.Cost.KnownUSD != "0.000116" {
				t.Fatalf("installed adapter ledger %+v %v", v, err)
			}
			if kind == "patchloop" && (len(v.Items) != 1 || v.Items[0].Logical == "" || v.Items[0].Retry == nil || *v.Items[0].Retry != 0) {
				t.Fatal("current PatchLoop task runtime did not publish native retry identity")
			}
		})
	}
	f, err := os.Open(log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	for _, path := range []string{"/responses", "/chat/completions"} {
		var rec struct {
			Path, Model string
			Reasoning   struct{ Effort string }
			Effort      string `json:"reasoning_effort"`
			Tools       int    `json:"tool_count"`
			Limit       *int   `json:"output_limit"`
			Selected    bool   `json:"selected_credential"`
		}
		if err := decoder.Decode(&rec); err != nil {
			t.Fatal(err)
		}
		if rec.Path != path || rec.Model != "fixture-model" || !rec.Selected || rec.Tools < 1 || (rec.Reasoning.Effort != "high" && rec.Effort != "high") {
			t.Fatalf("provider wire differs: %+v", rec)
		}
		if path == "/chat/completions" && (rec.Limit == nil || *rec.Limit != 4096) {
			t.Fatal("PatchLoop output limit changed", rec.Limit)
		}
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		t.Fatal("unexpected additional provider request")
	}
}
