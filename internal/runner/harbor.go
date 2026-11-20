package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
)

// ExecutionV2 uses the frozen session; Launch is fetched again under every
// control lock. FreshLaunch is true only in the transaction that fixes it.
type ExecutionV2 struct {
	Attempt     domain.Attempt
	Grade       *domain.GradeRun
	Run         RunV2
	Launch      *LaunchV2
	FreshLaunch bool
	Sealed      bool
}

func (e ExecutionV2) WorkState() domain.State {
	if e.Grade != nil {
		return e.Grade.State
	}
	return e.Attempt.State
}
func (e ExecutionV2) CancelRequested() bool {
	if e.Grade != nil {
		return e.Grade.CancelRequestedAt != nil
	}
	return e.Attempt.CancelRequestedAt != nil
}

type ResourceV2 struct {
	Key     string            `json:"key"`
	Kind    string            `json:"kind"`
	Role    string            `json:"role"`
	Project string            `json:"project"`
	Labels  map[string]string `json:"labels"`
	ID      string            `json:"id"`
	State   string            `json:"state"`
}
type ObservationV2 struct {
	State      string       `json:"state"`
	Resources  []ResourceV2 `json:"resources"`
	Unresolved []string     `json:"unresolved"`
}
type GuardV2 func(context.Context, ExecutionV2, ControlAction, func(context.Context, ExecutionV2) (ObservationV2, error)) error
type LifecycleV2 interface {
	EnsureResult(context.Context, ExecutionV2) (ResultV2, error)
	Recover(context.Context, ExecutionV2) (ResultV2, bool, error)
	Stop(context.Context, ExecutionV2) (bool, error)
	Remove(context.Context, ExecutionV2) error
}

type Harbor struct {
	DataRoot, DeploymentID string
	Guard                  GuardV2
	RealRunsEnabled        bool
	CredentialAllowlist    map[string]bool
	OperationCredential    func(ExecutionV2) (string, error)
	// A short subprocess reuses TASK-01's audited inventory/cleanup. No Harbor
	// dependency is loaded in the worker; the helper only imports Python stdlib.
	Control      func(context.Context, []byte) ([]byte, error)
	PollInterval time.Duration
	CollectLive  func(context.Context, ExecutionV2) error
}

