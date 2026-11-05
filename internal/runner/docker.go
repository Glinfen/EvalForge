package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
)

// Guard serializes control actions with cancellation/finalization using the
// existing Attempt row lock. Only launch actions require an active runnable row.
type ControlAction string

const (
	ControlLaunch  ControlAction = "launch"
	ControlStart   ControlAction = "start"
	ControlRecover ControlAction = "recover"
	ControlStop    ControlAction = "stop"
	ControlRemove  ControlAction = "remove"
)

type ControlGuard func(context.Context, Execution, ControlAction, func(context.Context, domain.Attempt) error) error
type DockerOptions struct {
	DataRoot, HostDataRoot, DeploymentID string
	CredentialEnvs                       []string
	RealRunsEnabled                      bool
}
type Docker struct {
	DockerOptions
	CLI          Commander
	Guard        ControlGuard
	PollInterval time.Duration
}

func NewDocker(options DockerOptions, guard ControlGuard) (*Docker, error) {
	if !config.DeploymentID.MatchString(options.DeploymentID) || guard == nil {
		return nil, errors.New("Docker runner requires deployment identity and control guard")
	}
	if options.HostDataRoot == "" {
		options.HostDataRoot = options.DataRoot
	}
	for _, root := range []string{options.DataRoot, options.HostDataRoot} {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || strings.ContainsAny(root, ",\n\r") {
			return nil, errors.New("Docker data roots must be clean absolute paths")
		}
	}
	real, err := filepath.EvalSymlinks(options.DataRoot)
	if err != nil || real != options.DataRoot {
		return nil, errors.New("Docker data root must exist without symlinks")
	}
	for _, name := range options.CredentialEnvs {
		if !credentialEnv.MatchString(name) || strings.HasPrefix(name, "ACP_") {
			return nil, errors.New("invalid runner credential allowlist")
		}
	}
	return &Docker{DockerOptions: options, CLI: DockerCLI{}, Guard: guard, PollInterval: 200 * time.Millisecond}, nil
}

