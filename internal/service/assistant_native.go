package service

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
)

// The executor closes this sorted JSON envelope before finalizing its attempt.
// Compact the received JSON to verify the Python writer's own digest without
// re-encoding floating-point values or disclosing the underlying trial config.
func nativeTrialFacts(root string, cut time.Time, base analysis.Fact, emit func(analysis.Fact) error) error {
	f, err := artifacts.OpenControlled(root, "shared/trial-result.json")
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() > domain.MaxProtocolBytes || info.ModTime().After(cut) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, domain.MaxProtocolBytes+1))
	if err != nil {
		return err
	}
	return projectTrial(data, cut, base, emit)
}

func projectTrial(data []byte, cut time.Time, base analysis.Fact, emit func(analysis.Fact) error) error {
	var wrapper struct {
		Trial json.RawMessage `json:"trial"`
		SHA   string          `json:"sha256"`
	}
	if json.Unmarshal(data, &wrapper) != nil || !domain.SHA256Pattern.MatchString(wrapper.SHA) {
		return nil
	}
	var compact bytes.Buffer
	if json.Compact(&compact, wrapper.Trial) != nil || domain.SHA256(compact.Bytes()) != wrapper.SHA {
		return nil
	}
	var tr struct {
		Task        string            `json:"task_name"`
		Finished    *time.Time        `json:"finished_at"`
		Execution   json.RawMessage   `json:"agent_execution"`
		Verifier    json.RawMessage   `json:"verifier"`
		StepResults []json.RawMessage `json:"step_results"`
		Exception   *struct {
			Type      string `json:"exception_type"`
			Message   string `json:"exception_message"`
			Traceback string `json:"exception_traceback"`
		} `json:"exception_info"`
	}
	if json.Unmarshal(wrapper.Trial, &tr) != nil || tr.Task == "" || tr.Finished == nil || tr.Finished.After(cut) {
		return nil
	}
	base.SHA = wrapper.SHA
	add := func(kind, label, value string) error {
		v := base
		v.Kind = kind
		v.Label = label
		v.Value = value
		return emit(v)
	}
	// A nil phase has a precise meaning for a closed, single-step Harbor trial.
	// Older schemas can omit fields, and multi-step runs have per-step verifiers.
	if len(tr.StepResults) == 0 && len(tr.Verifier) > 0 {
		state := "phase recorded"
		if string(tr.Verifier) == "null" {
			state = "verifier did not start"
		}
		if err := add("stage", "harbor_verifier", state); err != nil {
			return err
		}
	}
	if e := tr.Exception; e != nil {
		var signals []string
		if publicType.MatchString(e.Type) {
			signals = append(signals, e.Type)
		}
		native := strings.ToLower(e.Message + "\n" + e.Traceback)
		// Only fixed diagnostic labels leave this function, including for old trials.
		if (strings.Contains(native, "docker create") || strings.Contains(native, "'create'") || strings.Contains(native, "create=unknown")) && (strings.Contains(native, "timeout") || strings.Contains(native, "timed out") || strings.Contains(native, "create=unknown")) {
			signals = append(signals, "container create timed out or remained unconfirmed")
		}
		if strings.Contains(native, "native command cleanup was not confirmed") {
			signals = append(signals, "native command cleanup was not confirmed")
		}
		if strings.Contains(native, "agenttimeouterror") {
			signals = append(signals, "agent timeout")
		}
		if string(tr.Execution) == "null" {
			signals = append(signals, "agent execution did not start")
		}
		if len(signals) > 0 {
			return add("error", "harbor_trial_exception", strings.Join(signals, " · "))
		}
	}
	return nil
}

// This small published agent result is shared by the native CLI adapters.
// Other raw trace files, even when JSON, cannot supply a status through it.
func agentExitSignal(data []byte) string {
	var e struct {
		Category  string `json:"category"`
		TimedOut  *bool  `json:"timed_out"`
		Exit      *int   `json:"exit_code"`
		Redacted  bool   `json:"redacted"`
		NativeSHA string `json:"native_sha256"`
	}
	if json.Unmarshal(data, &e) == nil && e.Redacted && domain.SHA256Pattern.MatchString(e.NativeSHA) && e.Exit != nil && e.TimedOut != nil && *e.TimedOut && e.Category == "timeout" {
		return "agent reached its time limit"
	}
	return ""
}
