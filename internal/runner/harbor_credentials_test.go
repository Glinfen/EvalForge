package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
)

func TestHarborCredentialsAreSelectedAndTransient(t *testing.T) {
	r, err := ParseRunV2(fixture(t, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.Snapshot.SourceKind = "real"
	r.Snapshot.Config.AgentKind = "codex"
	r.Snapshot.Config.Provider = "fixture"
	r.Snapshot.Config.Model = "fixture-model"
	r.Snapshot.Config.CredentialRef = "SELECTED_API_KEY"
	r.Snapshot.Config.Metering = &domain.Metering{URL: "https://meter", Tariff: domain.Tariff{Revision: "test", Currency: "USD", Input: "1", Cached: "0", Output: "1", FX: "1", FXRevision: "test", Window: "all"}}
	r.Snapshot.Config.ModelParameters.ReasoningEffort = "high"
	r.Snapshot.Config.PermissionMode = "codex_exec"
	r.Snapshot.Config.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.169.0", Adapter: "acp-codex-swe-rebench-0.169.0-1"}
	r.RequiredVersions = r.Snapshot.Config.Versions
	config, _ := domain.CanonicalJSON(r.Snapshot.Config)
	r.Snapshot.ConfigSHA256 = domain.SHA256(config)
	raw, _ := json.Marshal(r)
	r.InputSHA256, _ = RunHashV2(raw)
	e := ExecutionV2{Run: r, Attempt: domain.Attempt{ID: r.AttemptID, DeploymentID: "test"}}
	t.Setenv("SELECTED_API_KEY", "synthetic-selected")
	t.Setenv("OTHER_API_KEY", "synthetic-unselected")
	var requests []map[string]json.RawMessage
	h := &Harbor{DeploymentID: "test", CredentialAllowlist: map[string]bool{"SELECTED_API_KEY": true},
		Control: func(_ context.Context, raw []byte) ([]byte, error) {
			if strings.Contains(string(raw), "synthetic-unselected") || strings.Contains(string(raw), "synthetic-selected") {
				t.Fatal("unselected secret propagated")
			}
			var request map[string]json.RawMessage
			if err := json.Unmarshal(raw, &request); err != nil {
				t.Fatal(err)
			}
			requests = append(requests, request)
			return []byte(`{"state":"created","resources":[],"unresolved":[]}`), nil
		}}
	if _, err = h.operation(context.Background(), e, "create"); err == nil {
		t.Fatal("real flag bypassed")
	}
	h.RealRunsEnabled = true
	if _, err = h.operation(context.Background(), e, "create"); err == nil {
		t.Fatal("upstream credentials bypassed missing meter")
	}
	h.OperationCredential = func(ExecutionV2) (string, error) { return "scoped-operation-token", nil }
	interactive := e
	interactive.Run.Snapshot.Config.PermissionMode = "autonomous"
	config, _ = domain.CanonicalJSON(interactive.Run.Snapshot.Config)
	interactive.Run.Snapshot.ConfigSHA256 = domain.SHA256(config)
	raw, _ = json.Marshal(interactive.Run)
	interactive.Run.InputSHA256, _ = RunHashV2(raw)
	for _, action := range []string{"create", "start"} {
		if _, err = h.operation(context.Background(), interactive, action); err == nil || err.Error() != "evaluation_mode_required" || len(requests) != 0 {
			t.Fatal("worker accepted a real attempt without evaluation mode", action, err)
		}
	}
	if _, err = h.operation(context.Background(), e, "create"); err != nil {
		t.Fatal(err)
	}
	var selected map[string]string
	json.Unmarshal(requests[0]["credentials"], &selected)
	if len(selected) != 1 || selected["SELECTED_API_KEY"] != "scoped-operation-token" {
		t.Fatal("wrong credential selection")
	}
	if strings.Contains(string(requests[0]["run"]), "scoped-operation-token") {
		t.Fatal("secret entered frozen run")
	}
	h.RealRunsEnabled = false
	if _, err = h.operation(context.Background(), e, "stop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := requests[1]["credentials"]; ok {
		t.Fatal("cleanup propagated credentials")
	}
}
