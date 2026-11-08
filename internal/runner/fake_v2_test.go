package runner

import (
	"agentcontrolplane/internal/domain"
	"os"
	"testing"
)

func TestFakeV2DeterminismAndIsolation(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/vnext/protocol/run.json")
	if err != nil {
		t.Fatal(err)
	}
	run, err := ParseRunV2(raw)
	if err != nil {
		t.Fatal(err)
	}
	first, err := (FakeV2{}).Result(run, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := (FakeV2{}).Result(run, false)
	if err != nil || first.ResultSHA256 != second.ResultSHA256 {
		t.Fatal("fake delivery changed result", err)
	}
	if first.AgentExecution.State != domain.Succeeded || len(first.InitialEvaluation.Scores) != 0 || first.Collection.TraceCompleteness != "unavailable" || !first.Collection.ResourcesStopped {
		t.Fatal(first)
	}
	cancelled, err := (FakeV2{}).Result(run, true)
	if err != nil || cancelled.AgentExecution.State != domain.Cancelled || cancelled.InitialEvaluation.State != domain.Cancelled {
		t.Fatal(cancelled, err)
	}
	run.Snapshot.SourceKind = "real"
	run.Snapshot.Config.AgentKind = "codex"
	run.Snapshot.Config.Provider = "fixture"
	run.Snapshot.Config.Model = "fixture"
	run.Snapshot.Config.CredentialRef = "TEST_API_KEY"
	raw, _ = domain.CanonicalJSON(run.Snapshot.Config)
	run.Snapshot.ConfigSHA256 = domain.SHA256(raw)
	raw, _ = domain.CanonicalJSON(run)
	run.InputSHA256, _ = RunHashV2(raw)
	if err = run.Validate(); err != nil {
		t.Fatal("invalid real fixture", err)
	}
	if _, err = (FakeV2{}).Result(run, false); err == nil {
		t.Fatal("real profile was silently simulated")
	}
}
