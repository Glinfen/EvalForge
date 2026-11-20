package domain

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"strings"
	"time"
)

// Rates are native currency per million tokens. FX is native currency per USD.
type Tariff struct {
	Revision   string `json:"revision"`
	Currency   string `json:"currency"`
	Input      string `json:"input"`
	Cached     string `json:"cached"`
	Output     string `json:"output"`
	FX         string `json:"fx"`
	FXRevision string `json:"fx_revision"`
	Window     string `json:"window"`
}

type Metering struct {
	URL          string `json:"url"`
	CAPEM        string `json:"ca_pem,omitempty" contract:"optional"`
	Tariff       Tariff `json:"tariff"`
	IncludeUsage bool   `json:"include_usage"`
}

func (m Metering) Valid() bool {
	u, err := url.Parse(m.URL)
	t := m.Tariff
	if err != nil || !OneOf(u.Scheme, "http", "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !OneOf(u.Path, "", "/", "/v1", "/v1/") {
		return false
	}
	if u.Scheme == "http" && (m.CAPEM != "" || u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback()) {
		return false
	}
	if m.CAPEM != "" {
		cert, err := publicCertificate(m.CAPEM)
		if err != nil || !cert.IsCA {
			return false
		}
	}
	for _, n := range []string{t.Input, t.Cached, t.Output, t.FX} {
		if len(n) > 40 || !DecimalPattern.MatchString(n) {
			return false
		}
	}
	return identifier.MatchString(t.Revision) && identifier.MatchString(t.FXRevision) && len(t.Currency) == 3 && strings.Trim(t.Currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" && strings.Trim(t.FX, "0.") != "" && OneOf(t.Window, "all", "deepseek_cn_offpeak")
}

// Check the certificate served by the deployed route against the profile's trust store.
func (m Metering) Trusts(chain []string) bool {
	u, err := url.Parse(m.URL)
	if err != nil || !m.Valid() {
		return false
	}
	if u.Scheme == "http" {
		return true
	}
	if len(chain) == 0 {
		return false
	}
	opts := x509.VerifyOptions{DNSName: u.Hostname(), Intermediates: x509.NewCertPool()}
	if m.CAPEM != "" {
		opts.Roots = x509.NewCertPool()
		opts.Roots.AppendCertsFromPEM([]byte(m.CAPEM))
	}
	leaf, err := publicCertificate(chain[0])
	if err != nil {
		return false
	}
	for _, raw := range chain[1:] {
		cert, err := publicCertificate(raw)
		if err != nil {
			return false
		}
		opts.Intermediates.AddCert(cert)
	}
	_, err = leaf.Verify(opts)
	return err == nil
}

func publicCertificate(s string) (*x509.Certificate, error) {
	if len(s) > 16384 || !strings.HasPrefix(strings.TrimSpace(s), "-----BEGIN CERTIFICATE-----") || strings.Count(s, "-----BEGIN ") != 1 || strings.Count(s, "-----END ") != 1 {
		return nil, errors.New("invalid public certificate")
	}
	block, rest := pem.Decode([]byte(s))
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("invalid public certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func (t Tariff) Effective(at time.Time) bool {
	if t.Window == "all" {
		return true
	}
	local := at.In(time.FixedZone("CST", 8*60*60))
	h := local.Hour()
	return t.Window == "deepseek_cn_offpeak" && (local.Weekday() == time.Saturday || local.Weekday() == time.Sunday || h < 9 || h >= 12 && h < 14 || h >= 18)
}

func (t Tariff) Covers(start, end time.Time) bool {
	if end.Before(start) {
		return false
	}
	if t.Window == "all" {
		return true
	}
	if end.Sub(start) > 24*time.Hour {
		return false
	}
	for at := start; !at.After(end); at = at.Truncate(time.Hour).Add(time.Hour) {
		if !t.Effective(at) {
			return false
		}
	}
	return t.Effective(end)
}

// Callers validate the frozen tariff before use. Round only the FX conversion.
func (t Tariff) Estimate(input, cached, output int64) (string, string) {
	amount := new(big.Rat)
	add := func(n int64, price string) {
		r, _ := new(big.Rat).SetString(price)
		amount.Add(amount, r.Mul(r, new(big.Rat).SetInt64(n)))
	}
	add(input-cached, t.Input)
	add(cached, t.Cached)
	add(output, t.Output)
	amount.Quo(amount, big.NewRat(1000000, 1))
	places, _ := amount.FloatPrec()
	native := amount.FloatString(places)
	fx, _ := new(big.Rat).SetString(t.FX)
	return native, strings.TrimSuffix(strings.TrimRight(amount.Quo(amount, fx).FloatString(24), "0"), ".")
}
