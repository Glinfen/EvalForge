package domain

import (
	"encoding/json"
	"strings"
)

// Provider connection fields are owned by the metering route. Reject these
// before persisting a profile, including keys nested in native JSON options.
func nativeOptionsValid(raw json.RawMessage) bool {
	var options map[string]any
	if json.Unmarshal(raw, &options) != nil || options == nil {
		return false
	}
	var allowed func(any) bool
	allowed = func(value any) bool {
		switch node := value.(type) {
		case map[string]any:
			for name, v := range node {
				k := strings.ToLower(name)
				if OneOf(k, "api_key", "model_api_key", "model_api_key_name", "base_url", "api_base", "model_base_url", "extra_headers", "authorization", "credential_ref", "provider_connection_id", "env", "auth_type", "token", "password", "secret") ||
					strings.HasSuffix(k, "_api_key") || strings.HasSuffix(k, "_base_url") || !allowed(v) {
					return false
				}
			}
		case []any:
			for _, v := range node {
				if !allowed(v) {
					return false
				}
			}
		}
		return true
	}
	for _, k := range []string{"version", "model", "model_name", "model_api_format", "reasoning_effort"} {
		if _, ok := options[k]; ok {
			return false
		}
	}
	return allowed(options)
}

// Adapter identity is part of the profile snapshot. Credentials and image
// readiness are checked separately; registration never authorizes a model call.
func RegisteredAgent(c ProfileConfigV2) bool {
	if b := c.CandidateCLI; b != nil {
		m, err := b.Manifest()
		return err == nil && c.HarborAgent == nil && c.AgentKind == m.Name && c.Versions == (Versions{"0.25.0", m.Version, CandidateBridge}) && c.Metering != nil
	}
	if b := c.HarborAgent; b != nil {
		return c.Versions.Harbor == "0.25.0" && c.Versions.Adapter == "harbor-installed-1" && c.AgentKind == b.Name &&
			CatalogName.MatchString(b.Name) && !OneOf(b.Name, "codex", "patchloop", "fake", "nop", "oracle") &&
			CatalogName.MatchString(c.Versions.Agent) && SHA256Pattern.MatchString(b.AdapterSHA256) &&
			OneOf(b.Wire, "chat", "responses") && nativeOptionsValid(b.Options)
	}
	if c.Versions.Harbor != "0.25.0" || c.ModelParameters.ReasoningEffort == "" || c.Capabilities.LiveTrace || c.Capabilities.Resume || !c.Capabilities.NativeTrace || !c.Capabilities.StructuredOutput {
		return false
	}
	switch c.AgentKind {
	case "codex":
		return (c.Versions.Agent == "0.169.0" && c.Versions.Adapter == "acp-codex-swe-rebench-0.169.0-1") ||
			(c.Versions.Agent == "0.157.1" && c.Versions.Adapter == "acp-codex-1")
	case "patchloop":
		return c.Versions.Agent == "0.1.0" && OneOf(c.Versions.Adapter, "acp-patchloop-9b0db124ab79-1", "acp-patchloop-eval-1", "acp-patchloop-eval-a8ccc0667471-1", "acp-patchloop-eval-a8ccc0667471-2", "acp-patchloop-eval-a8ccc0667471-3", "acp-patchloop-eval-a8ccc0667471-4", "acp-patchloop-eval-a8ccc0667471-5")
	default:
		return false
	}
}

// An explicit mode is part of the immutable profile. Historical interactive
// adapters remain readable for grading, but cannot launch a new model run.
func EvaluationModeConfigured(c ProfileConfigV2) bool {
	if c.CandidateCLI != nil {
		return RegisteredAgent(c) && c.PermissionMode == CandidateMode
	}
	if c.HarborAgent != nil {
		return RegisteredAgent(c) && c.PermissionMode == "harbor_unattended_v1"
	}
	switch c.AgentKind {
	case "codex":
		return c.PermissionMode == "codex_exec" && c.Versions.Adapter == "acp-codex-swe-rebench-0.169.0-1"
	case "patchloop":
		return c.PermissionMode == "sandboxed_benchmark_v1" && c.Versions.Adapter == "acp-patchloop-eval-a8ccc0667471-5"
	}
	return false
}
