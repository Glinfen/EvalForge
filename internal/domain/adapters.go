package domain

// Adapter identity is part of the profile snapshot. Credentials and image
// readiness are checked separately; registration never authorizes a model call.
func RegisteredAgent(c ProfileConfigV2) bool {
	if c.Versions.Harbor != "0.25.0" || c.ModelParameters.ReasoningEffort == "" || c.Capabilities.LiveTrace || c.Capabilities.Resume || !c.Capabilities.NativeTrace || !c.Capabilities.StructuredOutput {
		return false
	}
	switch c.AgentKind {
	case "codex":
		return c.Versions.Agent == "0.157.1" && c.Versions.Adapter == "acp-codex-1"
	case "patchloop":
		return c.Versions.Agent == "0.1.0" && OneOf(c.Versions.Adapter, "acp-patchloop-9b0db124ab79-1", "acp-patchloop-eval-1")
	default:
		return false
	}
}
