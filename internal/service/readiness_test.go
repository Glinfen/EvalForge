package service

import (
	"context"
	"testing"
)

func TestCredentialAllowlistAndMissingDataRoot(t *testing.T) {
	t.Setenv("CATALOG_FIXTURE_API_KEY", "test-only-value")
	p := WorkerReadinessProbe{CredentialAllowlist: map[string]bool{}}
	if p.HasCredential("CATALOG_FIXTURE_API_KEY") {
		t.Fatal("unlisted credential accepted")
	}
	p.CredentialAllowlist["CATALOG_FIXTURE_API_KEY"] = true
	if !p.HasCredential("CATALOG_FIXTURE_API_KEY") {
		t.Fatal("allowlisted credential missing")
	}
	t.Setenv("CATALOG_FIXTURE_API_KEY", "")
	if p.HasCredential("CATALOG_FIXTURE_API_KEY") {
		t.Fatal("empty credential accepted")
	}
	if state, codes := p.CheckResources(context.Background(), nil); state != "not_ready" || len(codes) != 1 || codes[0] != "data_root_unavailable" {
		t.Fatal(state, codes)
	}
}
