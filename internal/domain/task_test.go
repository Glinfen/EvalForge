package domain

import (
	"encoding/json"
	"testing"
)

func TestCanonicalJSON(t *testing.T) {
	a, err := CanonicalJSON(json.RawMessage(`{"b": [1, null], "a": "中文<>&", "cost":"0.10"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalJSON(json.RawMessage(`{"cost":"0.10","a":"中文<>&","b":[1,null]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) || string(a) != `{"a":"中文<>&","b":[1,null],"cost":"0.10"}` {
		t.Fatalf("unstable canonical JSON: %s", a)
	}
}
func TestBudgetAndCredentialRestrictions(t *testing.T) {
	c := ProfileConfig{Budget: Budget{MaxSteps: 16, AgentSeconds: 300, VerifierSeconds: 120, HardSeconds: 480, MaxCostUSD: "0.50"}, Scenarios: map[string]string{"case": "success"}}
	if err := c.Validate("fake"); err != nil {
		t.Fatal(err)
	}
	c.CredentialEnv = "TEST_API_KEY"
	if c.Validate("fake") == nil {
		t.Fatal("fake accepted credentials")
	}
	c.CredentialEnv = ""
	c.Budget.HardSeconds = 300
	if c.Validate("fake") == nil {
		t.Fatal("invalid deadlines accepted")
	}
}
