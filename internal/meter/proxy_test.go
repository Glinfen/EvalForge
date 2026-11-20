package meter

import (
	"agentcontrolplane/internal/store"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"github.com/google/uuid"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type failingLedger struct{ fail bool }

func (f failingLedger) UsageSession(context.Context, string, string) (store.UsageSession, error) {
	return store.UsageSession{Provider: "p", Account: "a", Model: "m", Wire: "responses", Effort: "high", Deadline: time.Now().Add(time.Minute)}, nil
}
func (f failingLedger) BeginRequest(context.Context, store.UsageSession, string, store.RequestMeta) (string, time.Time, error) {
	if f.fail {
		return "", time.Time{}, errors.New("unwritable DB")
	}
	return uuid.NewString(), time.Now(), nil
}
func TestFailBeforeSendAndIncompleteStream(t *testing.T) {
	var sent int
	var observed store.UsageEvidence
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent++
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		b, _ := io.ReadAll(z)
		z.Close()
		if !strings.Contains(string(b), `"tools":[{"type":"function"}]`) || r.Header.Get("Authorization") != "Bearer upstream" {
			t.Error("compressed wire changed")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
	}))
	defer up.Close()
	p := Proxy{Ledger: failingLedger{true}, Record: func(_ context.Context, _ string, e store.UsageEvidence) error { observed = e; return nil }, Transport: http.DefaultTransport, Provider: "p", Account: "a", Key: "upstream", Upstream: up.URL}
	post := func() int {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		io.WriteString(z, `{"model":"m","reasoning":{"effort":"high"},"tools":[{"type":"function"}],"stream":true}`)
		z.Close()
		r := httptest.NewRequest("POST", "/responses", &b)
		r.Header.Set("Content-Encoding", "gzip")
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 64))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}
	if post() != 503 || sent != 0 {
		t.Fatal("sent without intent")
	}
	p.Ledger = failingLedger{}
	missingEffort := httptest.NewRequest("POST", "/responses", strings.NewReader(`{"model":"m"}`))
	missingEffort.Header.Set("Authorization", "Bearer "+strings.Repeat("x", 64))
	rejected := httptest.NewRecorder()
	p.ServeHTTP(rejected, missingEffort)
	if rejected.Code != 422 || sent != 0 {
		t.Fatal("missing effort crossed the registered route")
	}
	if post() != 200 || sent != 1 || observed.FirstOutput == nil || observed.Reason != "missing_final_usage" || observed.Counters.Input != nil {
		t.Fatalf("invented usage or lost boundary: %+v", observed)
	}
}
func TestSpoolSurvivesLostDatabase(t *testing.T) {
	dir := t.TempDir()
	id := uuid.NewString()
	save := Spool(dir, func(context.Context, string, store.UsageEvidence) error { return errors.New("disconnected") })
	if err := save(context.Background(), id, store.UsageEvidence{Source: "native", Response: "response-1"}); err != nil {
		t.Fatal(err)
	}
	written := 0
	write := func(_ context.Context, key string, e store.UsageEvidence) error {
		if key != id || e.Response != "response-1" {
			t.Fatal(e)
		}
		written++
		return nil
	}
	for i := 0; i < 2; i++ {
		if err := Replay(context.Background(), dir, write); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(dir)
	if written != 1 || len(files) != 0 || err != nil {
		t.Fatal("receipt replay failed", written, err)
	}
}

func TestReplayQuarantinesCorruptReceiptAndContinues(t *testing.T) {
	dir := t.TempDir()
	bad := []byte("damaged receipt")
	if err := os.WriteFile(filepath.Join(dir, strings.Repeat("0", 64)+".json"), bad, 0600); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	save := Spool(dir, func(context.Context, string, store.UsageEvidence) error { return errors.New("disconnected") })
	if err := save(t.Context(), id, store.UsageEvidence{Source: "native"}); err != nil {
		t.Fatal(err)
	}
	var written []string
	for i := 0; i < 2; i++ {
		if err := Replay(t.Context(), dir, func(_ context.Context, id string, _ store.UsageEvidence) error {
			written = append(written, id)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.invalid"))
	if err != nil || len(files) != 1 || len(written) != 1 || written[0] != id {
		t.Fatalf("quarantined %v, replayed %v, error %v", files, written, err)
	}
	kept, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(kept, bad) {
		t.Fatal("quarantine lost the corrupt evidence", err)
	}
}

func TestIncompleteResponsesKeepProviderUsage(t *testing.T) {
	for _, tc := range []struct {
		name, kind, status string
		stream             bool
	}{
		{"truncated stream", "response.incomplete", "incomplete", true},
		{"failed stream", "response.failed", "failed", true},
		{"truncated JSON", "", "incomplete", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := `{"id":"response-billed","model":"m","status":"` + tc.status + `","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":20}}`
			if tc.stream {
				resp = "data: " + `{"type":"` + tc.kind + `","response":` + resp + "}" + "\n\n"
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				io.WriteString(w, resp)
			}))
			defer up.Close()
			var observed []store.UsageEvidence
			p := Proxy{Ledger: failingLedger{}, Transport: http.DefaultTransport, Provider: "p", Account: "a", Upstream: up.URL,
				Record: func(_ context.Context, _ string, evidence store.UsageEvidence) error {
					observed = append(observed, evidence)
					return nil
				},
			}
			r := httptest.NewRequest("POST", "/responses", strings.NewReader(`{"model":"m","reasoning":{"effort":"high"}}`))
			r.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 64))
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != resp || len(observed) != 1 {
				t.Fatal(w.Code, w.Body.String(), observed)
			}
			o := observed[0]
			if o.Outcome != "error" || o.Transport != "completed" || o.Reason != "" || o.Response != "response-billed" || o.Counters.Output == nil || *o.Counters.Output != 20 {
				t.Fatalf("provider usage discarded: %+v", o)
			}
		})
	}
}

func TestClientDisconnectLeavesReceivedStreamPending(t *testing.T) {
	seen := make(chan struct{}, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- struct{}{}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	events := make(chan store.UsageEvidence, 1)
	p := Proxy{Ledger: failingLedger{}, Record: func(_ context.Context, _ string, e store.UsageEvidence) error { events <- e; return nil }, Transport: http.DefaultTransport, Provider: "p", Account: "a", Key: "upstream", Upstream: up.URL}
	server := httptest.NewServer(&p)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/responses", strings.NewReader(`{"model":"m","reasoning":{"effort":"high"},"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 64))
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	if _, err := io.ReadFull(response.Body, buf[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	response.Body.Close()
	select {
	case e := <-events:
		if len(seen) != 1 || e.Transport != "interrupted" || e.Counters.Input != nil {
			t.Fatal(e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected stream never left a reconciliation record")
	}
}