var credentialEnv = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_(API_KEY|TOKEN)$`)

func (d *Docker) createArgs(e Execution) ([]string, []string, error) {
	if !config.ImageID.MatchString(e.Snapshot.RunnerImageID) {
		return nil, nil, &PermanentError{Category: "configuration_error"}
	}
	args := []string{"create", "--pull", "never", "--name", containerName(e), "--label", "acp.deployment_id=" + d.DeploymentID, "--label", "acp.attempt_id=" + e.Attempt.ID, "--label", "acp.input_sha256=" + e.Task.InputSHA256, "--label", "acp.runner_image=" + e.Snapshot.RunnerImageID,
		"--cpus", "1", "--memory", "1g", "--memory-swap", "1g", "--pids-limit", "256", "--init", "--user", "10001:10001", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
		"--log-driver", "local", "--log-opt", "max-size=5m", "--log-opt", "max-file=2",
		"--mount", "type=bind,src=" + d.host(e, "input") + ",dst=/input,readonly",
		"--mount", "type=bind,src=" + d.host(e, "workspace") + ",dst=/workspace",
		"--mount", "type=bind,src=" + d.host(e, "output") + ",dst=/output"}
	var env []string
	if e.Snapshot.SourceKind == "fake" {
		args = append(args, "--network", "none")
	} else {
		if !d.RealRunsEnabled {
			return nil, nil, &PermanentError{Category: "real_runs_disabled"}
		}
		name := e.Snapshot.Config.CredentialEnv
		allowed := false
		for _, v := range d.CredentialEnvs {
			allowed = allowed || v == name
		}
		value, exists := os.LookupEnv(name)
		if !allowed || !exists || value == "" {
			return nil, nil, &PermanentError{Category: "credential_unavailable"}
		}
		// --env NAME forwards only that whitelisted variable from the CLI's tiny env.
		args = append(args, "--network", "bridge", "--env", name)
		env = []string{name + "=" + value}
	}
	return append(args, e.Snapshot.RunnerImageID, "--input", "/input/run.json", "--output", "/output"), env, nil
}
func (d *Docker) EnsureResult(ctx context.Context, e Execution) (Result, error) {
	if e.Attempt.DeploymentID != d.DeploymentID {
		return Result{}, errors.New("attempt deployment mismatch")
	}
	observed := false
	for {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		result, ready, err := d.Recover(ctx, e)
		if err != nil {
			return Result{}, err
		}
		if ready {
			logControl("collect_result", e, containerName(e))
			return result, nil
		}
		err = d.Guard(ctx, e, ControlLaunch, func(control context.Context, current domain.Attempt) error {
			e.Attempt = current
			seal, err := d.journal(e, "stop")
			if err != nil {
				return err
			}
			if seal != nil {
				return ErrLaunchDenied
			}
			c, err := d.Inspect(control, e)
			if err != nil {
				return err
			}
			if c != nil {
				if !observed {
					logControl("adopt", e, c.ID)
					observed = true
				}
				return nil
			}
			begun, err := d.started(e)
			if err != nil {
				return err
			}
			if begun {
				return &PermanentError{Category: "execution_lost"}
			}
			if err = d.prepare(e); err != nil {
				return err
			}
			args, env, err := d.createArgs(e)
			if err != nil {
				return err
			}
			_, err = d.CLI.Run(control, env, args...)
			if err == nil {
				logControl("create", e, containerName(e))
				observed = true
			}
			// A failed create may still have succeeded at the daemon. Adopt only the
			// exact expected identity; never delete the conflict or use another name.
			if err != nil {
				c, inspectErr := d.Inspect(control, e)
				if inspectErr != nil {
					return inspectErr
				}
				if c != nil {
					return nil
				}
			}
			return err
		})
		if err != nil {
			return Result{}, err
		}
		err = d.Guard(ctx, e, ControlStart, func(control context.Context, current domain.Attempt) error {
			e.Attempt = current
			seal, err := d.journal(e, "stop")
			if err != nil {
				return err
			}
			if seal != nil {
				return ErrLaunchDenied
			}
			c, err := d.Inspect(control, e)
			if err != nil {
				return err
			}
			if c == nil {
				return errors.New("created container disappeared")
			}
			if c.State.Status != "created" {
				return nil
			}
			if e.Snapshot.SourceKind == "real" && !d.RealRunsEnabled {
				return &PermanentError{Category: "real_runs_disabled"}
			}
			expired, err := d.expired(e)
			if err != nil {
				return err
			}
			if expired {
				return ErrLaunchDenied
			}
			if err = d.mark(e, "launch", ""); err != nil {
				return err
			}
			_, err = d.CLI.Run(control, nil, "start", c.ID)
			if err == nil {
				logControl("start", e, c.ID)
			}
			return err
		})
		if err != nil {
			return Result{}, err
		}
		interval := d.PollInterval
		if interval <= 0 {
			interval = 200 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Recover never launches execution and never waits for it to finish. It is safe
// to call from the bounded business reconciler alongside an active River worker.
func (d *Docker) Recover(ctx context.Context, e Execution) (Result, bool, error) {
	c, err := d.Inspect(ctx, e)
	if err != nil {
		return Result{}, false, err
	}
	if c == nil {
		return d.recoverMissing(ctx, e)
	}
	seal, err := d.journal(e, "stop")
	if err != nil {
		return Result{}, false, err
	}
	if seal != nil && seal.Reason == "runner_timeout" {
		// The inspected container may have been created, then started before the
		// stop seal appeared. Reconfirm termination under the control lock.
		if ok, err := d.stop(ctx, e, "runner_timeout"); err != nil || !ok {
			return Result{}, false, &CleanupError{}
		}
		r := Failure(e, "runner_timeout")
		r.State = domain.TimedOut
		return r, true, nil
	}
	if !c.State.Running && !c.State.Paused && (c.State.Status == "exited" || c.State.Status == "dead") {
		if c.State.OOMKilled {
			return Failure(e, "oom_killed"), true, nil
		}
		result, found, err := d.collect(e)
		if err != nil {
			return Result{}, false, err
		}
		if found {
			return result, true, nil
		}
		return Failure(e, "missing_report"), true, nil
	}
	expired, err := d.expired(e)
	if err != nil {
		return Result{}, false, err
	}
	if expired {
		if ok, err := d.stop(ctx, e, "runner_timeout"); err != nil || !ok {
			return Result{}, false, &CleanupError{}
		}
		r := Failure(e, "runner_timeout")
		r.State = domain.TimedOut
		return r, true, nil
	}
	if seal != nil {
		if stopped(c) {
			// A sealed, never-started container has no result to collect. Let the
			// reconciler finish the abandoned job after confirming it is stopped.
			return Result{}, false, nil
		}
		return Result{}, false, &CleanupError{}
	}
	return Result{}, false, nil
}

// A missing-container observation alone is not proof that execution stopped.
// A launcher may have acquired the Attempt lock and started since that inspect.
func (d *Docker) recoverMissing(ctx context.Context, e Execution) (Result, bool, error) {
	var result Result
	ready := false
	err := d.Guard(ctx, e, ControlRecover, func(control context.Context, current domain.Attempt) error {
		e.Attempt = current
		c, err := d.Inspect(control, e)
		if err != nil || c != nil {
			// A subsequent poll will adopt/collect the now-visible container.
			return err
		}
		seal, err := d.journal(e, "stop")
		if err != nil {
			return err
		}
		if seal != nil && seal.Reason == "runner_timeout" {
			result = Failure(e, "runner_timeout")
			result.State = domain.TimedOut
			ready = true
			return nil
		}
		result, ready, err = d.collect(e)
		if err != nil {
			return err
		}
		if !ready {
			begun, err := d.started(e)
			if err != nil || !begun {
				return err
			}
			result = Failure(e, "execution_lost")
		}
		// Keep the conclusion valid after releasing the lock and until Finalize:
		// no later create/start may race the terminal business transaction.
		ready = false
		if err = d.mark(e, "stop", "recovery_complete"); err != nil {
			return err
		}
		ready = true
		return nil
	})
	if err != nil {
		return Result{}, false, err
	}
	return result, ready, nil
}

func (d *Docker) Stop(ctx context.Context, e Execution) (bool, error) {
	return d.stop(ctx, e, "stop_requested")
}
func (d *Docker) stop(ctx context.Context, e Execution, reason string) (bool, error) {
	confirmed := false
	err := d.Guard(ctx, e, ControlStop, func(control context.Context, _ domain.Attempt) error {
		if err := d.mark(e, "stop", reason); err != nil {
			return err
		}
		c, err := d.Inspect(control, e)
		if err != nil {
			return err
		}
		if stopped(c) {
			confirmed = true
			return nil
		}
		if c.State.Paused {
			if _, err = d.CLI.Run(control, nil, "unpause", c.ID); err != nil {
				return err
			}
		}
		// stop has its own 2s grace. Even if it fails/loses the response, inspect
		// before escalating and never infer termination from context cancellation.
		_, _ = d.CLI.Run(control, nil, "stop", "--time", "2", c.ID)
		logControl("stop_requested", e, c.ID)
		c, err = d.inspect(control, c.ID, e)
		if err != nil {
			return err
		}
		if stopped(c) {
			confirmed = true
			return nil
		}
		_, _ = d.CLI.Run(control, nil, "kill", c.ID)
		logControl("kill_requested", e, c.ID)
		c, err = d.inspect(control, c.ID, e)
		if err != nil {
			return err
		}
		confirmed = stopped(c)
		if !confirmed {
			return &CleanupError{}
		}
		return nil
	})
	return confirmed, err
}

// Remove is only invoked after the terminal business transaction commits.
// The control guard rechecks that terminal state while excluding late launches.
func (d *Docker) Remove(ctx context.Context, e Execution) error {
	return d.Guard(ctx, e, ControlRemove, func(control context.Context, _ domain.Attempt) error {
		c, err := d.Inspect(control, e)
		if err != nil || c == nil {
			return err
		}
		if !stopped(c) {
			return &CleanupError{}
		}
		_, err = d.CLI.Run(control, nil, "rm", c.ID)
		if err == nil {
			logControl("remove", e, c.ID)
		}
		if errors.Is(err, ErrContainerMissing) {
			return nil
		}
		return err
	})
}
