package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/tracelog"
)

// Each measured append or HTTP request owns its counters. pgx calls its end
// hooks synchronously. No SQL text, arguments or event payloads leave the hook.
type timingKey struct{}

type dbTiming struct {
	Acquires    int     `json:"acquires"`
	Acquire     float64 `json:"acquire_ms"`
	SQL         float64 `json:"sql_ms"`
	CopyEvents  float64 `json:"copy_events_ms"`
	CopyPayload float64 `json:"copy_payloads_ms"`
	Commit      float64 `json:"commit_ms"`
}

func timingTracer() *tracelog.TraceLog {
	return &tracelog.TraceLog{LogLevel: tracelog.LogLevelDebug, Logger: tracelog.LoggerFunc(recordDBTime)}
}

func recordDBTime(ctx context.Context, _ tracelog.LogLevel, message string, fields map[string]any) {
	timing, ok := ctx.Value(timingKey{}).(*dbTiming)
	if !ok {
		return
	}
	elapsed, ok := fields["time"].(time.Duration)
	if !ok {
		return
	}
	ms := float64(elapsed) / float64(time.Millisecond)
	switch message {
	case "Acquire":
		timing.Acquires++
		timing.Acquire += ms
	case "Query":
		if fields["commandTag"] == "COMMIT" {
			timing.Commit += ms
		} else {
			timing.SQL += ms
		}
	case "CopyFrom":
		table, _ := fields["tableName"].(pgx.Identifier)
		if len(table) == 1 {
			switch table[0] {
			case "trace_events":
				timing.CopyEvents += ms
			case "trace_event_payloads":
				timing.CopyPayload += ms
			}
		}
	}
}

// Only the loopback benchmark API exports timings. The service finishes its
// read transaction before Huma writes the page headers.
func timedPages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/events") {
			next.ServeHTTP(w, r)
			return
		}
		var timing dbTiming
		next.ServeHTTP(&pageWriter{ResponseWriter: w, timing: &timing}, r.WithContext(context.WithValue(r.Context(), timingKey{}, &timing)))
	})
}

type pageWriter struct {
	http.ResponseWriter
	timing *dbTiming
	sent   bool
}

func (w *pageWriter) WriteHeader(code int) {
	if !w.sent {
		if w.timing.Acquires > 0 {
			w.Header().Set("Server-Timing", fmt.Sprintf("acquire;dur=%.6f, sql;dur=%.6f", w.timing.Acquire, w.timing.SQL))
		}
		w.sent = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *pageWriter) Write(data []byte) (int, error) {
	if !w.sent {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}
