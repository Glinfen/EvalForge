//go:build integration

package service_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/trace"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type adapterReady struct{ executionReadinessV2 }

func (adapterReady) HasCredential(string) bool { return true }

func TestAdapterCandidateLifecycle(t *testing.T) {
	e, s, d, _ := analysisFixture(t)
	ctx := e.ctx
	st := store.New(s.Pool)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	base, err := st.ProfileV2(ctx, s.AssistantProfileID)
	check(err)
	c := base.Config
	c.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.1.0", Adapter: "acp-patchloop-eval-a8ccc0667471-5"}
	c.PermissionMode = "sandboxed_benchmark_v1"
	c.Capabilities = domain.Capabilities{NativeTrace: true, StructuredOutput: true}
	entry := domain.ProfileRegistration{Name: "adapter-base", Revision: "1", SourceKind: "real", Enabled: true, Config: c, Preparation: domain.Preparation{State: "verified", CheckedAt: time.Now().UTC().Truncate(time.Microsecond), Evidence: domain.PreparationEvidence{DatasetManifestSHA256s: []string{e.e.Run.Snapshot.ManifestSHA256}, Versions: c.Versions, ProofSHA256: strings.Repeat("a", 64), Source: "scripted_endpoint", Unattended: true, Connectivity: "reachable", Budgets: domain.BudgetEnforcement{Time: "enforced", Cost: "estimated", Tokens: "unsupported"}}}}
	verified := entry.Preparation
	entry.Preparation.State = "prepared"
	entry.Preparation.Evidence.Source = "administrator"
	entry.Preparation.Evidence.Unattended = false
	entry.Preparation.Evidence.Connectivity = "unknown"
	entry.Preparation.Evidence.Budgets.Time = "unsupported"
	check(pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		_, err := store.New(tx).ImportCatalog(ctx, domain.CatalogRegistration{SchemaVersion: "2.0", Profiles: []domain.ProfileRegistration{entry}})
		return err
	}))
	check(s.Pool.QueryRow(ctx, `SELECT id FROM agent_profiles WHERE name=$1`, entry.Name).Scan(&s.AssistantProfileID))
	s.RealRunsEnabled = true
	s.V2SubmissionsDisabled = false
	s.Admission = e.s.Admission
	s.Harbor = &controlLifecycleV2{}
	s.AdapterDataset, s.AdapterCase = e.e.Run.Snapshot.DatasetVersionID, e.e.Run.Snapshot.Case.ID
	check(s.RefreshReadiness(ctx, adapterReady{}))
	initial, err := s.Preflight(ctx, service.PreflightInput{DatasetVersionID: s.AdapterDataset, ProfileIDs: []string{s.AssistantProfileID}, CaseIDs: []string{s.AdapterCase}})
	check(err)
	if initial.Ready {
		t.Fatal("unverified base accepted for a normal experiment")
	}
	s.AdapterSourceRoot = t.TempDir()
	src := filepath.Join(s.AdapterSourceRoot, "fixture-cli")
	check(os.Mkdir(src, 0700))
	check(os.CopyFS(src, os.DirFS("../../testdata/v05/cli/source")))
	check(os.WriteFile(filepath.Join(src, ".env"), []byte("excluded"), 0600))
	in := service.AnalysisInput{Mode: "adapt", TargetKind: "agent", SourcePath: "fixture-cli"}
	builtin := in
	builtin.Target = "codex"
	if _, err = s.CreateAnalysis(ctx, "native", builtin); err == nil {
		t.Fatal("built-in should use Harbor")
	}
	job, err := s.CreateAnalysis(ctx, "adapt", in)
	check(err)
	id := job.Body.ID
	retry, err := s.CreateAnalysis(ctx, "adapt", in)
	check(err)
	if retry.Body.ID != id {
		t.Fatal("duplicate adaptation")
	}
	stop, done := startAnalysis(t, ctx, s, d, id)
	stop()
	<-done
	out := filepath.Join(s.DataRoot, "mvp", "assistant", id, "output", "candidate")
	check(os.Mkdir(out, 0700))
	raw, err := os.ReadFile("../../testdata/v05/cli/adapter.json")
	check(err)
	check(os.WriteFile(filepath.Join(out, "adapter.json"), raw, 0600))
	d.state = "exited"
	check(s.ExecuteAnalysis(ctx, id))
	v, err := s.AdapterCandidate(ctx, id)
	check(err)
	if v.State != "verifying" || len(v.Inventory.Source) != 1 || len(v.Inventory.Excluded) != 1 || len(v.Files) != 2 {
		t.Fatalf("unexpected draft %s %s %+v", v.State, v.Reason, v.Inventory)
	}
	if _, err = s.PublishAdapter(ctx, id, service.CandidatePublish{SHA: v.SHA}); err == nil {
		t.Fatal("published before verification")
	}
	check(s.ReconcileAdapterCandidates(ctx))
	v, err = s.AdapterCandidate(ctx, id)
	check(err)
	if v.Attempt == "" {
		t.Fatalf("no candidate trial %s %s", v.State, v.Reason)
	}
	check(s.ReconcileAdapterCandidates(ctx))
	a, err := st.Attempt(ctx, v.Attempt)
	check(err)
	x, _, err := st.ExecutionV2(ctx, a)
	check(err)
	if _, err = s.RetrySample(ctx, a.TaskID, "retry"); err == nil {
		t.Fatal("public retry accepted verification")
	}
	if _, err = s.CreateExperiment(ctx, "forged", service.ExperimentInput{PreflightInput: service.PreflightInput{Purpose: "candidate_verification", AcceptanceManifestSHA256: v.SHA, DatasetVersionID: s.AdapterDataset, CaseIDs: []string{s.AdapterCase}, ProfileIDs: []string{x.Run.Snapshot.ProfileID}}}); err == nil {
		t.Fatal("public verification accepted")
	}
	check(st.MarkRunning(ctx, a.ID))
	observe := func(state string) func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
		return func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
			return runner.ObservationV2{State: state}, nil
		}
	}
	check(s.GuardExecutionV2(ctx, x, runner.ControlLaunch, observe("prepared")))
	token, err := s.OperationCredential(x)
	check(err)
	proxy := meter.Proxy{Deployment: "mvp", Ledger: st, Provider: c.Provider, Account: c.CredentialRef, Upstream: "http://127.0.0.1:1", Record: func(cx context.Context, rid string, ev store.UsageEvidence) error {
		return store.RecordUsage(cx, s.Pool, rid, ev)
	}}
	meterCall := func(credential, model string) string {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"model": model, "reasoning_effort": "none", "messages": []any{}})
		check(err)
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(payload)))
		req.Header.Set("Authorization", "Bearer "+credential)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if !strings.Contains(meterCall(token, "fixture"), "Scripted verification completed") {
		t.Fatal("fixed verification reached wrong endpoint")
	}
	finishTrial := func(x runner.ExecutionV2) {
		t.Helper()
		a := x.Attempt
		check(s.GuardExecutionV2(ctx, x, runner.ControlStop, observe("stopped")))
		// Controlled verifier artifact is imported by the normal grade/finalization path.
		data, _ := json.Marshal(map[string]any{"schema": "acp.verifier/1", "verifier_revision": x.Run.Snapshot.Case.VerifierRevision, "contract": "binary_reward_v1", "state": "succeeded", "passed": false, "rewards": map[string]int{"reward": 0}, "measurements": map[string]int{}, "error_category": nil})
		root, err := trace.OwnerRoot(s.DataRoot, "mvp", x.Run.Owner)
		check(err)
		fid := uuid.NewString()
		artifact := domain.ArtifactV2{ID: fid, Owner: x.Run.Owner, Role: "verifier_record", Path: "published/" + fid, Size: int64(len(data)), SHA256: domain.SHA256(data), State: "published", RedactionVersion: "fixture"}
		check(os.MkdirAll(filepath.Join(root, "published"), 0700))
		check(os.WriteFile(filepath.Join(root, artifact.Path), data, 0600))
		check(store.RegisterArtifact(ctx, s.Pool, artifact))
		zero := 0
		result, err := runner.SealResultV2(runner.ResultV2{ProtocolVersion: "2.0", Owner: x.Run.Owner, AttemptID: a.ID, SampleID: a.TaskID, InputSHA256: x.Run.InputSHA256, ActualVersions: x.Run.RequiredVersions, AgentExecution: &runner.AgentExecutionV2{State: domain.Succeeded, ExitCode: &zero}, InitialEvaluation: runner.EvaluationV2{GradeRunID: x.Run.InitialGradeID, State: domain.Succeeded, Scores: []domain.Score{}}, Collection: runner.CollectionV2{State: "complete", TraceCompleteness: "unavailable", ResourcesStopped: true, TotalBytes: artifact.Size, Sources: []runner.TraceSourceV2{}}, ArtifactManifest: []domain.ArtifactV2{artifact}}, x.Run)
		check(err)
		check(s.FinalizeV2(ctx, x, result, completeGradeNoop))
	}
	finishTrial(x)
	check(s.ReconcileAdapterCandidates(ctx))
	v, err = s.AdapterCandidate(ctx, id)
	check(err)
	if v.State != "verified" || v.Proof == nil || string(v.Proof.Rewards["reward"]) != "0" || v.Proof.Requests != 1 {
		t.Fatalf("invalid proof %+v %s", v.Proof, v.Reason)
	}
	if _, err = s.PublishAdapter(ctx, id, service.CandidatePublish{SHA: v.SHA, Proof: strings.Repeat("0", 64)}); err == nil {
		t.Fatal("stale proof accepted")
	}
	pub := service.CandidatePublish{SHA: v.SHA, Proof: v.ProofSHA}
	v, err = s.PublishAdapter(ctx, id, pub)
	check(err)
	if v.State != "published" || v.Profile == "" {
		t.Fatal("unpublished")
	}
	repeated, err := s.PublishAdapter(ctx, id, pub)
	check(err)
	if v.Profile != repeated.Profile {
		t.Fatal("non-idempotent publication")
	}
	check(s.RefreshReadiness(ctx, adapterReady{}))
	pre, err := s.Preflight(ctx, service.PreflightInput{DatasetVersionID: s.AdapterDataset, ProfileIDs: []string{v.Profile}, CaseIDs: []string{s.AdapterCase}})
	check(err)
	if !pre.Ready {
		t.Fatalf("published profile preflight %+v", pre.Errors)
	}
	different := entry
	different.Preparation = verified
	different.Name = "adapter-second-model"
	different.Config.Model = "fixture-alt"
	check(pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		_, err := store.New(tx).ImportCatalog(ctx, domain.CatalogRegistration{SchemaVersion: "2.0", Profiles: []domain.ProfileRegistration{different}})
		return err
	}))
	var routeID string
	check(s.Pool.QueryRow(ctx, `SELECT id FROM agent_profiles WHERE name=$1`, different.Name).Scan(&routeID))
	check(s.RefreshReadiness(ctx, adapterReady{}))
	live := service.CandidateSmokeInput{CandidatePublish: pub, Route: routeID}
	if _, err = s.StartAdapterSmoke(ctx, id, "no-consent", live); err == nil {
		t.Fatal("live smoke accepted without consent")
	}
	live.Confirm = true
	smoke, err := s.StartAdapterSmoke(ctx, id, "live-once", live)
	check(err)
	again, err := s.StartAdapterSmoke(ctx, id, "live-once", live)
	check(err)
	if smoke.Body.ID != again.Body.ID {
		t.Fatal("duplicated consent")
	}
	check(s.ReconcileAdapterCandidates(ctx))
	sv, err := s.AdapterCandidate(ctx, smoke.Body.ID)
	check(err)
	if sv.VerificationKind != "live_smoke" || sv.GenerationID != id || sv.Parent != id || sv.Attempt == "" || sv.Attempt == v.Attempt || len(sv.Changes) != 0 {
		t.Fatalf("unbound live revision %+v", sv)
	}
	if _, err = s.PublishAdapter(ctx, sv.ID, pub); err == nil {
		t.Fatal("scripted proof crossed to real route")
	}
	liveAttempt, err := st.Attempt(ctx, sv.Attempt)
	check(err)
	lx, _, err := st.ExecutionV2(ctx, liveAttempt)
	check(err)
	check(st.MarkRunning(ctx, lx.Attempt.ID))
	check(s.GuardExecutionV2(ctx, lx, runner.ControlLaunch, observe("prepared")))
	liveToken, err := s.OperationCredential(lx)
	check(err)
	session, err := st.UsageSession(ctx, "mvp", liveToken)
	check(err)
	if session.Scripted || liveToken == token {
		t.Fatal("live and scripted route share credentials or endpoint")
	}
	// Exercise the opt-in provider path against a local HTTP fixture only.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"live-fixture","model":"fixture-alt","choices":[{"message":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":0}}}`))
	}))
	defer up.Close()
	proxy.Upstream = up.URL
	proxy.Transport = http.DefaultTransport
	meterCall(liveToken, "fixture-alt")
	finishTrial(lx)
	check(s.ReconcileAdapterCandidates(ctx))
	sv, err = s.AdapterCandidate(ctx, sv.ID)
	check(err)
	if sv.Proof == nil || sv.Proof.Kind != "live_smoke" || sv.Proof.Model != "fixture-alt" || sv.ConfigSHA == v.ConfigSHA || sv.ProofSHA == v.ProofSHA {
		t.Fatalf("live proof %+v %s", sv.Proof, sv.Reason)
	}
	sv, err = s.PublishAdapter(ctx, sv.ID, service.CandidatePublish{SHA: sv.SHA, Proof: sv.ProofSHA})
	check(err)
	if sv.Profile == v.Profile || sv.State != "published" {
		t.Fatal("live revision replaced earlier config")
	}
	check(s.RefreshReadiness(ctx, adapterReady{}))
	experiment, err := s.CreateExperiment(ctx, "new-cli-ordinary-run", service.ExperimentInput{PreflightInput: service.PreflightInput{
		DatasetVersionID: s.AdapterDataset, ProfileIDs: []string{sv.Profile}, CaseIDs: []string{s.AdapterCase},
	}})
	check(err)
	page, err := s.ExperimentSamples(ctx, experiment.Body.ExperimentID, service.PageInput{})
	check(err)
	if len(page.Items) != 1 || len(page.Items[0].Attempts) != 1 || page.Items[0].Attempts[0].Purpose != "normal" {
		t.Fatal("missing normal experiment attempt")
	}
	ordinary, err := st.Attempt(ctx, page.Items[0].Attempts[0].ID)
	check(err)
	normal, _, err := st.ExecutionV2(ctx, ordinary)
	check(err)
	if normal.Run.Snapshot.ConfigSHA256 != sv.ConfigSHA || normal.Run.Snapshot.ProfileID != sv.Profile {
		t.Fatal("ordinary experiment drifted from the published profile")
	}
	check(st.MarkRunning(ctx, ordinary.ID))
	check(s.GuardExecutionV2(ctx, normal, runner.ControlLaunch, observe("prepared")))
	normalToken, err := s.OperationCredential(normal)
	check(err)
	meterCall(normalToken, "fixture-alt")
	finishTrial(normal)
	ordinary, err = st.Attempt(ctx, ordinary.ID)
	check(err)
	if ordinary.State != domain.Succeeded {
		t.Fatal(ordinary.State)
	}

	in.ParentCandidate = v.ID
	file := filepath.Join(src, "cli.py")
	body, err := os.ReadFile(file)
	check(err)
	check(os.WriteFile(file, []byte(strings.ReplaceAll(string(body), "--yes", "--batch")), 0600))
	revision, err := s.CreateAnalysis(ctx, "changed-upstream-option", in)
	check(err)
	other := &analysisDocker{started: make(chan struct{})}
	s.AssistantCLI = other
	stop, done = startAnalysis(t, ctx, s, other, revision.Body.ID)
	stop()
	<-done
	root := filepath.Join(s.DataRoot, "mvp", "assistant", revision.Body.ID)
	previous, err := os.ReadFile(filepath.Join(root, "input", "config.json"))
	check(err)
	var cfg struct {
		Parent struct {
			Proof string `json:"proof_sha256"`
		} `json:"parent_evidence"`
		Files map[string]string `json:"parent_files"`
	}
	check(json.Unmarshal(previous, &cfg))
	if cfg.Parent.Proof != v.ProofSHA || !strings.Contains(cfg.Files["adapter.json"], "--yes") {
		t.Fatal("revision did not receive the prior evidence and manifest")
	}
	folder := filepath.Join(root, "output", "candidate")
	check(os.Mkdir(folder, 0700))
	check(os.WriteFile(filepath.Join(folder, "adapter.json"), []byte(strings.ReplaceAll(string(raw), "--yes", "--batch")), 0600))
	other.state = "exited"
	check(s.ExecuteAnalysis(ctx, revision.Body.ID))
	check(s.ReconcileAdapterCandidates(ctx))
	updated, err := s.AdapterCandidate(ctx, revision.Body.ID)
	check(err)
	if updated.SourceSHA == v.SourceSHA || updated.SHA == v.SHA || updated.Parent != v.ID || len(updated.Changes) != 2 {
		t.Fatal("upstream update lost its revision or diff")
	}
	ra, err := st.Attempt(ctx, updated.Attempt)
	check(err)
	rx, _, err := st.ExecutionV2(ctx, ra)
	check(err)
	check(st.MarkRunning(ctx, ra.ID))
	check(s.GuardExecutionV2(ctx, rx, runner.ControlLaunch, observe("prepared")))
	revisedToken, err := s.OperationCredential(rx)
	check(err)
	meterCall(revisedToken, "fixture")
	finishTrial(rx)
	check(s.ReconcileAdapterCandidates(ctx))
	updated, err = s.AdapterCandidate(ctx, updated.ID)
	check(err)
	updated, err = s.PublishAdapter(ctx, updated.ID, service.CandidatePublish{SHA: updated.SHA, Proof: updated.ProofSHA})
	check(err)
	preserved, _, err := st.ExecutionV2(ctx, ordinary)
	check(err)
	if updated.Profile == v.Profile || preserved.Run.Snapshot.ConfigSHA256 != normal.Run.Snapshot.ConfigSHA256 || preserved.Run.Snapshot.Config.CandidateCLI.SHA != v.SHA {
		t.Fatal("old experiment changed when the revised adapter was registered")
	}
}