func NewHarbor(dataRoot, hostDataRoot, deployment string, guard GuardV2) (*Harbor, error) {
	resolved, err := filepath.EvalSymlinks(dataRoot)
	if err != nil || !filepath.IsAbs(dataRoot) || filepath.Clean(dataRoot) != dataRoot || resolved != dataRoot || dataRoot != hostDataRoot || strings.ContainsAny(dataRoot, ",\r\n") || !config.DeploymentID.MatchString(deployment) || guard == nil {
		return nil, errors.New("Harbor requires a shared absolute data root and control guard")
	}
	return &Harbor{DataRoot: dataRoot, DeploymentID: deployment, Guard: guard, Control: harborControl, PollInterval: time.Second}, nil
}
func harborControl(ctx context.Context, input []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "python3", "-m", "acp_executor.control")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "PYTHONPATH=" + os.Getenv("ACP_EXECUTOR_MODULE_ROOT"), "HOME=/tmp", "PYTHONDONTWRITEBYTECODE=1"}
	cmd.Stdin = strings.NewReader(string(input))
	out := &boundedBuffer{limit: 2 * 1024 * 1024}
	cmd.Stdout = out
	cmd.Stderr = &boundedBuffer{limit: 4096}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || out.overflow {
		return nil, &CleanupError{}
	}
	return out.Bytes(), nil
}
func (h *Harbor) root(e ExecutionV2) string {
	return filepath.Join(h.DataRoot, h.DeploymentID, e.Run.Owner.Kind, e.Run.Owner.ID)
}
func (h *Harbor) operation(ctx context.Context, e ExecutionV2, action string) (ObservationV2, error) {
	if e.Run.Validate() != nil || e.Run.AttemptID != e.Attempt.ID || e.Attempt.DeploymentID != h.DeploymentID {
		return ObservationV2{}, errors.New("invalid Harbor identity")
	}
	req := struct {
		Action      string            `json:"action"`
		DataRoot    string            `json:"data_root"`
		Deployment  string            `json:"deployment_id"`
		Run         RunV2             `json:"run"`
		Launch      *LaunchV2         `json:"launch,omitempty"`
		Credentials map[string]string `json:"credentials,omitempty"`
	}{Action: action, DataRoot: h.DataRoot, Deployment: h.DeploymentID, Run: e.Run, Launch: e.Launch}
	realAttempt := e.Run.Owner.Kind == "attempt" && e.Run.Snapshot.SourceKind == "real"
	if realAttempt && (action == "create" || action == "start") && !domain.EvaluationModeConfigured(e.Run.Snapshot.Config) {
		return ObservationV2{}, errors.New("evaluation_mode_required")
	}
	if action == "create" && realAttempt {
		name := e.Run.Snapshot.Config.CredentialRef
		if !h.RealRunsEnabled || !h.CredentialAllowlist[name] || h.OperationCredential == nil || e.Run.Snapshot.Config.Metering == nil {
			return ObservationV2{}, errors.New("registered metering route is unavailable")
		}
		token, err := h.OperationCredential(e)
		if err != nil {
			return ObservationV2{}, err
		}
		req.Credentials = map[string]string{name: token}
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return ObservationV2{}, err
	}
	raw, err = h.Control(ctx, raw)
	if err != nil {
		var unavailable *CleanupError
		if action == "inspect" && errors.As(err, &unavailable) {
			return ObservationV2{State: "inspection_pending", Unresolved: []string{"control_inspection_unavailable"}}, nil
		}
		return ObservationV2{}, err
	}
	var o ObservationV2
	if domain.DecodeStrict(raw, &o) != nil || !domain.OneOf(o.State, "absent", "prepared", "created", "running", "stopped", "cleanup_required", "inspection_pending", "removed") {
		return o, &CleanupError{}
	}
	return o, nil
}
func (h *Harbor) guarded(ctx context.Context, e ExecutionV2, action ControlAction, operation string) (ObservationV2, ExecutionV2, error) {
	var o ObservationV2
	current := e
	err := h.Guard(ctx, e, action, func(ctx context.Context, fresh ExecutionV2) (ObservationV2, error) {
		current = fresh
		if operation == "prepare" && !fresh.FreshLaunch {
			// Missing controller evidence after a committed launch can never permit
			// a new creator. A crash before prepare is conservatively lost.
			if _, err := os.Lstat(filepath.Join(h.root(e), "control", "supervisor.json")); err != nil {
				return o, &CleanupError{}
			}
		}
		var err error
		o, err = h.operation(ctx, fresh, operation)
		return o, err
	})
	return o, current, err
}
func (h *Harbor) EnsureResult(ctx context.Context, e ExecutionV2) (ResultV2, error) {
	var o ObservationV2
	var current ExecutionV2
	var err error
	for {
		o, current, err = h.guarded(ctx, e, ControlRecover, "inspect")
		if err != nil {
			return ResultV2{}, err
		}
		if r, ready, err := h.recoverObservation(ctx, current, o); ready || err != nil {
			return r, err
		}
		if o.State != "inspection_pending" {
			break
		}
		select {
		case <-ctx.Done():
			return ResultV2{}, ctx.Err()
		case <-time.After(h.PollInterval):
		}
	}
	if o.State == "absent" {
		if current.Launch != nil {
			return ResultV2{}, &CleanupError{}
		}
		if _, current, err = h.guarded(ctx, current, ControlLaunch, "prepare"); err != nil {
			return ResultV2{}, err
		}
		o.State = "prepared"
	}
	if o.State == "prepared" {
		if _, current, err = h.guarded(ctx, current, ControlLaunch, "create"); err != nil {
			return ResultV2{}, err
		}
		o.State = "created"
	}
	if o.State == "created" {
		if _, _, err = h.guarded(ctx, current, ControlStart, "start"); err != nil {
			return ResultV2{}, err
		}
	}
	tick := time.NewTicker(h.PollInterval)
	defer tick.Stop()
	for {
		if h.CollectLive != nil {
			if err := h.CollectLive(ctx, current); err != nil {
				return ResultV2{}, err
			}
		}
		if r, ready, err := h.Recover(ctx, current); ready || err != nil {
			return r, err
		}
		select {
		case <-ctx.Done():
			return ResultV2{}, ctx.Err()
		case <-tick.C:
		}
	}
}
func (h *Harbor) Recover(ctx context.Context, e ExecutionV2) (ResultV2, bool, error) {
	o, current, err := h.guarded(ctx, e, ControlRecover, "inspect")
	if err != nil {
		return ResultV2{}, false, err
	}
	return h.recoverObservation(ctx, current, o)
}
func (h *Harbor) recoverObservation(ctx context.Context, current ExecutionV2, o ObservationV2) (ResultV2, bool, error) {
	expired := current.Launch != nil && !time.Now().Before(current.Launch.Deadline)
	// The launch intent commits before prepare publishes the supervisor plan.
	// An observer in that interval must leave the active creator alone. A
	// redelivered worker checks the intent in EnsureResult before creating.
	if domain.OneOf(o.State, "absent", "prepared", "created", "running", "inspection_pending") && !expired && !current.Sealed && !current.CancelRequested() && current.WorkState() != domain.CleanupRequired {
		return ResultV2{}, false, nil
	}
	stopped, err := h.Stop(ctx, current)
	if err != nil || !stopped {
		return ResultV2{}, false, &CleanupError{}
	}
	var result ResultV2
	err = h.Guard(ctx, current, ControlRecover, func(ctx context.Context, latest ExecutionV2) (ObservationV2, error) {
		var collectErr error
		result, collectErr = h.collect(latest, expired)
		return ObservationV2{State: "stopped"}, collectErr
	})
	return result, err == nil, err
}
func (h *Harbor) Stop(ctx context.Context, e ExecutionV2) (bool, error) {
	o, _, err := h.guarded(ctx, e, ControlStop, "stop")
	if err != nil || o.State != "stopped" {
		return false, &CleanupError{}
	}
	return true, nil
}
func (h *Harbor) Remove(ctx context.Context, e ExecutionV2) error {
	_, _, err := h.guarded(ctx, e, ControlRemove, "remove")
	return err
}
func SealResultV2(r ResultV2, run RunV2) (ResultV2, error) {
	raw, err := domain.CanonicalJSON(r)
	if err != nil {
		return r, err
	}
	r.ResultSHA256, err = ResultHashV2(raw)
	if err != nil {
		return r, err
	}
	return r, r.Validate(run)
}
func LostResultV2(run RunV2, category string) ResultV2 {
	state := domain.Failed
	if category == "timeout" {
		state = domain.TimedOut
	}
	if category == "user_cancelled" {
		state = domain.Cancelled
	}
	cause := &ProtocolErrorV2{Category: category, Stage: "cleanup", Message: "execution ended without a complete result"}
	r := ResultV2{ProtocolVersion: domain.ProtocolV2, Owner: run.Owner, AttemptID: run.AttemptID, SampleID: run.SampleID, InputSHA256: run.InputSHA256, ActualVersions: run.RequiredVersions,
		AgentExecution: &AgentExecutionV2{State: state, Error: cause}, InitialEvaluation: EvaluationV2{GradeRunID: run.InitialGradeID, State: domain.Failed, Error: cause, Scores: []domain.Score{}},
		Collection: CollectionV2{State: "partial", TraceCompleteness: "unavailable", ResourcesStopped: true, Sources: []TraceSourceV2{}}, ArtifactManifest: []domain.ArtifactV2{}}
	if run.Owner.Kind == "grade" {
		r.AgentExecution = nil
	}
	return r
}
func (h *Harbor) collect(e ExecutionV2, expired bool) (ResultV2, error) {
	root, err := os.OpenRoot(h.root(e))
	if err != nil {
		return ResultV2{}, err
	}
	defer root.Close()
	// Import replay returns the same sealed controller outcome after a DB
	// rollback. Never mutate the supervisor's published evidence.
	if raw, err := readBounded(root, "control/result.json", domain.MaxProtocolBytes); err == nil {
		return ParseResultV2(raw, e.Run)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ResultV2{}, err
	}
	raw, readErr := readBounded(root, "shared/result.json", domain.MaxProtocolBytes)
	var r ResultV2
	if readErr == nil {
		hash, hashErr := ResultHashV2(raw)
		if domain.DecodeStrict(raw, &r) != nil || hashErr != nil || hash != r.ResultSHA256 {
			readErr = errors.New("invalid published result")
		}
		if readErr == nil {
			r.Collection.ResourcesStopped = true
			r, readErr = SealResultV2(r, e.Run)
		}
	}
	if readErr != nil {
		category := "execution_lost"
		if !errors.Is(readErr, os.ErrNotExist) {
			category = "protocol_error"
		} else if expired {
			category = "timeout"
		} else if e.CancelRequested() {
			category = "user_cancelled"
		}
		r, err = SealResultV2(LostResultV2(e.Run, category), e.Run)
		if err != nil {
			return r, err
		}
	}
	raw, err = domain.CanonicalJSON(r)
	if err != nil {
		return r, err
	}
	if err = atomicWrite(root, "control/result.json", raw); err != nil {
		return r, err
	}
	return r, nil
}
