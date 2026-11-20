//go:build integration

package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"github.com/google/uuid"
)

func TestRequestLedgerRoutesAndRecovery(t *testing.T) {
	p, ctx := testutil.Database(t)
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, profile := v2Catalog(t, p, ctx)
	st := store.New(p)
	tariff := domain.Tariff{Revision: "p1", Currency: "CNY", Input: "1", Cached: "0.02", Output: "4", FX: "5", FXRevision: "fx", Window: "all"}
	enroll := func(kind string) (domain.Owner, string) {
		_, a := v2TaskAttempt(t, p, ctx, d, profile)
		g := newGrade(t, p, ctx, a.ID, newEvaluator(t, p, ctx), "initial", nil)
		session(t, p, ctx, a.ID, g)
		mustSQL(t, p, ctx, `UPDATE execution_sessions SET launch_requested_at=now()-interval '1 hour',deadline=now()+interval '1 hour' WHERE owner_id=$1`, a.ID)
		owner := domain.Owner{Kind: "attempt", ID: a.ID}
		token := store.UsageToken("fixture-key", "mvp", owner, "fixture")
		c := domain.ProfileConfigV2{AgentKind: kind, Provider: "mock", CredentialRef: "MOCK_API_KEY", Model: "model", ModelParameters: domain.ModelParameters{ReasoningEffort: "high"}, Metering: &domain.Metering{URL: "https://meter", Tariff: tariff, IncludeUsage: true}}
		if err := st.EnrollUsage(ctx, owner, c, token); err != nil {
			t.Fatal(err)
		}
		return owner, token
	}
	codex, ct := enroll("codex")
	patch, pt := enroll("patchloop")
	var mu sync.Mutex
	received := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received++
		i := received
		mu.Unlock()
		var m map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&m) != nil || string(m["model"]) != `"model"` || string(m["max_tokens"]) != "17" || string(m["reasoning_effort"]) != `"high"` || len(m["tools"]) == 0 || r.Header.Get("Authorization") != "Bearer upstream-key" {
			t.Error("changed upstream parameters or credential")
		}
		var n int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM usage_requests WHERE client_request_id=$1`, r.Header.Get("X-Client-Request-Id")).Scan(&n); err != nil || n == 0 {
			t.Error("provider received a request without committed intent", err)
		}
		w.Header().Set("X-Request-Id", fmt.Sprintf("http-%d", i))
		if i == 1 {
			w.WriteHeader(429)
			return
		}
		isChat := r.URL.Path == "/chat/completions"
		var body string
		if isChat {
			body = fmt.Sprintf(`{"id":"response-%d","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":100,"prompt_cache_hit_tokens":60,"prompt_cache_miss_tokens":40,"completion_tokens":5}}`, i)
		} else {
			body = fmt.Sprintf(`{"id":"response-%d","output":[{}],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":60},"output_tokens":5}}`, i)
		}
		if string(m["stream"]) == "true" {
			w.Header().Set("Content-Type", "text/event-stream")
			if isChat && !strings.Contains(string(m["stream_options"]), "true") {
				t.Error("chat stream usage not enabled")
			}
			if !isChat {
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
				body = `{"type":"response.completed","response":` + body + `}`
			}
			fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", body, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer up.Close()
	write := func(ctx context.Context, id string, e store.UsageEvidence) error {
		return store.RecordUsage(ctx, p, id, e)
	}
	proxy := &meter.Proxy{Ledger: st, Record: write, Transport: http.DefaultTransport, Deployment: "mvp", Provider: "mock", Account: "MOCK_API_KEY", Key: "upstream-key", Upstream: up.URL}
	call := func(token, path, client string, stream bool) int {
		body := fmt.Sprintf(`{"model":"model","tools":[{}],"stream":%t,"reasoning_effort":"high","max_tokens":17}`, stream)
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Client-Request-Id", client)
		if token == pt {
			r.Header.Set("X-ACP-Logical-Id", "patchloop-logical")
			r.Header.Set("X-ACP-Retry-Ordinal", "1")
		}
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		return w.Code
	}
	if call(ct, "/responses", "retry", true) != 429 || call(ct, "/responses", "retry", true) != 200 || call(ct, "/responses/compact", "compact", false) != 200 || call(pt, "/v1/chat/completions", "stream", true) != 200 || call(pt, "/chat/completions", "plain", false) != 200 {
		t.Fatal("wire response mismatch")
	}
	if call(pt, "/responses", "denied", false) != 403 || received != 5 {
		t.Fatal("scope leak")
	}
	s, err := st.UsageSession(ctx, "mvp", ct)
	if err != nil {
		t.Fatal(err)
	}
	lost, _, err := st.BeginRequest(ctx, s, "/responses", store.RequestMeta{Client: "crashed-before-send"})
	if err != nil {
		t.Fatal(err)
	}
	page := func(id string, cut time.Time) store.UsagePage {
		v, err := st.UsagePage(ctx, id, cut, 0, 30)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cut := time.Now().UTC()
	v := page(codex.ID, cut)
	if v.Estimated != 2 || v.Pending != 2 || v.Cost.KnownUSD != "0.00002448" || v.OwnerClosed || len(v.Items) != 4 || v.Items[1].Evidence.FirstOutput == nil {
		t.Fatalf("unexpected live ledger %+v", v)
	}
	pv := page(patch.ID, cut)
	if pv.Estimated != 2 || len(pv.Items) != 2 || pv.Cost.KnownUSD != v.Cost.KnownUSD || pv.Items[0].Logical != "patchloop-logical" || pv.Items[0].Retry == nil || *pv.Items[0].Retry != 1 {
		t.Fatal(pv)
	}
	// Simulate the old stopped owner and advance its due work to avoid sleeping through grace.
	mustSQL(t, p, ctx, `UPDATE execution_sessions SET resources_stopped_at=now()-interval '3 minutes' WHERE owner_id=$1`, codex.ID)
	mustSQL(t, p, ctx, `UPDATE usage_due SET next_check=now()-interval '1 second'`)
	backend := &service.Service{Pool: p, DeploymentID: "mvp"}
	client, err := queue.NewWorkerClient(p, backend, 2, "mvp")
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Stop(context.Background())
	deadline := time.Now().Add(20 * time.Second)
	for page(codex.ID, time.Now()).Unknown != 2 {
		if time.Now().After(deadline) {
			t.Fatal("River did not recover stale intents")
		}
		time.Sleep(100 * time.Millisecond)
	}
	invoice := store.UsageEvidence{Source: "invoice", Transport: "confirmed", Response: "late-confirmation", BilledAmount: "0.5", Currency: "CNY"}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := write(ctx, lost, invoice); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	now := page(codex.ID, time.Now())
	if now.Billed != 1 || now.Unknown != 1 || now.Cost.KnownUSD != "0.10002448" || page(codex.ID, cut).Cost.KnownUSD != v.Cost.KnownUSD {
		t.Fatal(now)
	}
	if call(ct, "/responses", "stopped", false) != 401 || received != 5 {
		t.Fatal("closed credential remained active")
	}
	zero, _ := enroll("codex")
	mustSQL(t, p, ctx, `UPDATE execution_sessions SET resources_stopped_at=now() WHERE owner_id=$1`, zero.ID)
	z := page(zero.ID, time.Now())
	if z.Cost.Coverage != "complete" || *z.Total != 0 || z.Cost.KnownUSD != "0" {
		t.Fatal(z)
	}
	// A downstream receipt collision cannot contribute two subtotals.
	if err := write(ctx, pv.Items[0].ID, invoice); err != nil {
		t.Fatal(err)
	}
	if page(codex.ID, time.Now()).Billed != 0 || page(patch.ID, time.Now()).Unknown != 1 {
		t.Fatal("ambiguous invoice counted")
	}
	_, legacy := v2TaskAttempt(t, p, ctx, d, profile)
	subtotal := "0.12"
	h := store.HistoricalUsage{AttemptID: legacy.ID, Amount: &subtotal, Observed: 1, PriceRevision: "p1", Physical: []store.HistoricalLine{{ID: "native-one"}}}
	if _, err := st.ImportHistory(ctx, h); err != nil {
		t.Fatal(err)
	}
	h.Amount = nil
	h.PriceRevision = ""
	h.Gaps = []string{"raw_trace/unverified"}
	if _, err := st.ImportHistory(ctx, h); err != nil {
		t.Fatal(err)
	}
	history := page(legacy.ID, time.Now())
	if history.Total != nil || history.Cost.KnownUSD != subtotal || history.History.PriceRevision != "p1" || len(history.HistoricalItems) != 1 {
		t.Fatal("weaker reimport hid historical evidence", history)
	}
}

func TestLateInvoiceKeepsSealedExports(t *testing.T) {
	p, ctx := testutil.Database(t)
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, base := v2Catalog(t, p, ctx)
	st := store.New(p)
	c := base.Config
	c.AgentKind, c.Provider, c.Model, c.CredentialRef, c.PermissionMode = "codex", "fixture", "model", "MOCK_API_KEY", "codex_exec"
	c.Versions.Agent, c.Versions.Adapter, c.ModelParameters.ReasoningEffort = "0.169.0", "acp-codex-swe-rebench-0.169.0-1", "high"
	c.Metering = &domain.Metering{URL: "https://meter", Tariff: domain.Tariff{Revision: "p", Currency: "USD", Input: "1", Output: "1", Cached: "0", FX: "1", FXRevision: "fx", Window: "all"}}
	profile, err := st.SeedProfileV2(ctx, domain.ProfileV2{Name: "ledger-fixture", Revision: "1", SourceKind: "real", Enabled: true, Config: c})
	if err != nil {
		t.Fatal(err)
	}
	task, a := v2TaskAttempt(t, p, ctx, d, profile)
	exp := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO experiments(id,dataset_version_id,profile_ids,evaluation_protocol,source_kind,plan) VALUES($1,$2,$3,'{}','real','{"repeat_count":1}')`, exp, d.ID, []string{profile.ID})
	if err = st.InsertSample(ctx, exp, task, 1); err != nil {
		t.Fatal(err)
	}
	if err = st.SealExperiment(ctx, exp); err != nil {
		t.Fatal(err)
	}
	g := newGrade(t, p, ctx, a.ID, newEvaluator(t, p, ctx), "initial", nil)
	session(t, p, ctx, a.ID, g)
	mustSQL(t, p, ctx, `UPDATE execution_sessions SET launch_requested_at=now(),deadline=now()+interval '1 hour' WHERE owner_id=$1`, a.ID)
	o := domain.Owner{Kind: "attempt", ID: a.ID}
	token := store.UsageToken("fixture", "mvp", o, "report-test")
	if err = st.EnrollUsage(ctx, o, c, token); err != nil {
		t.Fatal(err)
	}
	active, err := st.UsageSession(ctx, "mvp", token)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := st.BeginRequest(ctx, active, "/responses", store.RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	backend := &service.Service{Pool: p, DeploymentID: "mvp"}
	seal := func(key, usd string) string {
		t.Helper()
		res, err := backend.CreateAssessment(ctx, key, service.AssessmentInput{ExperimentID: exp, Partial: true})
		if err != nil {
			t.Fatal(err)
		}
		r, err := backend.Assessment(ctx, res.Body.ID)
		if err != nil || !r.Manifest.RequestLedger || r.Summaries[profile.ID].SelectedCost.KnownUSD != usd {
			t.Fatal("sealed cost", err, r.Summaries)
		}
		return res.Body.ID
	}
	export := func(id, format string) []byte {
		t.Helper()
		v, err := backend.AssessmentExport(ctx, id, format)
		if err != nil {
			t.Fatal(err)
		}
		return v.Data
	}
	first := seal("before-invoice", "0")
	md, raw := export(first, "markdown"), export(first, "json")
	if err = store.RecordUsage(ctx, p, id, store.UsageEvidence{Source: "invoice", Transport: "confirmed", Response: "receipt-1", BilledAmount: "0.25", Currency: "USD"}); err != nil {
		t.Fatal(err)
	}
	second := seal("after-invoice", "0.25")
	if !bytes.Equal(md, export(first, "markdown")) || !bytes.Equal(raw, export(first, "json")) || bytes.Equal(raw, export(second, "json")) {
		t.Fatal("sealed report bytes drifted")
	}
}
