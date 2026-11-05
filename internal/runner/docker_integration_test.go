//go:build integration && linux

package runner_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type observedCLI struct {
	runner.Commander
	after  func([]string)
	starts atomic.Int32
}

func (c *observedCLI) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	out, err := c.Commander.Run(ctx, env, args...)
	if err == nil {
		if args[0] == "start" {
			c.starts.Add(1)
		}
		if c.after != nil {
			c.after(args)
		}
	}
	return out, err
}

type tracedRunner struct {
	*runner.Docker
	t *testing.T
}

func (d tracedRunner) EnsureResult(ctx context.Context, e runner.Execution) (runner.Result, error) {
	r, err := d.Docker.EnsureResult(ctx, e)
	if err != nil {
		d.t.Logf("runner failure: %v", err)
	}
	return r, err
}

type resultBarrier struct {
	runner.Lifecycle
	root string
}

func (b resultBarrier) EnsureResult(ctx context.Context, e runner.Execution) (runner.Result, error) {
	r, err := b.Lifecycle.EnsureResult(ctx, e)
	if err == nil {
		barrier(b.root)
	}
	return r, err
}
func barrier(root string) {
	if err := os.WriteFile(filepath.Join(root, "controller-ready"), []byte("ready"), 0600); err != nil {
		panic("cannot publish test barrier")
	}
	select {}
}

