// Package meter forwards only the two reviewed provider protocols.
package meter

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
)

type Ledger interface {
	UsageSession(context.Context, string, string) (store.UsageSession, error)
	BeginRequest(context.Context, store.UsageSession, string, store.RequestMeta) (string, time.Time, error)
}
type Proxy struct {
	CertificateChain                             []string
	Ledger                                       Ledger
	Record                                       func(context.Context, string, store.UsageEvidence) error
	Transport                                    http.RoundTripper
	Deployment, Provider, Account, Upstream, Key string
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/ready" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"provider": p.Provider, "account": p.Account, "deployment": p.Deployment, "certificate_chain": p.CertificateChain})
		return
	}
	fail := func(status int, code string) { http.Error(w, code, status) }
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	wire := "responses"
	switch path {
	case "/chat/completions":
		wire = "chat"
	case "/responses", "/responses/compact":
	default:
		fail(404, "unsupported_meter_route")
		return
	}
	if r.Method != "POST" || r.URL.RawQuery != "" {
		fail(400, "unsupported_meter_request")
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(bearer) != 64 {
		fail(401, "invalid_operation_credential")
		return
	}
	s, err := p.Ledger.UsageSession(r.Context(), p.Deployment, bearer)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(401, "expired_operation_credential")
		return
	}
	if err != nil {
		fail(503, "meter_unavailable")
		return
	}
	if s.Provider != p.Provider || s.Account != p.Account || s.Wire != wire {
		fail(403, "operation_route_mismatch")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
	if err != nil {
		fail(413, "request_too_large")
		return
	}
	encoding := r.Header.Get("Content-Encoding")
	decoded := body
	if encoding == "gzip" {
		z, e := gzip.NewReader(bytes.NewReader(body))
		if e != nil {
			fail(400, "invalid_gzip")
			return
		}
		decoded, e = io.ReadAll(io.LimitReader(z, (64<<20)+1))
		z.Close()
		if e != nil || len(decoded) > 64<<20 {
			fail(413, "invalid_compressed_request")
			return
		}
	} else if encoding != "" && encoding != "identity" {
		fail(415, "unsupported_content_encoding")
		return
	}
	m := object(decoded)
	effort := value(m["reasoning_effort"])
	if effort == "" {
		effort = value(object(m["reasoning"])["effort"])
	}
	// The compact endpoint does not require reasoning options; normal model
	// traffic must match the frozen effort explicitly.
	if m == nil || value(m["model"]) != s.Model || (effort != s.Effort && (path != "/responses/compact" || effort != "")) {
		fail(422, "operation_model_mismatch")
		return
	}
	stream := string(m["stream"]) == "true"
	if stream && wire == "chat" && s.Route.IncludeUsage {
		opts := object(m["stream_options"])
		if opts == nil {
			opts = map[string]json.RawMessage{}
		}
		opts["include_usage"] = json.RawMessage("true")
		m["stream_options"], _ = json.Marshal(opts)
		body, _ = json.Marshal(m)
		encoding = ""
	}
	ctx, cancel := context.WithDeadline(r.Context(), s.Deadline)
	defer cancel()
	var req *http.Request
	if !s.Scripted {
		req, err = http.NewRequestWithContext(ctx, "POST", strings.TrimRight(p.Upstream, "/")+path, io.NopCloser(bytes.NewReader(body)))
		if err != nil {
			fail(503, "meter_route_unavailable")
			return
		}
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", "application/json")
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		req.Header.Set("Authorization", "Bearer "+p.Key)
		req.Header.Set("Accept-Encoding", "identity")
		for _, k := range []string{"Accept", "OpenAI-Beta"} {
			if v := r.Header.Get(k); v != "" {
				req.Header.Set(k, v)
			}
		}
	}
	client := opaque(r.Header.Get("X-Client-Request-Id"))
	meta := store.RequestMeta{Client: client, Logical: opaque(r.Header.Get("X-ACP-Logical-Id"))}
	if ordinal, e := strconv.ParseUint(r.Header.Get("X-ACP-Retry-Ordinal"), 10, 31); e == nil && meta.Logical != "" {
		n := int(ordinal)
		meta.Retry = &n
	}
	intentStarted := time.Now()
	id, databaseStart, err := p.Ledger.BeginRequest(ctx, s, path, meta)
	if err != nil {
		if s.Owner.Kind == "assistant" && errors.Is(err, pgx.ErrNoRows) {
			fail(429, "assistant_request_limit_or_closed")
			return
		}
		fail(503, "meter_intent_unavailable")
		return
	}
	if s.Scripted {
		p.serveScripted(w, s, id, wire, stream)
		return
	}
	if client == "" {
		client = id
	}
	req.Header.Set("X-Client-Request-Id", client)
	o := observer{sent: time.Now(), e: store.UsageEvidence{Source: "native", Transport: "unknown", Reason: "send_outcome_unknown"}}
	record := func() error {
		now := time.Now()
		finish := now.UTC()
		duration := now.Sub(o.sent).Milliseconds()
		o.e.RequestMS = &duration
		o.e.Finished = &finish
		// The DB inserted the intent sometime after intentStarted. Its timestamp
		// plus this monotonic interval bounds the end of the charge window on
		// the same clock, including the commit round trip. Keep the observed
		// finish and upstream latency separately.
		windowEnd := databaseStart.Add(now.Sub(intentStarted)).UTC()
		o.e.TariffWindowEnd = &windowEnd
		write, stop := context.WithTimeout(context.Background(), 8*time.Second)
		defer stop()
		return p.Record(write, id, o.e)
	}
	// A non-rewindable nonempty POST body and RoundTrip prevent implicit retries/redirects.
	res, err := p.Transport.RoundTrip(req)
	if err != nil {
		_ = record()
		fail(502, "meter_upstream_unavailable")
		return
	}
	defer res.Body.Close()
	o.e.HTTP = res.StatusCode
	o.e.ProviderRequest = opaque(res.Header.Get("X-Request-Id"))
	for _, k := range []string{"Content-Type", "X-Request-Id", "Retry-After", "Cache-Control"} {
		if v := res.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("X-ACP-Request-Id", id)
	success := res.StatusCode >= 200 && res.StatusCode < 300
	finish := func(readErr error) {
		if !success || readErr != nil && !o.terminal {
			o.e.Outcome = "error"
		} else if o.terminal && o.e.Outcome == "" {
			o.e.Outcome = "success"
		}
		switch {
		case o.conflict:
			o.e.Transport = "unconfirmed"
			o.e.Reason = "conflicting_terminal_usage"
		case o.terminal && o.e.ReportedModel != "" && o.e.ReportedModel != s.Model:
			o.e.Transport = "unconfirmed"
			o.e.Reason = "reported_model_differs_from_tariff"
		case o.terminal && success:
			o.e.Transport = "completed"
			o.e.Reason = "missing_final_usage"
			if o.usage {
				o.e.Reason = ""
			}
		case readErr != nil:
			o.e.Transport = "interrupted"
			o.e.Reason = "stream_interrupted"
		case !success:
			o.e.Transport = "rejected"
			o.e.Reason = "upstream_error_without_invoice"
		default:
			o.e.Transport = "completed"
			o.e.Reason = "missing_final_usage"
		}
	}
	if success && strings.Contains(res.Header.Get("Content-Type"), "text/event-stream") {
		w.WriteHeader(res.StatusCode)
		http.NewResponseController(w).Flush()
		persisted := false
		err = forwardEvents(w, res.Body, func(data []byte) {
			before := o
			o.consume(data, wire, true)
			if o.terminal && (!persisted || before.usage != o.usage || before.conflict != o.conflict ||
				before.e.Outcome != o.e.Outcome || before.e.Response != o.e.Response || before.e.ReportedModel != o.e.ReportedModel) {
				finish(nil)
				persisted = record() == nil
			}
		})
		if !persisted {
			finish(err)
			_ = record()
		}
		return
	}
	// Observe bounded JSON while forwarding oversized responses unchanged.
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if success && len(data) <= limit && err == nil {
		o.consume(data, wire, false)
	}
	if len(data) > limit {
		w.WriteHeader(res.StatusCode)
		_, writeErr := w.Write(data)
		if writeErr == nil {
			_, err = io.Copy(w, res.Body)
		} else {
			err = writeErr
		}
		finish(err)
		_ = record()
		return
	}
	finish(err)
	if record() != nil {
		fail(503, "meter_receipt_pending")
		return
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(data)
}

func forwardEvents(w http.ResponseWriter, r io.Reader, observe func([]byte)) error {
	in := bufio.NewReaderSize(r, 32<<10)
	var event, line []byte
	skip := false
	for {
		part, err := in.ReadSlice('\n')
		if len(part) > 0 {
			if len(line)+len(event)+len(part) > 8<<20 {
				skip = true
			}
			if !skip {
				line = append(line, part...)
			}
			if err != bufio.ErrBufferFull {
				if !skip && bytes.HasPrefix(line, []byte("data:")) {
					event = append(event, bytes.TrimSpace(line[5:])...)
					event = append(event, '\n')
				}
				if bytes.Equal(part, []byte("\n")) || bytes.Equal(part, []byte("\r\n")) {
					if !skip && len(event) > 0 {
						observe(bytes.TrimSpace(event))
					}
					skip = false
					event = event[:0]
				}
				line = line[:0]
			}
			if _, e := w.Write(part); e != nil {
				return e
			}
			if err != bufio.ErrBufferFull {
				_ = http.NewResponseController(w).Flush()
			}
		}
		if err == io.EOF {
			if !skip && len(event) > 0 {
				observe(bytes.TrimSpace(event))
			}
			return nil
		}
		if err != nil && err != bufio.ErrBufferFull {
			return err
		}
	}
}
