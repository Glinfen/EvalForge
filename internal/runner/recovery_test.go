package runner

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type reviewCommander func(context.Context, []string, ...string) ([]byte, error)

func (f reviewCommander) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	return f(ctx, env, args...)
}

func TestHarborRecoverDuringPrepare(t *testing.T) {
	run, err := ParseRunV2(fixture(t, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := ExecutionV2{Run: run, Attempt: domain.Attempt{ID: run.AttemptID, DeploymentID: "test", State: domain.Running}}
	launch := &LaunchV2{Deadline: time.Now().Add(time.Minute)}
	operations := []string{}
	h := Harbor{DeploymentID: "test", Guard: func(ctx context.Context, current ExecutionV2, action ControlAction, work func(context.Context, ExecutionV2) (ObservationV2, error)) error {
		if action != ControlRecover {
			t.Fatalf("observer interrupted creation with %s", action)
		}
		current.Launch = launch
		_, err := work(ctx, current)
		return err
	}, Control: func(_ context.Context, raw []byte) ([]byte, error) {
		var request struct{ Action string }
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		operations = append(operations, request.Action)
		return []byte(`{"state":"absent","resources":[],"unresolved":[]}`), nil
	}}
	if _, ready, err := h.Recover(context.Background(), e); err != nil || ready {
		t.Fatalf("launch should remain in progress: ready=%v err=%v", ready, err)
	}
	// A replacement worker has no authority to repeat a committed launch.
	if _, err := h.EnsureResult(context.Background(), e); !errors.As(err, new(*CleanupError)) {
		t.Fatalf("lost creator should require cleanup: %v", err)
	}
	if len(operations) != 2 || operations[0] != "inspect" || operations[1] != "inspect" {
		t.Fatal("unexpected controller operations", operations)
	}
}

func TestHarborInspectionPending(t *testing.T) {
	run, err := ParseRunV2(fixture(t, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expired := range []bool{false, true} {
		e := ExecutionV2{Run: run, Attempt: domain.Attempt{ID: run.AttemptID, DeploymentID: "test", State: domain.Running},
			Launch: &LaunchV2{Deadline: time.Now().Add(time.Minute)}}
		if expired {
			e.Launch.Deadline = time.Now().Add(-time.Second)
		}
		stops := 0
		h := Harbor{DeploymentID: "test", Guard: func(ctx context.Context, e ExecutionV2, action ControlAction, work func(context.Context, ExecutionV2) (ObservationV2, error)) error {
			if action == ControlStop {
				stops++
			}
			_, err := work(ctx, e)
			return err
		}, Control: func(context.Context, []byte) ([]byte, error) { return nil, &CleanupError{} }}
		_, ready, err := h.Recover(context.Background(), e)
		if ready || expired != (stops == 1) || expired != errors.As(err, new(*CleanupError)) {
			t.Fatalf("expired=%v stops=%d ready=%v err=%v", expired, stops, ready, err)
		}
	}
}

// Deterministically schedules a concurrent launch after Docker has captured a
// missing-container response, but before Recover reads the durable launch marker.
// No Docker daemon, database, subprocess, or model is called by this test.
func TestDockerRecoverMissingInspectRacesWithLaunch(t *testing.T) {
	e := execution(t, "success")
	d := testDocker(t, t.TempDir())
	c := Container{ID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Name: "/" + containerName(e), Image: e.Snapshot.RunnerImageID,
		Labels: map[string]string{"acp.deployment_id": d.DeploymentID, "acp.attempt_id": e.Attempt.ID, "acp.input_sha256": e.Task.InputSHA256, "acp.runner_image": e.Snapshot.RunnerImageID}}
	for _, part := range []string{"input", "workspace", "output"} {
		c.Mounts = append(c.Mounts, struct {
			Type, Source, Destination string
			RW                        bool
		}{"bind", d.host(e, part), "/" + part, part != "input"})
	}
	c.State.Running, c.State.Status = true, "running"
	guarded := false
	d.Guard = func(ctx context.Context, e Execution, action ControlAction, work func(context.Context, domain.Attempt) error) error {
		if action != ControlRecover {
			t.Fatalf("unexpected recovery action: %s", action)
		}
		guarded = true
		defer func() { guarded = false }()
		return work(ctx, e.Attempt)
	}
	firstInspect := true
	rechecked := false
	d.CLI = reviewCommander(func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if args[0] == "image" {
			return []byte(e.Snapshot.RunnerImageID), nil
		}
		if firstInspect {
			firstInspect = false
			// This is a launch by the other controller, after the first inspection
			// observed absence. Its atomic journal is now visible to this reader.
			if err := d.mark(e, "launch", ""); err != nil {
				t.Fatal(err)
			}
			return nil, ErrContainerMissing
		}
		if !rechecked {
			if !guarded {
				t.Fatal("container recheck must exclude concurrent create/start")
			}
			rechecked = true
		}
		return json.Marshal(c)
	})
	result, ready, err := d.Recover(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.Inspect(context.Background(), e)
	if err != nil || current == nil || !current.State.Running {
		t.Fatalf("expected the concurrent launch to be running: %v", err)
	}
	if ready {
		t.Fatalf("Recover returned a terminal result while container is running: state=%s category=%v", result.State, result.ErrorCategory)
	}
}

func TestDockerRecoverMissingUsesFreshLaunchIntent(t *testing.T) {
	e := execution(t, "success")
	d := testDocker(t, t.TempDir())
	// The reconciler's snapshot predates the durable intent; all local launch
	// files are absent. Only the row reread inside the control guard knows it.
	current := e.Attempt
	now := time.Now()
	current.LaunchRequestedAt = &now
	d.Guard = func(ctx context.Context, _ Execution, action ControlAction, work func(context.Context, domain.Attempt) error) error {
		if action != ControlRecover {
			t.Fatal(action)
		}
		return work(ctx, current)
	}
	d.CLI = reviewCommander(func(context.Context, []string, ...string) ([]byte, error) { return nil, ErrContainerMissing })
	r, ready, err := d.Recover(context.Background(), e)
	if err != nil || !ready || r.ErrorCategory == nil || *r.ErrorCategory != "execution_lost" {
		t.Fatalf("missing execution not recovered: %+v %v %v", r, ready, err)
	}
	seal, err := d.journal(e, "stop")
	if err != nil || seal == nil {
		t.Fatal("terminal recovery did not prevent later launch")
	}
}
