package domain

import (
	"fmt"
	"math/big"
	"regexp"
)

type Budget struct {
	MaxSteps        int    `json:"max_steps"`
	AgentSeconds    int    `json:"agent_seconds"`
	VerifierSeconds int    `json:"verifier_seconds"`
	HardSeconds     int    `json:"hard_seconds"`
	MaxCostUSD      string `json:"max_cost_usd"`
}
type ProfileConfig struct {
	Budget        Budget            `json:"budget"`
	Provider      string            `json:"provider,omitempty"`
	Model         string            `json:"model,omitempty"`
	CredentialEnv string            `json:"credential_env,omitempty"`
	Scenarios     map[string]string `json:"scenarios,omitempty"`
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,127}$`)
var credentialName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_(API_KEY|TOKEN)$`)

func (c ProfileConfig) Validate(kind string) error {
	b := c.Budget
	cost, ok := new(big.Rat).SetString(b.MaxCostUSD)
	if !ok || cost.Sign() <= 0 || !regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`).MatchString(b.MaxCostUSD) {
		return fmt.Errorf("invalid decimal max_cost_usd")
	}
	if b.MaxSteps < 1 || b.MaxSteps > 100 || b.AgentSeconds < 1 || b.AgentSeconds > 300 || b.VerifierSeconds < 1 || b.VerifierSeconds > 120 || b.HardSeconds > 480 || b.HardSeconds <= b.AgentSeconds+b.VerifierSeconds {
		return fmt.Errorf("invalid execution budget")
	}
	if kind == "real" {
		if !identifier.MatchString(c.Provider) || !identifier.MatchString(c.Model) || !credentialName.MatchString(c.CredentialEnv) || len(c.Scenarios) != 0 {
			return fmt.Errorf("real profile requires fixed provider/model and credential reference")
		}
	} else if kind == "fake" {
		if c.Provider != "" || c.Model != "" || c.CredentialEnv != "" || len(c.Scenarios) == 0 {
			return fmt.Errorf("fake profile must not contain provider settings")
		}
		for _, scenario := range c.Scenarios {
			switch scenario {
			case "success", "test_failure", "protocol_error", "wait", "crash":
			default:
				return fmt.Errorf("unknown fake scenario")
			}
		}
	} else {
		return fmt.Errorf("unknown source_kind")
	}
	return nil
}

type Profile struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`
	Revision      string        `json:"revision"`
	Config        ProfileConfig `json:"config"`
	ConfigSHA256  string        `json:"config_sha256"`
	RunnerImageID string        `json:"runner_image_id"`
	SourceKind    string        `json:"source_kind"`
	Enabled       bool          `json:"enabled"`
}
