package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentcontrolplane/datasets"
	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
)

func execution(t *testing.T, scenario string) Execution {
	t.Helper()
	raw, source, err := datasets.MVP()
	if err != nil {
		t.Fatal(err)
	}
	var manifest domain.Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	d := domain.Dataset{ID: uuid.NewString(), Manifest: manifest, ManifestSHA256: domain.SHA256(raw), SourceSHA256: source}
	p := domain.Profile{ID: uuid.NewString(), RunnerImageID: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Enabled: true, SourceKind: "fake", Config: domain.ProfileConfig{Budget: domain.Budget{MaxSteps: 16, AgentSeconds: 1, VerifierSeconds: 1, HardSeconds: 3, MaxCostUSD: "0.50"}, Scenarios: map[string]string{manifest.Tasks[0].ID: scenario}}}
	config, _ := domain.CanonicalJSON(p.Config)
	p.ConfigSHA256 = domain.SHA256(config)
	snapshot, hash, err := domain.BuildSnapshot(d, manifest.Tasks[0].ID, p)
	if err != nil {
		t.Fatal(err)
	}
	task := domain.Task{ID: uuid.NewString(), CaseID: manifest.Tasks[0].ID, InputSHA256: hash, InputSnapshot: snapshot}
	e, err := NewExecution(task, domain.Attempt{ID: uuid.NewString(), DeploymentID: "mvp", TaskID: task.ID, State: domain.Running})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestFakeDurableResultReuse(t *testing.T) {
	e := execution(t, "success")
	root := t.TempDir()
	f := &Fake{DataRoot: root}
	r, err := f.EnsureResult(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != domain.Succeeded || r.Verdict != domain.Passed || r.CostUSD != nil || r.CostStatus != "unknown" {
		t.Fatalf("unexpected result: %+v", r)
	}
	path := filepath.Join(root, e.Attempt.ID, "output", "result.json")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := (&Fake{DataRoot: root}).EnsureResult(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(r)
	b, _ := json.Marshal(again)
	after, _ := os.Stat(path)
	if string(a) != string(b) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("existing result was rewritten")
	}
	if err = os.WriteFile(filepath.Join(root, e.Attempt.ID, "output", "agent.json"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = f.EnsureResult(context.Background(), e)
	var permanent *PermanentError
	if !errors.As(err, &permanent) || permanent.Category != "artifact_corrupt" {
		t.Fatalf("corrupt artifact accepted: %v", err)
	}
}

func TestFakeResumesAfterContextCancellation(t *testing.T) {
	e := execution(t, "wait")
	root := t.TempDir()
	f := &Fake{DataRoot: root}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := f.EnsureResult(ctx, e); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected interrupted wait: %v", err)
	}
	path := filepath.Join(root, e.Attempt.ID, "output", "started.json")
	before, _ := os.ReadFile(path)
	r, err := (&Fake{DataRoot: root}).EnsureResult(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) || r.State != domain.TimedOut {
		t.Fatal("interruption restarted or cancelled execution")
	}
}

func TestResultRejectsUnknownCostAndIdentity(t *testing.T) {
	e := execution(t, "success")
	r := Failure(e, "protocol_error")
	cost := "0"
	r.CostUSD = &cost
	if r.Validate(e) == nil {
		t.Fatal("unknown usage reported as zero")
	}
	r.CostUSD = nil
	r.AttemptID = uuid.NewString()
	if r.Validate(e) == nil {
		t.Fatal("foreign result accepted")
	}
}
