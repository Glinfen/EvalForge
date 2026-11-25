//go:build integration

package service_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
)

type analysisDocker struct {
	mu           sync.Mutex
	started      chan struct{}
	labels       map[string]string
	state, token string
	starts, exit int
	failRemove   bool
}

func (d *analysisDocker) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch args[0] {
	case "container":
		if d.state == "" {
			return nil, runner.ErrContainerMissing
		}
		return json.Marshal(map[string]any{"ID": strings.Repeat("e", 64), "State": d.state, "Exit": d.exit, "Image": d.labels["acp.image"], "Labels": d.labels})
	case "create":
		joined := " " + strings.Join(args, " ") + " "
		if strings.Contains(joined, " --log-driver local ") && strings.Contains(joined, " --log-opt max-file=1 ") && !strings.Contains(joined, " --log-opt compress=false ") {
			return nil, fmt.Errorf("local log compression requires more than one rotated file")
		}
		for _, s := range []string{" --network none ", " --read-only ", " --user 10001:10001 ", " --cap-drop ALL ", ",dst=/input,readonly", ",dst=/meter,readonly", " --pull never "} {
			if !strings.Contains(joined, s) {
				return nil, fmt.Errorf("missing container isolation %q", s)
			}
		}
		if len(env) != 1 || !strings.HasPrefix(env[0], "ACP_OPERATION_TOKEN=") {
			return nil, fmt.Errorf("invalid scoped credential")
		}
		d.token = strings.TrimPrefix(env[0], "ACP_OPERATION_TOKEN=")
		d.labels = map[string]string{}
		for k, v := range args {
			if v == "--label" {
				name, value, _ := strings.Cut(args[k+1], "=")
				d.labels[name] = value
			}
		}
		d.state = "created"
	case "start":
		d.starts++
		d.state = "running"
		if d.starts == 1 {
			close(d.started)
		}
	case "rm":
		if d.failRemove {
			return nil, fmt.Errorf("injected cleanup failure")
		}
		d.state = ""
	default:
		return nil, fmt.Errorf("unexpected container operation")
	}
	return nil, nil
}

func analysisFixture(t *testing.T) (*executionEnvV2, *service.Service, *analysisDocker, service.AnalysisInput) {
	t.Helper()
	e, result := gradeFixture(t, "succeeded", false)
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	finishAssessmentRule(t, e, "0.10")
	sealed := assessmentReport(t, e, "seal", assessmentInput(t, e))
	c := e.catalog.Profiles[0].Config
	c.AgentKind, c.Provider, c.Model, c.CredentialRef, c.PermissionMode = "patchloop", "mock", "fixture", "MOCK_API_KEY", "autonomous"
	c.ModelParameters.ReasoningEffort = "none"
	c.Metering = &domain.Metering{URL: "https://meter", Tariff: domain.Tariff{Revision: "p", Currency: "USD", Input: "1", Output: "1", Cached: "0", FX: "1", FXRevision: "fx", Window: "all"}, IncludeUsage: true}
	profile, err := store.New(e.s.Pool).SeedProfileV2(e.ctx, domain.ProfileV2{Name: "analysis-fixture", Revision: "1", Enabled: true, SourceKind: "real", Config: c})
	if err != nil {
		t.Fatal(err)
	}
	s := service.New(config.Config{APIToken: "synthetic-analysis", DataRoot: e.s.DataRoot, MeterURL: c.Metering.URL, MeterProvider: c.Provider, MeterAccount: c.CredentialRef, AssistantImage: "sha256:" + strings.Repeat("f", 64), AssistantProfileID: profile.ID}, e.s.Pool)
	d := &analysisDocker{started: make(chan struct{})}
	s.Queue = e.s.Queue
	s.AssistantCLI = d
	return e, s, d, service.AnalysisInput{Mode: "analysis", AssessmentID: sealed.ID}
}

func startAnalysis(t *testing.T, ctx context.Context, s *service.Service, d *analysisDocker, id string) (context.CancelFunc, chan error) {
	t.Helper()
	work, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.ExecuteAnalysis(work, id) }()
	select {
	case <-d.started:
	case err := <-done:
		t.Fatalf("analysis stopped before launch: %v", err)
	case <-time.After(15 * time.Second):
		stop()
		t.Fatal("analysis did not start")
	}
	return stop, done
}

