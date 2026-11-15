package observability

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Handler uses the existing process registry; only bounded business labels are
// exported. Metrics never share the public API listener or its SPA fallback.
func Handler(m *Metrics, token string) http.Handler {
	export := promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), []byte(token)) != 1 || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		export.ServeHTTP(w, r)
	})
}

// Empty address disables export without affecting instrumentation or work.
func Start(ctx context.Context, address, token string, m *Metrics) (func(), error) {
	if address == "" {
		return func() {}, nil
	}
	if token == "" || token == "CHANGE_ME" {
		return nil, errors.New("metrics requires a configured API token")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, errors.New("metrics listener unavailable")
	}
	server := &http.Server{Handler: Handler(m, token), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	stop := func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}
	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-done:
		}
	}()
	return stop, nil
}
