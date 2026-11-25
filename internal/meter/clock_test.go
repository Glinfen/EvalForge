package meter

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/store"
)

type separateClockLedger struct {
	failingLedger
	started time.Time
}

func (l separateClockLedger) BeginRequest(context.Context, store.UsageSession, string, store.RequestMeta) (string, time.Time, error) {
	return "physical", l.started, nil
}

type responseTransport func(*http.Request) (*http.Response, error)

func (f responseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMeterPriceWindowUsesDatabaseClock(t *testing.T) {
	db := time.Now().UTC().Add(time.Hour)
	var receipt store.UsageEvidence
	proxy := Proxy{Ledger: separateClockLedger{started: db}, Deployment: "mvp", Provider: "p", Account: "a", Key: "upstream-fixture", Upstream: "http://127.0.0.1",
		Transport: responseTransport(func(*http.Request) (*http.Response, error) {
			body := `{"id":"r","status":"completed","model":"m","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":1}}`
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}), Record: func(_ context.Context, _ string, v store.UsageEvidence) error { receipt = v; return nil }}
	r := httptest.NewRequest("POST", "/responses", strings.NewReader(`{"model":"m","reasoning":{"effort":"high"},"input":"fixture"}`))
	r.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 64))
	out := httptest.NewRecorder()
	proxy.ServeHTTP(out, r)
	if out.Code != http.StatusOK {
		t.Fatalf("proxy returned %d: %s", out.Code, out.Body)
	}
	if receipt.Finished == nil || !receipt.Finished.Before(db) || receipt.RequestMS == nil {
		t.Fatal("missing local completion time or measured request duration")
	}
	if receipt.TariffWindowEnd == nil || receipt.TariffWindowEnd.Before(db) || receipt.TariffWindowEnd.Sub(db) > time.Minute {
		t.Fatal("charge interval was not anchored to the database clock")
	}
}
