//go:build integration && linux

package runner_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/testutil"
)

type delayedMissingCLI struct {
	runner.Commander
	seen, release chan struct{}
	blocked       atomic.Bool
}

func (c *delayedMissingCLI) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	out, err := c.Commander.Run(ctx, env, args...)
	if args[0] == "container" && errors.Is(err, runner.ErrContainerMissing) && c.blocked.CompareAndSwap(false, true) {
		close(c.seen)
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return out, err
}

type recoveryOverride struct {
	runner.Lifecycle
	recoverer *runner.Docker
}

func (r recoveryOverride) Recover(ctx context.Context, e runner.Execution) (runner.Result, bool, error) {
	return r.recoverer.Recover(ctx, e)
}

func TestDockerReconcileMissingInspectRacesWithLaunch(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	execution := testutil.SubmitDocker(t, e, "wait", 30)
	gate := &delayedMissingCLI{Commander: d.CLI, seen: make(chan struct{}), release: make(chan struct{})}
	recoverer := *d
	recoverer.CLI = gate
	e.Service.Runner = recoveryOverride{Lifecycle: d, recoverer: &recoverer}
	ctx, cancel := context.WithCancel(e.Context)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.Service.ReconcileAttempts(ctx, ""); done <- err }()
	select {
	case <-gate.seen:
	case <-time.After(10 * time.Second):
		t.Fatal("reconciler did not inspect the absent container")
	}
	// A separate controller now really creates and starts the same container,
	// before the old missing response reaches Recover's decision code.
	e.Start(t, nil)
	testutil.Started(t, e, execution.Attempt.ID)
	close(gate.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile did not finish")
	}
	a := testutil.Execution(t, e, execution.Attempt.ID).Attempt
	c, err := d.Inspect(e.Context, execution)
	if err != nil || c == nil || !c.State.Running || a.State != domain.Running {
		t.Fatalf("active execution prematurely finalized: state=%s, container=%+v, err=%v", a.State, c, err)
	}
	if _, err := e.Service.Retry(e.Context, execution.Task.ID, "race-retry"); err == nil {
		t.Fatal("active task allowed retry")
	}
	if _, err := e.Service.Cancel(e.Context, execution.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	if a := testutil.Terminal(t, e, execution.Attempt.ID); a.State != domain.Cancelled {
		t.Fatal(a)
	}
	testutil.OneStart(t, e, execution.Attempt.ID)
}
