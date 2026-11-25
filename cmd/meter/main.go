package main

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() error {
	ctx := context.Background()
	account := os.Getenv("ACP_METER_CREDENTIAL_REF")
	up := os.Getenv("ACP_METER_UPSTREAM")
	u, err := url.Parse(up)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Scheme != "https" && u.Scheme != "http") || account == "" || os.Getenv(account) == "" || os.Getenv("ACP_METER_PROVIDER") == "" || os.Getenv("ACP_DEPLOYMENT_ID") == "" {
		return errors.New("meter provider configuration incomplete")
	}
	if u.Scheme == "http" && u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return errors.New("non-loopback provider requires HTTPS")
	}
	pool, err := platform.OpenPool(ctx, os.Getenv("ACP_DATABASE_URL"))
	if err != nil {
		return errors.New("meter database unavailable")
	}
	defer pool.Close()
	if err = platform.CheckSchema(ctx, pool); err != nil {
		return err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = 64
	proxy := &meter.Proxy{Ledger: store.New(pool), Record: func(ctx context.Context, id string, e store.UsageEvidence) error {
		return store.RecordUsage(ctx, pool, id, e)
	}, Transport: transport, Deployment: os.Getenv("ACP_DEPLOYMENT_ID"), Provider: os.Getenv("ACP_METER_PROVIDER"), Account: account, Upstream: up, Key: os.Getenv(account)}
	dir := os.Getenv("ACP_METER_RECEIPT_ROOT")
	if dir == "" {
		return errors.New("meter receipt storage required")
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	proxy.Record = meter.Spool(dir, proxy.Record)
	cert, err := tls.LoadX509KeyPair("/run/acp-meter-tls/tls.crt", "/run/acp-meter-tls/tls.key")
	if err != nil {
		return errors.New("meter TLS certificate or private key unavailable")
	}
	for _, der := range cert.Certificate {
		proxy.CertificateChain = append(proxy.CertificateChain, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	}
	health := http.NewServeMux()
	health.Handle("GET /ready", proxy)
	internal := &http.Server{Addr: ":8081", Handler: health, ReadHeaderTimeout: 10 * time.Second}
	public := &http.Server{Addr: ":8443", Handler: proxy, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}}
	fail := make(chan error, 3)
	if path := os.Getenv("ACP_ASSISTANT_SOCKET"); path != "" {
		// This dedicated volume contains no TLS keys or upstream credentials.
		if st, e := os.Lstat(path); e == nil {
			if st.Mode()&os.ModeSocket == 0 {
				return errors.New("unexpected assistant socket path")
			}
			if conn, e := net.DialTimeout("unix", path, time.Second); e == nil {
				conn.Close()
				return errors.New("assistant socket already active")
			}
			if e = os.Remove(path); e != nil {
				return e
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		listener, e := net.Listen("unix", path)
		if e != nil {
			return e
		}
		defer listener.Close()
		if e = os.Chmod(path, 0600); e != nil {
			return e
		}
		onlyChat := http.NewServeMux()
		onlyChat.Handle("POST /v1/chat/completions", proxy)
		local := &http.Server{Handler: onlyChat, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
		go func() { fail <- local.Serve(listener) }()
	}
	go func() { fail <- internal.ListenAndServe() }()
	go func() { fail <- public.ListenAndServeTLS("", "") }()
	return <-fail
}
