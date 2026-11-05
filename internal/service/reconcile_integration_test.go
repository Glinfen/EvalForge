//go:build integration && linux

package service_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
)

type brokenStopCLI struct {
	runner.Commander
	fail atomic.Bool
}

func (c *brokenStopCLI) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	if c.fail.Load() && (args[0] == "stop" || args[0] == "kill") {
		return nil, errors.New("injected control failure")
	}
	return c.Commander.Run(ctx, env, args...)
}

func TestDockerCancellationAndCleanupRecovery(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	execution := testutil.SubmitDocker(t, e, "wait", 30)
	fault := &brokenStopCLI{Commander: d.CLI}
	fault.fail.Store(true)
	d.CLI = fault
	e.Start(t, nil)
	testutil.Started(t, e, execution.Attempt.ID)
	c, err := d.Inspect(e.Context, execution)
	if err != nil || c == nil {
		t.Fatal(err)
	}
	// A real additional child keeps writing while alive. Cancellation must stop
	// this process too, not just cancel the Go context or the main agent process.
	heartbeat := filepath.Join(e.Root, execution.Attempt.ID, "output/heartbeat")
	child := `import time
from pathlib import Path
while True:
    Path('/output/heartbeat').write_text(str(time.monotonic_ns()))
    time.sleep(0.05)
`
	if _, err = d.CLI.Run(e.Context, nil, "exec", "-d", c.ID, "python", "-c", child); err != nil {
		t.Fatal(err)
	}
	testutil.Await(t, func() bool { _, err := os.Stat(heartbeat); return err == nil })
	response, err := e.Service.Cancel(e.Context, execution.Attempt.ID)
	if err != nil || response.Attempt.State != domain.Cancelling {
		t.Fatalf("cancel did not persist: %v %+v", err, response)
	}
	testutil.Await(t, func() bool {
		a, err := store.New(e.Service.Pool).Attempt(e.Context, execution.Attempt.ID)
		return err == nil && a.State == domain.CleanupRequired
	})
	c, err = d.Inspect(e.Context, execution)
	if err != nil || c == nil || !c.State.Running {
		t.Fatal("failed stop did not leave observable live container")
	}
	if _, err = e.Service.Retry(e.Context, execution.Task.ID, "blocked"); err == nil {
		t.Fatal("cleanup_required allowed rerun")
	}
	again, err := e.Service.Cancel(e.Context, execution.Attempt.ID)
	if err != nil || again.Attempt.State != domain.CleanupRequired {
		t.Fatal("repeat cancel hid cleanup failure")
	}
	fault.fail.Store(false)
	if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	final := testutil.Terminal(t, e, execution.Attempt.ID)
	if final.State != domain.Cancelled || final.CancelRequestedAt == nil {
		t.Fatal(final)
	}
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	after, err := os.ReadFile(heartbeat)
	if err != nil || string(before) != string(after) {
		t.Fatal("container child survived cancellation")
	}
	if c, err = d.Inspect(e.Context, execution); err != nil || c != nil {
		t.Fatal("committed cancellation did not remove stopped container")
	}
	testutil.OneStart(t, e, final.ID)
}

