package runner

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"

	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
)

type Execution struct {
	Task     domain.Task
	Attempt  domain.Attempt
	Snapshot domain.Snapshot
}

func NewExecution(task domain.Task, attempt domain.Attempt) (Execution, error) {
	e := Execution{Task: task, Attempt: attempt}
	version, versionErr := domain.Version(task.InputSnapshot, "schema_version")
	if versionErr != nil || version != 1 || task.ProtocolMajor == 2 || attempt.ProtocolMajor == 2 {
		return e, domain.ErrProtocolVersion
	}
	if _, err := uuid.Parse(task.ID); err != nil {
		return e, errors.New("invalid task identity")
	}
	if id, err := uuid.Parse(attempt.ID); err != nil || id.String() != attempt.ID || attempt.TaskID != task.ID {
		return e, errors.New("invalid attempt identity")
	}
	canonical, err := domain.CanonicalJSON(task.InputSnapshot)
	if err != nil || domain.SHA256(canonical) != task.InputSHA256 {
		return e, errors.New("invalid input fingerprint")
	}
	parsed, err := domain.ParseSnapshot(canonical)
	if err != nil {
		return e, errors.New("invalid snapshot")
	}
	var ok bool
	e.Snapshot, ok = parsed.(domain.Snapshot)
	if !ok {
		return e, domain.ErrProtocolVersion
	}
	if err = e.Snapshot.Config.Validate(e.Snapshot.SourceKind); err != nil {
		return e, err
	}
	config, err := domain.CanonicalJSON(e.Snapshot.Config)
	if err != nil || domain.SHA256(config) != e.Snapshot.ConfigSHA256 {
		return e, errors.New("invalid profile fingerprint")
	}
	return e, nil
}

// EnsureResult returns only once this invocation's execution resources have
// stopped. It must reuse durable results for the same Attempt. Stop confirms
// cancellation; context cancellation alone is never proof of resource cleanup.
type Runner interface {
	EnsureResult(context.Context, Execution) (Result, error)
	Stop(context.Context, Execution) (bool, error)
}

type PermanentError struct{ Category string }

func (e *PermanentError) Error() string { return e.Category }

type Artifact struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Truncated bool   `json:"truncated"`
}

type Result struct {
	ProtocolVersion  string         `json:"protocol_version"`
	TaskID           string         `json:"task_id"`
	AttemptID        string         `json:"attempt_id"`
	InputSHA256      string         `json:"input_sha256"`
	FixtureSHA256    string         `json:"fixture_sha256"`
	ConfigSHA256     string         `json:"config_sha256"`
	SourceKind       string         `json:"source_kind"`
	State            domain.State   `json:"state"`
	Verdict          domain.Verdict `json:"verdict"`
	ErrorCategory    *string        `json:"error_category"`
	AgentOutcome     *string        `json:"agent_outcome"`
	RuntimeCondition *string        `json:"runtime_condition"`
	CLIExitCode      *int           `json:"cli_exit_code"`
	VerifierExitCode *int           `json:"verifier_exit_code"`
	DurationMS       int64          `json:"duration_ms"`
	InputTokens      *int64         `json:"input_tokens"`
	OutputTokens     *int64         `json:"output_tokens"`
	CostUSD          *string        `json:"cost_usd"`
	CostStatus       string         `json:"cost_status"`
	Artifacts        []Artifact     `json:"artifacts"`
}

func Failure(e Execution, category string) Result {
	return Result{ProtocolVersion: "1.0", TaskID: e.Task.ID, AttemptID: e.Attempt.ID, InputSHA256: e.Task.InputSHA256,
		FixtureSHA256: e.Snapshot.Case.FixtureSHA256, ConfigSHA256: e.Snapshot.ConfigSHA256, SourceKind: e.Snapshot.SourceKind,
		State: domain.Failed, Verdict: domain.NotRun, ErrorCategory: &category, CostStatus: "unknown", Artifacts: []Artifact{}}
}
func Cancelled(e Execution) Result {
	r := Failure(e, "cancelled")
	r.State = domain.Cancelled
	return r
}

var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (r Result) Validate(e Execution) error {
	if e.Task.ProtocolMajor == 2 || e.Attempt.ProtocolMajor == 2 {
		return domain.ErrProtocolVersion
	}
	if r.ProtocolVersion != "1.0" || r.TaskID != e.Task.ID || r.AttemptID != e.Attempt.ID || r.InputSHA256 != e.Task.InputSHA256 || r.SourceKind != e.Snapshot.SourceKind || r.FixtureSHA256 != e.Snapshot.Case.FixtureSHA256 || r.ConfigSHA256 != e.Snapshot.ConfigSHA256 {
		return errors.New("result identity mismatch")
	}
	if !r.State.Terminal() || r.DurationMS < 0 {
		return errors.New("invalid terminal result")
	}
	switch r.Verdict {
	case domain.Passed, domain.TestFailed, domain.Error, domain.NotRun:
	default:
		return errors.New("invalid verdict")
	}
	if r.State == domain.Succeeded && (r.Verdict != domain.Passed && r.Verdict != domain.TestFailed || r.CLIExitCode == nil || *r.CLIExitCode != 0) {
		return errors.New("success without completed agent and grading")
	}
	if r.Verdict == domain.Passed && (r.State != domain.Succeeded || r.VerifierExitCode == nil || *r.VerifierExitCode != 0) {
		return errors.New("invalid passing verdict")
	}
	if r.State == domain.Failed && (r.ErrorCategory == nil || *r.ErrorCategory == "") {
		return errors.New("missing failure category")
	}
	if (r.State == domain.Cancelled || r.State == domain.TimedOut) && r.Verdict != domain.NotRun {
		return errors.New("cancelled/timed out result has verdict")
	}
	if r.CostStatus != "unknown" && r.CostStatus != "estimated" && r.CostStatus != "legacy" {
		return errors.New("invalid cost status")
	}
	if r.CostStatus == "unknown" && r.CostUSD != nil {
		return errors.New("unknown cost must be null")
	}
	if r.CostUSD != nil {
		cost, ok := new(big.Rat).SetString(*r.CostUSD)
		if !ok || cost.Sign() < 0 {
			return errors.New("invalid cost")
		}
	}
	if r.InputTokens != nil && *r.InputTokens < 0 || r.OutputTokens != nil && *r.OutputTokens < 0 {
		return errors.New("invalid usage")
	}
	seen := map[string]bool{}
	for _, a := range r.Artifacts {
		limit := int64(1024 * 1024)
		switch a.Name {
		case "agent.json":
			limit = 16 * 1024 * 1024
		case "agent.stderr.log", "diff.patch", "verifier.log":
		default:
			return fmt.Errorf("unregistered artifact")
		}
		if seen[a.Name] || a.Size < 0 || a.Size > limit || !hashPattern.MatchString(a.SHA256) {
			return errors.New("invalid artifact manifest")
		}
		seen[a.Name] = true
	}
	return nil
}