// Real River Worker in a separate OS process, killed by the parent at a precise
// control boundary. No runner/container is killed when this controller dies.
func TestDockerControllerProcess(t *testing.T) {
	if os.Getenv("ACP_CONTROLLER_CHILD") != "1" {
		t.Skip("subprocess helper")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(os.Getenv("ACP_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = os.Getenv("ACP_CHILD_SCHEMA")
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	root := os.Getenv("ACP_CHILD_ROOT")
	phase := os.Getenv("ACP_CHILD_PHASE")
	s := &service.Service{Pool: pool, DeploymentID: os.Getenv("ACP_CHILD_DEPLOYMENT")}
	d, err := runner.NewDocker(runner.DockerOptions{DataRoot: root, DeploymentID: s.DeploymentID}, s.GuardExecution)
	if err != nil {
		t.Fatal(err)
	}
	d.CLI = &observedCLI{Commander: d.CLI, after: func(args []string) {
		if args[0] == phase {
			barrier(root)
		}
	}}
	s.Runner = d
	if phase == "collected" {
		s.Runner = resultBarrier{Lifecycle: d, root: root}
	}
	client, err := queue.NewWorkerClient(pool, s, 1, s.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	s.Queue = client
	if err = client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {}
}
func TestDockerControllerCrashRecovery(t *testing.T) {
	for _, phase := range []string{"create", "start", "collected"} {
		t.Run(phase, func(t *testing.T) {
			e, d := testutil.DockerEnv(t)
			scenario := "success"
			if phase == "start" {
				scenario = "wait"
			}
			execution := testutil.SubmitDocker(t, e, scenario, 4)
			log, err := os.Create(filepath.Join(e.Root, "controller.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			child := exec.Command(os.Args[0], "-test.run=^TestDockerControllerProcess$", "-test.v")
			child.Env = append(os.Environ(), "ACP_CONTROLLER_CHILD=1", "ACP_CHILD_SCHEMA="+e.Service.Pool.Config().ConnConfig.RuntimeParams["search_path"], "ACP_CHILD_ROOT="+e.Root, "ACP_CHILD_DEPLOYMENT="+e.Service.DeploymentID, "ACP_CHILD_PHASE="+phase)
			child.Stdout = log
			child.Stderr = log
			if err = child.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if child.ProcessState == nil {
					_ = child.Process.Kill()
					_ = child.Wait()
				}
			})
			testutil.Await(t, func() bool { _, err := os.Stat(filepath.Join(e.Root, "controller-ready")); return err == nil })
			before, err := d.Inspect(e.Context, execution)
			if err != nil || before == nil {
				t.Fatalf("no container at crash: %v", err)
			}
			var resultBefore []byte
			if phase == "collected" {
				resultBefore, err = os.ReadFile(filepath.Join(e.Root, execution.Attempt.ID, "output/result.json"))
				if err != nil {
					t.Fatal(err)
				}
			}
			if err = child.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = child.Wait()
			persisted, err := d.Inspect(e.Context, execution)
			if err != nil || persisted == nil || persisted.ID != before.ID {
				t.Fatal("controller death removed/replaced container")
			}
			// Fault-injection accelerates River's rescue delay after the controller has
			// actually exited. Production still uses 10m timeout / 12m rescue.
			a := testutil.Execution(t, e, execution.Attempt.ID).Attempt
			if _, err = e.Service.Pool.Exec(e.Context, "UPDATE river_job SET state='retryable',scheduled_at=now() WHERE id=$1 AND state='running'", *a.RiverJobID); err != nil {
				t.Fatal(err)
			}
			if _, err = e.Service.Queue.JobRetry(e.Context, *a.RiverJobID); err != nil {
				t.Fatal(err)
			}
			spy := &observedCLI{Commander: d.CLI}
			d.CLI = spy
			e.Start(t, nil)
			finished := testutil.Terminal(t, e, a.ID)
			if phase == "start" {
				if finished.State != domain.TimedOut {
					t.Fatal(finished)
				}
			} else if finished.State != domain.Succeeded {
				t.Fatal(finished)
			}
			expectedStarts := int32(0)
			if phase == "create" {
				expectedStarts = 1
			}
			if spy.starts.Load() != expectedStarts {
				t.Fatal("recovery restarted an already started container")
			}
			testutil.OneStart(t, e, a.ID)
			if phase == "collected" {
				after, err := os.ReadFile(filepath.Join(e.Root, a.ID, "output/result.json"))
				if err != nil || string(after) != string(resultBefore) {
					t.Fatal("persisted result was rewritten")
				}
			}
			job, err := e.Service.Queue.JobGet(e.Context, *a.RiverJobID)
			if err != nil || job.Attempt != 2 || finished.Ordinal != 1 {
				t.Fatalf("redelivery changed business attempt: %v %+v", err, job)
			}
		})
	}
}

func TestDockerConcurrentControllersAndTerminalLaunchGuard(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	execution := testutil.SubmitDocker(t, e, "success", 4)
	e.Service.Runner = tracedRunner{d, t}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- e.Service.ExecuteAttempt(e.Context, execution.Attempt.ID, *execution.Attempt.RiverJobID, func(context.Context, pgx.Tx) error { return nil })
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, runner.ErrLaunchDenied) {
			t.Fatal(err)
		}
	}
	finished := testutil.Terminal(t, e, execution.Attempt.ID)
	if finished.State != domain.Succeeded {
		t.Fatal(finished)
	}
	testutil.OneStart(t, e, finished.ID)
	if err := e.Service.GuardExecution(e.Context, execution, runner.ControlLaunch, func(context.Context, domain.Attempt) error {
		t.Fatal("terminal attempt allowed Docker action")
		return nil
	}); !errors.Is(err, runner.ErrLaunchDenied) {
		t.Fatal("terminal guard failed")
	}
	_ = d
}

func TestDockerGracefulShutdownKeepsRunnerAndItsDeadline(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	execution := testutil.SubmitDocker(t, e, "wait", 3)
	client := e.Start(t, nil)
	testutil.Started(t, e, execution.Attempt.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.StopAndCancel(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := d.Inspect(e.Context, execution)
	if err != nil || c == nil || !c.State.Running {
		t.Fatal("worker shutdown terminated its independent runner")
	}
	current := testutil.Execution(t, e, execution.Attempt.ID)
	if current.Attempt.CancelRequestedAt != nil || current.Attempt.State == domain.Cancelled {
		t.Fatal("shutdown recorded as user cancellation")
	}
	testutil.Await(t, func() bool {
		c, err := d.Inspect(e.Context, execution)
		return err == nil && c != nil && !c.State.Running
	})
	if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	a := testutil.Terminal(t, e, execution.Attempt.ID)
	if a.State != domain.TimedOut {
		t.Fatal(a)
	}
	testutil.OneStart(t, e, a.ID)
}

func TestDockerLostContainerNeverStartsAgain(t *testing.T) {
	e, d := testutil.DockerEnv(t)
	execution := testutil.SubmitDocker(t, e, "wait", 30)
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
	if _, err = d.CLI.Run(e.Context, nil, "rm", "-f", c.ID); err != nil {
		t.Fatal(err)
	}
	// Also cover the launch journal gap before Python's started marker exists.
	if err = os.Remove(filepath.Join(e.Root, execution.Attempt.ID, "output/started.json")); err != nil {
		t.Fatal(err)
	}
	if testutil.Execution(t, e, execution.Attempt.ID).Attempt.LaunchRequestedAt == nil {
		t.Fatal("launch intent was not durable")
	}
	if err = os.Remove(filepath.Join(e.Root, execution.Attempt.ID, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Service.ReconcileAttempts(e.Context, ""); err != nil {
		t.Fatal(err)
	}
	a := testutil.Terminal(t, e, execution.Attempt.ID)
	if a.State != domain.Failed || a.ErrorCategory == nil || *a.ErrorCategory != "execution_lost" {
		t.Fatal(a)
	}
	testutil.OneStart(t, e, a.ID)
	if c, err = d.Inspect(e.Context, execution); err != nil || c != nil {
		t.Fatal("lost execution was recreated")
	}
	if strings.Contains(string(a.Result), `"cost_usd":"0"`) {
		t.Fatal("lost usage reported as zero")
	}
}

type faultEntrypoint struct {
	runner.Commander
	image, source string
	memory        bool
}

func (c faultEntrypoint) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	if args[0] == "create" {
		copyArgs := append([]string(nil), args...)
		index := -1
		for i, value := range copyArgs {
			if value == c.image {
				index = i
			}
			if c.memory && (value == "--memory" || value == "--memory-swap") {
				copyArgs[i+1] = "64m"
			}
		}
		if index < 0 {
			return nil, errors.New("fault injection image missing")
		}
		args = append(copyArgs[:index], "--entrypoint", "python", c.image, "-c", c.source)
	}
	return c.Commander.Run(ctx, env, args...)
}
func TestDockerContainerExitFailureClassification(t *testing.T) {
	cases := []struct {
		name, source, category string
		memory                 bool
	}{
		{"missing report", "pass", "missing_report", false},
		{"invalid JSON", `from pathlib import Path; Path('/output/result.json').write_text('{')`, "protocol_error", false},
		{"oversized result", `from pathlib import Path; Path('/output/result.json').write_bytes(b'x' * (16*1024*1024+1))`, "artifact_limit", false},
		// A bounded OOM fault in a 64 MiB test cgroup, not a host stress test.
		{"OOM", `data=bytearray(256*1024*1024); print(len(data))`, "oom_killed", true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			e, d := testutil.DockerEnv(t)
			execution := testutil.SubmitDocker(t, e, "success", 5)
			d.CLI = faultEntrypoint{Commander: d.CLI, image: execution.Snapshot.RunnerImageID, source: test.source, memory: test.memory}
			e.Start(t, nil)
			a := testutil.Terminal(t, e, execution.Attempt.ID)
			if a.State != domain.Failed || a.ErrorCategory == nil || *a.ErrorCategory != test.category {
				t.Fatalf("wrong exit classification: %+v", a)
			}
		})
	}
}

func TestDockerRejectForeignContainerIdentity(t *testing.T) {
	for _, mismatch := range []string{"fingerprint", "mounts"} {
		t.Run(mismatch, func(t *testing.T) {
			e, d := testutil.DockerEnv(t)
			execution := testutil.SubmitDocker(t, e, "success", 3)
			hash := execution.Task.InputSHA256
			if mismatch == "fingerprint" {
				hash = strings.Repeat("f", 64)
			}
			id, err := d.CLI.Run(e.Context, nil, "create", "--name", "acp-attempt-"+execution.Attempt.ID, "--network", "none",
				"--label", "acp.deployment_id="+d.DeploymentID, "--label", "acp.attempt_id="+execution.Attempt.ID, "--label", "acp.input_sha256="+hash,
				"--label", "acp.runner_image="+execution.Snapshot.RunnerImageID, "--entrypoint", "python", execution.Snapshot.RunnerImageID, "-c", "pass")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.EnsureResult(e.Context, execution); err == nil {
				t.Fatal("foreign container adopted")
			}
			if stopped, err := d.Stop(e.Context, execution); err == nil || stopped {
				t.Fatal("foreign container stopped")
			}
			state, err := d.CLI.Run(e.Context, nil, "container", "inspect", "--format", "{{.State.Status}}", strings.TrimSpace(string(id)))
			if err != nil || strings.TrimSpace(string(state)) != "created" {
				t.Fatal("mismatched container was mutated")
			}
		})
	}
}