func TestDockerCancelAfterQueueHistoryPruned(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	execution := testutil.SubmitDocker(t, e, "wait", 45)
	client := e.Start(t, nil)
	testutil.Started(t, e, execution.Attempt.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.StopAndCancel(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Queue.JobCancel(e.Context, *execution.Attempt.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Queue.JobDelete(e.Context, *execution.Attempt.RiverJobID); err != nil {
		t.Fatal(err)
	}
	fault := &brokenStopCLI{Commander: d.CLI}
	fault.fail.Store(true)
	d.CLI = fault
	if _, err := e.Service.ReconcileAttempts(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	a, err := store.New(e.Service.Pool).Attempt(e.Context, execution.Attempt.ID)
	if err != nil || a.State != domain.CleanupRequired || a.CancelRequestedAt != nil {
		t.Fatal("expected abandoned execution awaiting cleanup", a, err)
	}
	response, err := e.Service.Cancel(e.Context, a.ID)
	if err != nil || response.Status != 202 || response.Attempt.State != domain.CleanupRequired || response.Attempt.CancelRequestedAt == nil {
		t.Fatal("missing queue history lost cancellation", response, err)
	}
	if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	a, err = store.New(e.Service.Pool).Attempt(e.Context, a.ID)
	if err != nil || a.State != domain.CleanupRequired || a.CancelRequestedAt == nil {
		t.Fatal("failed stop must retain cancellation and active state", a, err)
	}
	if c, err := d.Inspect(e.Context, execution); err != nil || c == nil || !c.State.Running {
		t.Fatal("test must retain a live container until stop succeeds", c, err)
	}
	if _, err = e.Service.Retry(e.Context, execution.Task.ID, "blocked"); err == nil {
		t.Fatal("cleanup_required allowed retry")
	}
	fault.fail.Store(false)
	if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	final := testutil.Terminal(t, e, a.ID)
	if final.State != domain.Cancelled || final.CancelRequestedAt == nil {
		t.Fatal("reconciliation did not finish the durable cancellation", final)
	}
	if c, err := d.Inspect(e.Context, execution); err != nil || c != nil {
		t.Fatal("cancelled container remains", c, err)
	}
	testutil.OneStart(t, e, a.ID)
}

type completionGate struct {
	runner.Lifecycle
	ready   chan struct{}
	release chan struct{}
}

func (g completionGate) EnsureResult(ctx context.Context, e runner.Execution) (runner.Result, error) {
	r, err := g.Lifecycle.EnsureResult(ctx, e)
	close(g.ready)
	<-g.release
	return r, err
}
func TestDockerCancellationWinsResultCommitRace(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	gate := completionGate{Lifecycle: d, ready: make(chan struct{}), release: make(chan struct{})}
	e.Service.Runner = gate
	released := false
	defer func() {
		if !released {
			close(gate.release)
		}
	}()
	execution := testutil.SubmitDocker(t, e, "success", 4)
	e.Start(t, nil)
	select {
	case <-gate.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("result barrier timed out")
	}
	c, err := d.Inspect(e.Context, execution)
	if err != nil || c == nil || c.State.Running {
		t.Fatal("result collected before real container exit")
	}
	if err = d.Remove(e.Context, execution); err == nil {
		t.Fatal("container removed before business commit")
	}
	if _, err = e.Service.Cancel(e.Context, execution.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	released = true
	a := testutil.Terminal(t, e, execution.Attempt.ID)
	if a.State != domain.Cancelled {
		t.Fatal("late success overwrote committed cancellation")
	}
	testutil.OneStart(t, e, a.ID)
}

type failedStartCLI struct {
	runner.Commander
	attempted atomic.Bool
}

func (c *failedStartCLI) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	if args[0] == "start" {
		c.attempted.Store(true)
		return nil, errors.New("injected start failure")
	}
	return c.Commander.Run(ctx, env, args...)
}

func TestDockerReconcileHardDeadlineAndQueueAbandonment(t *testing.T) {
	t.Run("queue abandoned with created container", func(t *testing.T) {
		e, d := testutil.DockerEnv(t)
		execution := testutil.SubmitDocker(t, e, "success", 30)
		fault := &failedStartCLI{Commander: d.CLI}
		d.CLI = fault
		client := e.Start(t, nil)
		testutil.Await(t, fault.attempted.Load)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.StopAndCancel(ctx); err != nil {
			t.Fatal(err)
		}
		c, err := d.Inspect(e.Context, execution)
		if err != nil || c == nil || c.State.Status != "created" {
			t.Fatal("expected never-started container after start failure")
		}
		if _, err = e.Service.Queue.JobCancel(e.Context, *execution.Attempt.RiverJobID); err != nil {
			t.Fatal(err)
		}
		if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
			t.Fatal(err)
		}
		a := testutil.Terminal(t, e, execution.Attempt.ID)
		if a.State != domain.Failed || a.CancelRequestedAt != nil || a.ErrorCategory == nil || *a.ErrorCategory != "infrastructure_error" {
			t.Fatal("never-started container blocked infrastructure finalization")
		}
		if c, err = d.Inspect(e.Context, execution); err != nil || c != nil {
			t.Fatal("abandoned created container survived")
		}
		_, err = os.Stat(filepath.Join(e.Root, a.ID, "workspace/.patchloop/fake-starts.log"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal("reconciler started an abandoned Agent")
		}
	})
	t.Run("queue abandoned while running", func(t *testing.T) {
		e, d := testutil.DockerEnv(t)
		execution := testutil.SubmitDocker(t, e, "wait", 30)
		e.Start(t, nil)
		testutil.Started(t, e, execution.Attempt.ID)
		if _, err := e.Service.Queue.JobCancel(e.Context, *execution.Attempt.RiverJobID); err != nil {
			t.Fatal(err)
		}
		testutil.Await(t, func() bool {
			job, err := e.Service.Queue.JobGet(e.Context, *execution.Attempt.RiverJobID)
			return err == nil && string(job.State) == "cancelled"
		})
		if _, err := e.Service.ReconcileAttempts(e.Context, ""); err != nil {
			t.Fatal(err)
		}
		a := testutil.Terminal(t, e, execution.Attempt.ID)
		if a.State != domain.Failed || a.CancelRequestedAt != nil || a.ErrorCategory == nil || *a.ErrorCategory != "infrastructure_error" {
			t.Fatal("queue abandonment was not classified as infrastructure failure")
		}
		if c, err := d.Inspect(e.Context, execution); err != nil || c != nil {
			t.Fatal("abandoned running container survived")
		}
	})
	t.Run("hard deadline", func(t *testing.T) {
		e, d := testutil.DockerEnv(t)
		execution := testutil.SubmitDocker(t, e, "wait", 2)
		client := e.Start(t, nil)
		testutil.Started(t, e, execution.Attempt.ID)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.StopAndCancel(ctx); err != nil {
			t.Fatal(err)
		}
		c, err := d.Inspect(e.Context, execution)
		if err != nil || c == nil {
			t.Fatal(err)
		}
		if _, err = d.CLI.Run(e.Context, nil, "pause", c.ID); err != nil {
			t.Fatal(err)
		}
		// Suspending the whole container prevents its Python timer from firing;
		// the controller's persisted hard deadline must still stop it on recovery.
		time.Sleep(4 * time.Second)
		if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
			t.Fatal(err)
		}
		a := testutil.Terminal(t, e, execution.Attempt.ID)
		if a.State != domain.TimedOut || a.ErrorCategory == nil || *a.ErrorCategory != "runner_timeout" {
			t.Fatal(a)
		}
		if c, err = d.Inspect(e.Context, execution); err != nil || c != nil {
			t.Fatal("overdue container survived reconciliation")
		}
		testutil.OneStart(t, e, a.ID)
	})
	t.Run("queue abandoned before claim", func(t *testing.T) {
		e, d := testutil.DockerEnv(t)
		execution := testutil.SubmitDocker(t, e, "success", 3)
		if _, err := e.Service.Queue.JobCancel(e.Context, *execution.Attempt.RiverJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Service.ReconcileAttempts(e.Context, ""); err != nil {
			t.Fatal(err)
		}
		a := testutil.Terminal(t, e, execution.Attempt.ID)
		if a.State != domain.Failed || a.ErrorCategory == nil || *a.ErrorCategory != "infrastructure_error" {
			t.Fatal(a)
		}
		if c, err := d.Inspect(e.Context, execution); err != nil || c != nil {
			t.Fatal("reconciler launched abandoned job")
		}
	})
}

type skipRemove struct{ runner.Lifecycle }

func (skipRemove) Remove(context.Context, runner.Execution) error {
	return errors.New("injected crash after business commit")
}
func TestDockerCleanupAfterCommittedResultAndDeploymentBoundary(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	e.Service.Runner = skipRemove{d}
	execution := testutil.SubmitDocker(t, e, "success", 4)
	client := e.Start(t, nil)
	testutil.Terminal(t, e, execution.Attempt.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := d.Inspect(e.Context, execution)
	if err != nil || c == nil || c.State.Running {
		t.Fatal("expected stopped container left after commit")
	}
	e.Service.Runner = d
	original := e.Service.DeploymentID
	e.Service.DeploymentID = "different-deployment"
	if _, err = e.Service.CleanupCompleted(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	if c, err = d.Inspect(e.Context, execution); err != nil || c == nil {
		t.Fatal("foreign deployment cleanup removed container")
	}
	e.Service.DeploymentID = original
	if _, err = e.Service.CleanupCompleted(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	if c, err = d.Inspect(e.Context, execution); err != nil || c != nil {
		t.Fatal("post-commit cleanup did not recover")
	}
}

func TestReconcileDeploymentScopeAndBoundedCursor(t *testing.T) {
	e, _ := testutil.DockerEnv(t)
	other := *e.Service
	other.DeploymentID = "other-deployment"
	for i := 0; i < 102; i++ {
		r, err := e.Service.Submit(e.Context, "page-"+time.Now().Format("150405.000000000"), e.Input(0))
		if err != nil {
			t.Fatal(err)
		}
		_ = r
	}
	if _, err := other.Submit(e.Context, "foreign", e.Input(0)); err != nil {
		t.Fatal(err)
	}
	first, err := store.New(e.Service.Pool).ReconcilePage(e.Context, e.Service.DeploymentID, "")
	if err != nil || len(first) != 100 {
		t.Fatalf("scan is not bounded: %d %v", len(first), err)
	}
	second, err := store.New(e.Service.Pool).ReconcilePage(e.Context, e.Service.DeploymentID, first[len(first)-1].ID)
	if err != nil || len(second) != 2 {
		t.Fatal("cursor skipped or repeated rows")
	}
	for _, row := range first {
		if row.ID == second[0].ID || row.ID == second[1].ID {
			t.Fatal("page repeated row")
		}
	}
}
