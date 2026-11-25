package domain

import (
	"encoding/json"
	"fmt"
)

// Administrator ceilings are shared by profile validation and River timing.
const (
	MaxAgentMS     int64 = 20 * 60 * 1000
	MaxVerifierMS  int64 = 60 * 60 * 1000
	MaxHardMS      int64 = 3 * 60 * 60 * 1000
	CleanupGraceMS int64 = 90 * 1000
)

type Versions struct {
	Harbor  string `json:"harbor"`
	Agent   string `json:"agent"`
	Adapter string `json:"adapter"`
}
type Capabilities struct {
	NativeTrace      bool `json:"native_trace"`
	LiveTrace        bool `json:"live_trace"`
	Resume           bool `json:"resume"`
	StructuredOutput bool `json:"structured_output"`
}
type BudgetV2 struct {
	Mode       string `json:"mode"`
	AgentMS    int64  `json:"agent_ms"`
	VerifierMS int64  `json:"verifier_ms"`
	HardMS     int64  `json:"hard_ms"`
	MaxCostUSD string `json:"max_cost_usd"`
}
type ModelParameters struct {
	ReasoningEffort string `json:"reasoning_effort"`
}
type ProfileConfigV2 struct {
	CandidateCLI    *CandidateBinding   `json:"candidate_cli,omitempty" contract:"optional"`
	HarborAgent     *NativeAgentBinding `json:"harbor_agent,omitempty" contract:"optional"`
	Metering        *Metering           `json:"metering,omitempty" contract:"optional"`
	SchemaVersion   string              `json:"schema_version"`
	AgentKind       string              `json:"agent_kind"`
	Versions        Versions            `json:"versions"`
	ExecutorImage   string              `json:"executor_image"`
	Model           string              `json:"model"`
	ModelParameters ModelParameters     `json:"model_parameters"`
	Provider        string              `json:"provider"`
	CredentialRef   string              `json:"credential_ref"`
	PermissionMode  string              `json:"permission_mode"`
	Network         bool                `json:"network"`
	Capabilities    Capabilities        `json:"capabilities"`
	Budget          BudgetV2            `json:"budget"`
}
type NativeAgentBinding struct {
	Name          string          `json:"name"`
	AdapterSHA256 string          `json:"adapter_sha256"`
	Wire          string          `json:"wire"`
	Options       json.RawMessage `json:"options"`
}
type ProfileV2 struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Revision     string          `json:"revision"`
	Config       ProfileConfigV2 `json:"config"`
	ConfigSHA256 string          `json:"config_sha256"`
	SourceKind   string          `json:"source_kind"`
	Enabled      bool            `json:"enabled"`
}

func (v Versions) Validate() error {
	if v.Harbor == "" || v.Agent == "" || v.Adapter == "" {
		return fmt.Errorf("actual pinned versions required")
	}
	return nil
}
func (c ProfileConfigV2) Validate(kind string) error {
	if c.CandidateCLI != nil && (kind != "real" || !RegisteredAgent(c)) {
		return fmt.Errorf("invalid candidate binding")
	}
	if c.HarborAgent != nil && (kind != "real" || !RegisteredAgent(c)) {
		return fmt.Errorf("invalid native Harbor binding or options")
	}
	if c.Metering != nil && (kind != "real" || !c.Metering.Valid()) {
		return fmt.Errorf("invalid metering route or tariff")
	}
	if !OneOf(c.ModelParameters.ReasoningEffort, "", "none", "minimal", "low", "medium", "high", "xhigh") {
		return fmt.Errorf("unsupported reasoning effort")
	}
	if c.SchemaVersion != ProtocolV2 || !ImagePattern.MatchString(c.ExecutorImage) {
		return fmt.Errorf("invalid v2 profile identity")
	}
	if err := c.Versions.Validate(); err != nil {
		return err
	}
	b := c.Budget
	if b.AgentMS > MaxAgentMS || b.VerifierMS > MaxVerifierMS || b.HardMS > MaxHardMS {
		return fmt.Errorf("v2 budget exceeds administrator ceiling")
	}
	if b.Mode != "artifact_verification" || b.AgentMS <= 0 || b.VerifierMS <= 0 || b.HardMS <= b.AgentMS || b.HardMS-b.AgentMS <= b.VerifierMS || !DecimalPattern.MatchString(b.MaxCostUSD) {
		return fmt.Errorf("invalid v2 budget")
	}
	// Older frozen configurations remain valid input to historical grading.
	legacyBenchmark := c.AgentKind == "patchloop" && c.Versions.Agent == "0.1.0" && OneOf(c.Versions.Adapter, "acp-patchloop-eval-a8ccc0667471-2", "acp-patchloop-eval-a8ccc0667471-3", "acp-patchloop-eval-a8ccc0667471-4") && c.PermissionMode == "sandboxed_benchmark_v1"
	if c.PermissionMode != "autonomous" && !(kind == "real" && (EvaluationModeConfigured(c) || legacyBenchmark)) {
		return fmt.Errorf("unsupported permission mode")
	}
	if kind == "fake" {
		if c.AgentKind != "fake" || c.Provider != "" || c.Model != "" || c.CredentialRef != "" {
			return fmt.Errorf("fake cannot load provider credentials")
		}
	} else if kind == "real" {
		if c.AgentKind != "codex" && c.AgentKind != "patchloop" && !RegisteredAgent(c) {
			return fmt.Errorf("unknown agent kind")
		}
		if !identifier.MatchString(c.Provider) || !identifier.MatchString(c.Model) || !credentialName.MatchString(c.CredentialRef) {
			return fmt.Errorf("real profile requires credential reference")
		}
	} else {
		return fmt.Errorf("invalid source kind")
	}
	return nil
}