func TestAssessmentAnalysisMeterRecovery(t *testing.T) {
	e, s, d, in := analysisFixture(t)
	accepted, err := s.CreateAnalysis(e.ctx, "analysis", in)
	if err != nil {
		t.Fatal(err)
	}
	id := accepted.Body.ID
	replay, err := s.CreateAnalysis(e.ctx, "analysis", in)
	if err != nil || replay.Body.ID != id {
		t.Fatal("idempotent create", err)
	}
	in.Question = "another question"
	if _, err = s.CreateAnalysis(e.ctx, "analysis", in); err == nil {
		t.Fatal("conflicting request accepted")
	}
	in.Samples = []string{uuid.NewString()}
	if _, err = s.CreateAnalysis(e.ctx, "scope", in); err == nil {
		t.Fatal("foreign sample accepted")
	}
	before, err := s.AssessmentExport(e.ctx, in.AssessmentID, "json")
	if err != nil {
		t.Fatal(err)
	}
	stop, done := startAnalysis(t, e.ctx, s, d, id)
	stop()
	if err = <-done; err != context.Canceled {
		t.Fatal("delivery interruption", err)
	}
	var sends atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := sends.Add(1)
		var started time.Time
		if err := s.Pool.QueryRow(e.ctx, `SELECT started_at FROM usage_requests WHERE owner_kind='assistant' AND owner_id=$1 AND client_request_id=$2`, id, r.Header.Get("X-Client-Request-Id")).Scan(&started); err != nil {
			t.Error("request forwarded before ledger commit", err)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"response-%d","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":20,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":8}}`, n)
	}))
	defer up.Close()
	proxy := &meter.Proxy{Ledger: store.New(s.Pool), Record: func(ctx context.Context, id string, ev store.UsageEvidence) error {
		return store.RecordUsage(ctx, s.Pool, id, ev)
	}, Transport: http.DefaultTransport, Deployment: "mvp", Provider: "mock", Account: "MOCK_API_KEY", Key: "synthetic", Upstream: up.URL}
	request := func(i int) int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"fixture","reasoning_effort":"none","messages":[{"role":"user","content":"fixture"}]}`))
		r.Header.Set("Authorization", "Bearer "+d.token)
		r.Header.Set("X-Client-Request-Id", fmt.Sprintf("analysis-%d", i))
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		return w.Code
	}
	var wg sync.WaitGroup
	var acceptedRequests atomic.Int64
	for i := range 30 {
		wg.Go(func() {
			if request(i) == 200 {
				acceptedRequests.Add(1)
			}
		})
	}
	wg.Wait()
	if sends.Load() != 24 || acceptedRequests.Load() != 24 {
		t.Fatalf("upstream=%d accepted=%d", sends.Load(), acceptedRequests.Load())
	}
	dir := filepath.Join(s.DataRoot, "mvp", "assistant", id)
	var input struct {
		Bundle string `json:"bundle_sha256"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "input", "config.json"))
	if err != nil || json.Unmarshal(b, &input) != nil {
		t.Fatal("missing SDK config", err)
	}
	f, err := os.Open(filepath.Join(dir, "input", "facts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(f)
	var fact analysis.Fact
	for scan.Scan() {
		if err = json.Unmarshal(scan.Bytes(), &fact); err != nil {
			t.Fatal(err)
		}
		if fact.Attempt != "" {
			break
		}
	}
	f.Close()
	draft := analysis.Draft{BundleSHA: input.Bundle, Cases: []analysis.CaseAnalysis{}, Steps: []analysis.Step{{Tool: "submit_report", Status: "ok"}}, Findings: []analysis.Finding{{Status: "observed", Text: "封存样本有评分记录", Next: "核对评分来源", Citations: []string{fact.ID}}}}
	b, _ = json.Marshal(draft)
	if err = os.WriteFile(filepath.Join(dir, "output", "report.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.state = "exited"
	d.mu.Unlock()
	if err = s.ReconcileAnalyses(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = store.New(s.Pool).UsageSession(e.ctx, "mvp", d.token); err == nil {
		t.Fatal("exited container can still open a model request")
	}
	if err = s.ExecuteAnalysis(e.ctx, id); err != nil {
		t.Fatal(err)
	}
	job, err := s.Analysis(e.ctx, id)
	if err != nil || job.State != "succeeded" || job.Report == nil || job.Report.Evidence[fact.ID].ID != fact.ID || job.Requests != 24 || d.starts != 1 {
		t.Fatal("publication after takeover", job.State, job.Reason, err)
	}
	usage, err := s.AnalysisUsage(e.ctx, id, time.Time{}, 0, 30)
	if err != nil || usage.Estimated != 24 || usage.Total == nil || *usage.Total != 24 || !usage.OwnerClosed {
		if len(usage.Items) > 0 {
			t.Log("receipt", usage.Items[0].State, usage.Items[0].Evidence.Reason, usage.Items[0].Evidence.Transport)
		}
		t.Fatalf("independent usage: %+v, %v", usage.UsageSummary, err)
	}
	if request(31) == 200 || sends.Load() != 24 {
		t.Fatal("closed token forwarded")
	}
	invoice := store.UsageEvidence{Source: "invoice", Transport: "confirmed", Response: "late-analysis", BilledAmount: "0.5", Currency: "USD"}
	if err = store.RecordUsage(e.ctx, s.Pool, usage.Items[0].ID, invoice); err != nil {
		t.Fatal(err)
	}
	old, err := s.AnalysisUsage(e.ctx, id, usage.Cutoff, 0, 30)
	if err != nil || old.Billed != 0 {
		t.Fatal("late invoice changed historic page", err)
	}
	latest, err := s.AnalysisUsage(e.ctx, id, time.Time{}, 0, 30)
	if err != nil || latest.Billed != 1 {
		t.Fatal("missing late bill", err)
	}
	after, err := s.AssessmentExport(e.ctx, in.AssessmentID, "json")
	if err != nil || string(after.Data) != string(before.Data) {
		t.Fatal("experiment export changed", err)
	}
	hist, err := s.AnalysisHistory(e.ctx, in.AssessmentID)
	if err != nil || len(hist.Runs) != 1 {
		t.Fatal("unexpected history", hist, err)
	}
	terminal, err := s.CancelAnalysis(e.ctx, id)
	if err != nil || terminal.State != "succeeded" {
		t.Fatal("terminal cancel", err)
	}
}

func TestAssessmentAnalysisCancelAndCleanup(t *testing.T) {
	e, s, d, in := analysisFixture(t)
	queued, err := s.CreateAnalysis(e.ctx, "queued", in)
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.CancelAnalysis(e.ctx, queued.Body.ID)
	if err != nil || job.State != "cancelled" {
		t.Fatal("queued cancel", err)
	}
	in.Parent = job.ID
	next, err := s.CreateAnalysis(e.ctx, "retry", in)
	if err != nil {
		t.Fatal(err)
	}
	stop, done := startAnalysis(t, e.ctx, s, d, next.Body.ID)
	stop()
	<-done
	st := store.New(s.Pool)
	if _, err = st.UsageSession(e.ctx, "mvp", d.token); err != nil {
		t.Fatal(err)
	}
	job, err = s.CancelAnalysis(e.ctx, next.Body.ID)
	if err != nil || job.State != "cancelling" {
		t.Fatal("cancel running", err)
	}
	if _, err = st.UsageSession(e.ctx, "mvp", d.token); err == nil {
		t.Fatal("cancelled token remained active")
	}
	d.failRemove = true
	if err = s.ReconcileAnalyses(e.ctx); err != nil {
		t.Fatal(err)
	}
	job, err = s.Analysis(e.ctx, next.Body.ID)
	if err != nil || job.State != "cleanup_required" {
		t.Fatal("unconfirmed resource", err)
	}
	d.failRemove = false
	if err = s.ExecuteAnalysis(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	job, err = s.Analysis(e.ctx, job.ID)
	if err != nil || job.State != "cancelled" || d.state != "" {
		t.Fatal("cleanup confirmation", err)
	}
}
