//go:build integration

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type executionReadinessV2 struct{}

func (executionReadinessV2) HasCredential(string) bool { return false }
func (executionReadinessV2) CheckResources(context.Context, []string) (string, []string) {
	return "ready", nil
}

type executionEnvV2 struct {
	s       *service.Service
	ctx     context.Context
	e       runner.ExecutionV2
	catalog domain.CatalogRegistration
}

func newExecutionEnvV2(t *testing.T, configure ...func(*domain.CatalogRegistration)) *executionEnvV2 {
	t.Helper()
	base := testutil.New(t)
	s, ctx := base.Service, base.Context
	raw, err := os.ReadFile("../../testdata/vnext/catalog/fake.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog domain.CatalogRegistration
	if err = domain.DecodeStrict(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	catalog.Profiles[0].Config.Budget.AgentMS = 30000
	catalog.Profiles[0].Config.Budget.VerifierMS = 30000
	catalog.Profiles[0].Config.Budget.HardMS = 120000
	for _, fn := range configure {
		fn(&catalog)
	}
	env := &executionEnvV2{s: s, ctx: ctx, catalog: catalog}
	env.register(t)
	if err = s.RefreshReadiness(ctx, executionReadinessV2{}); err != nil {
		t.Fatal(err)
	}
	s.Admission = runner.NewAdmission(1, nil)
	if err = s.Admission.Restore(nil, nil); err != nil {
		t.Fatal(err)
	}
	st := store.New(s.Pool)
	datasets, err := st.DatasetsV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := st.ProfilesV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := service.ExperimentInput{PreflightInput: service.PreflightInput{DatasetVersionID: datasets[0].ID, ProfileIDs: []string{profiles[0].ID}, CaseIDs: []string{"tiny-fix"}}}
	created, err := s.CreateExperiment(ctx, "execution-control", in)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = s.Pool.QueryRow(ctx, `SELECT a.id::text FROM attempts a JOIN experiment_samples m ON m.task_id=a.task_id WHERE m.experiment_id=$1`, created.Body.ExperimentID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	a, err := st.Attempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	env.e, _, err = st.ExecutionV2(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *executionEnvV2) register(t *testing.T) {
	t.Helper()
	tx, err := e.s.Pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = store.New(tx).ImportCatalog(e.ctx, e.catalog); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
}

func (e *executionEnvV2) disable(t *testing.T) {
	t.Helper()
	e.catalog.Profiles[0].Preparation.State = "disabled"
	e.catalog.Profiles[0].Preparation.CheckedAt = time.Now().UTC().Truncate(time.Microsecond)
	e.register(t)
}

func (e *executionEnvV2) claim(t *testing.T) {
	t.Helper()
	if err := store.New(e.s.Pool).MarkRunning(e.ctx, e.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	e.s.Admission.Acquire("attempt:" + e.e.Attempt.ID)
}

func (e *executionEnvV2) current(t *testing.T) runner.ExecutionV2 {
	t.Helper()
	st := store.New(e.s.Pool)
	a, err := st.Attempt(e.ctx, e.e.Attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err := st.ExecutionV2(e.ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	return current
}

func (e *executionEnvV2) another(t *testing.T) runner.ExecutionV2 {
	t.Helper()
	st := store.New(e.s.Pool)
	experiment, err := st.SampleExperiment(e.ctx, e.e.Attempt.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	var input service.ExperimentInput
	if err = json.Unmarshal(experiment.Plan, &input); err != nil {
		t.Fatal(err)
	}
	created, err := e.s.CreateExperiment(e.ctx, "another-owner", input)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT a.id::text FROM attempts a JOIN experiment_samples m ON m.task_id=a.task_id WHERE m.experiment_id=$1`, created.Body.ExperimentID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	a, err := st.Attempt(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err := st.ExecutionV2(e.ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	return current
}

// These tests exercise real PostgreSQL state/transactions. The lifecycle seam
// supplies observations only; no Docker process or model is started.
type controlLifecycleV2 struct {
	ensure  func(context.Context, runner.ExecutionV2) (runner.ResultV2, error)
	recover func(context.Context, runner.ExecutionV2) (runner.ResultV2, bool, error)
	stops   int
}

func (l *controlLifecycleV2) EnsureResult(ctx context.Context, e runner.ExecutionV2) (runner.ResultV2, error) {
	return l.ensure(ctx, e)
}
func (l *controlLifecycleV2) Recover(ctx context.Context, e runner.ExecutionV2) (runner.ResultV2, bool, error) {
	return l.recover(ctx, e)
}
func (l *controlLifecycleV2) Stop(context.Context, runner.ExecutionV2) (bool, error) {
	l.stops++
	return false, &runner.CleanupError{}
}
func (*controlLifecycleV2) Remove(context.Context, runner.ExecutionV2) error { return nil }

func TestV2StopTimestampFollowsConfirmation(t *testing.T) {
	e := newExecutionEnvV2(t)
	e.claim(t)
	if err := store.New(e.s.Pool).RequestCancellation(e.ctx, e.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	var observed time.Time
	stop := func(ctx context.Context, _ runner.ExecutionV2) (runner.ObservationV2, error) {
		time.Sleep(50 * time.Millisecond)
		err := e.s.Pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&observed)
		return runner.ObservationV2{State: "stopped"}, err
	}
	var first time.Time
	for i := 0; i < 2; i++ {
		if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlStop, stop); err != nil {
			t.Fatal(err)
		}
		var requested, stopped time.Time
		err := e.s.Pool.QueryRow(e.ctx, `SELECT a.cancel_requested_at,s.resources_stopped_at FROM attempts a
 JOIN execution_sessions s ON s.owner_kind='attempt' AND s.owner_id=a.id WHERE a.id=$1`, e.e.Attempt.ID).Scan(&requested, &stopped)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if observed.Before(requested) || stopped.Before(observed) {
				t.Fatalf("stop proof out of order: requested=%s observed=%s recorded=%s", requested, observed, stopped)
			}
			t.Logf("cancel to observation %s, cancel to recorded stop %s", observed.Sub(requested), stopped.Sub(requested))
			first = stopped
		} else if !stopped.Equal(first) {
			t.Fatalf("repeated confirmation changed %s to %s", first, stopped)
		}
	}
}

func TestV2ReconcileControllerInterruption(t *testing.T) {
	for _, name := range []string{"shutdown", "wrapped_cancel", "wrapped_deadline", "cleanup_fault"} {
		t.Run(name, func(t *testing.T) {
			e := newExecutionEnvV2(t)
			e.claim(t)
			scan, cancel := context.WithCancel(e.ctx)
			defer cancel()
			l := &controlLifecycleV2{recover: func(context.Context, runner.ExecutionV2) (runner.ResultV2, bool, error) {
				switch name {
				case "shutdown":
					cancel()
					return runner.ResultV2{}, false, scan.Err()
				case "wrapped_cancel":
					return runner.ResultV2{}, false, fmt.Errorf("control: %w", context.Canceled)
				case "wrapped_deadline":
					return runner.ResultV2{}, false, fmt.Errorf("control: %w", context.DeadlineExceeded)
				default:
					return runner.ResultV2{}, false, &runner.CleanupError{}
				}
			}}
			e.s.Harbor = l
			_, _ = e.s.ReconcileAttempts(scan, "")
			current := e.current(t)
			l.recover = func(context.Context, runner.ExecutionV2) (runner.ResultV2, bool, error) {
				return runner.ResultV2{}, false, nil
			}
			if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			wantState, wantStops := domain.Running, 0
			if name == "cleanup_fault" {
				wantState, wantStops = domain.CleanupRequired, 1
			}
			if current.Attempt.State != wantState || current.Attempt.CancelRequestedAt != nil || l.stops != wantStops || e.s.Admission.Count() != 1 {
				t.Fatalf("state=%s cancel=%v stops=%d owners=%d", current.Attempt.State, current.Attempt.CancelRequestedAt, l.stops, e.s.Admission.Count())
			}
		})
	}
}

func TestV2TerminalReservationReconciliation(t *testing.T) {
	for _, name := range []string{"cancelled_before_launch", "orphan_after_terminal", "active_without_resources"} {
		t.Run(name, func(t *testing.T) {
			e := newExecutionEnvV2(t)
			e.claim(t)
			api := &service.Service{Pool: e.s.Pool, Queue: e.s.Queue}
			cancel := func() {
				result, err := api.CancelV2(e.ctx, e.e.Attempt.ID)
				if err != nil || result.Body.State != domain.Cancelled {
					t.Fatalf("cancel: %+v %v", result, err)
				}
			}
			inventory := []string{}
			if name == "orphan_after_terminal" {
				cancel()
				inventory = append(inventory, "attempt:"+e.e.Attempt.ID)
			}
			h := &runner.Harbor{Control: func(context.Context, []byte) ([]byte, error) {
				return json.Marshal(map[string]any{"owners": inventory})
			}}
			if err := e.s.RestoreAdmission(e.ctx, 1, h); err != nil {
				t.Fatal(err)
			}
			if name == "cancelled_before_launch" {
				cancel()
			}
			l := &controlLifecycleV2{recover: func(context.Context, runner.ExecutionV2) (runner.ResultV2, bool, error) {
				return runner.ResultV2{}, false, nil
			}}
			e.s.Harbor = l
			if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.CleanupCompletedV2(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			wantCount := 1
			if name == "cancelled_before_launch" {
				wantCount = 0
			}
			if e.s.Admission.Count() != wantCount || l.stops != 0 {
				t.Fatalf("owners=%d stops=%d", e.s.Admission.Count(), l.stops)
			}
			ok, _ := e.s.Admission.Acquire("attempt:new-owner")
			if ok != (wantCount == 0) {
				t.Fatal("incorrect remaining capacity")
			}
		})
	}
}

func TestV2ExecutionLaunchPreflight(t *testing.T) {
	for _, tt := range []struct {
		name, fault, code string
		action            runner.ControlAction
		launched, fake    bool
	}{
		{name: "queued_external_disabled", fault: "disabled", code: "template_disabled"},
		{name: "queued_fake_disabled", fault: "disabled", code: "template_disabled", fake: true},
		{name: "queued_readiness_expired", fault: "expired", code: "worker_stale"},
		{name: "queued_resources_unavailable", fault: "resources", code: "resources_unavailable"},
		{name: "before_prepare_disabled", fault: "disabled", code: "template_disabled", action: runner.ControlLaunch},
		{name: "before_create_disabled", fault: "disabled", code: "template_disabled", action: runner.ControlLaunch, launched: true},
		{name: "before_start_disabled", fault: "disabled", code: "template_disabled", action: runner.ControlStart, launched: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newExecutionEnvV2(t)
			if tt.action != "" {
				e.claim(t)
			}
			if tt.launched {
				if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlLaunch, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
					return runner.ObservationV2{State: "prepared"}, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := e.current(t)
			switch tt.fault {
			case "disabled":
				e.disable(t)
			case "expired":
				if _, err := e.s.Pool.Exec(e.ctx, `UPDATE deployment_readiness SET checked_at=now()-interval '3 minutes'`); err != nil {
					t.Fatal(err)
				}
			case "resources":
				if _, err := e.s.Pool.Exec(e.ctx, `UPDATE deployment_readiness SET resource_state='not_ready'`); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			var err error
			if tt.action != "" {
				err = e.s.GuardExecutionV2(e.ctx, e.e, tt.action, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
					called = true
					return runner.ObservationV2{State: "prepared"}, nil
				})
			} else {
				if !tt.fake {
					e.s.Harbor = &controlLifecycleV2{ensure: func(context.Context, runner.ExecutionV2) (runner.ResultV2, error) {
						called = true
						return runner.ResultV2{}, errors.New("unexpected launch")
					}}
				}
				err = e.s.ExecuteAttemptV2(e.ctx, e.e.Attempt.ID, *e.e.Attempt.RiverJobID, func(context.Context, pgx.Tx) error { return nil })
			}
			var gate *service.Error
			if !errors.As(err, &gate) || gate.Code != tt.code || called {
				t.Fatalf("gate=%v side_effect=%t", err, called)
			}
			after := e.current(t)
			if after.Attempt.State != before.Attempt.State || after.Run.InputSHA256 != before.Run.InputSHA256 || (after.Launch == nil) != (before.Launch == nil) || before.Launch != nil && *after.Launch != *before.Launch {
				t.Fatal("rejected launch changed frozen execution or attempt state")
			}
			if tt.action == "" && e.s.Admission.Count() != 0 {
				t.Fatal("rejected queued owner consumed capacity")
			}
		})
	}
}

func TestV2RecoveryIgnoresRevokedLaunchReadiness(t *testing.T) {
	e := newExecutionEnvV2(t)
	e.claim(t)
	if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlLaunch, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
		return runner.ObservationV2{State: "prepared"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	before := e.current(t)
	e.disable(t)
	adopted := false
	e.s.Harbor = &controlLifecycleV2{ensure: func(ctx context.Context, current runner.ExecutionV2) (runner.ResultV2, error) {
		err := e.s.GuardExecutionV2(ctx, current, runner.ControlRecover, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
			adopted = true
			return runner.ObservationV2{State: "running"}, nil
		})
		if err != nil {
			return runner.ResultV2{}, err
		}
		return runner.ResultV2{}, context.Canceled
	}}
	if err := e.s.ExecuteAttemptV2(e.ctx, e.e.Attempt.ID, *e.e.Attempt.RiverJobID, func(context.Context, pgx.Tx) error { return nil }); !errors.Is(err, context.Canceled) || !adopted {
		t.Fatalf("existing owner not adopted: %v", err)
	}
	if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlStop, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
		return runner.ObservationV2{State: "stopped"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	result, err := (runner.FakeV2{}).Result(e.e.Run, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.s.FinalizeV2(e.ctx, e.e, result, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	after := e.current(t)
	if after.Attempt.State != domain.Succeeded || *after.Launch != *before.Launch || after.Run.InputSHA256 != before.Run.InputSHA256 || e.s.Admission.Count() != 0 {
		t.Fatal("recovery changed the input/deadline or failed to finalize")
	}
}

func TestV2CollectionInvalidUnicodeFinalizes(t *testing.T) {
	for _, name := range []string{"event", "node"} {
		t.Run(name, func(t *testing.T) {
			e := newExecutionEnvV2(t)
			e.claim(t)
			e.s.Harbor = &controlLifecycleV2{}
			if err := e.s.GuardExecutionV2(e.ctx, e.e, runner.ControlStop, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
				return runner.ObservationV2{State: "stopped"}, nil
			}); err != nil {
				t.Fatal(err)
			}
			root, err := traceingest.OwnerRoot(e.s.DataRoot, "mvp", e.e.Run.Owner)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.MkdirAll(filepath.Join(root, "shared", "snapshots", "test"), 0750); err != nil {
				t.Fatal(err)
			}
			source := "native:nul:epoch-1"
			content := "ordinary output"
			if name == "event" {
				content = "binary\x00output"
			}
			raw, err := domain.CanonicalJSON(map[string]any{"schema": "acp.trace/1", "attempt_id": e.e.Attempt.ID, "source_id": source, "source_seq": 0, "payload": map[string]string{"content": content}})
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			partial, err := domain.CanonicalJSON(map[string]any{"schema": "acp.collection/1", "attempt_id": e.e.Attempt.ID, "guardrail_events": []any{}})
			if err != nil {
				t.Fatal(err)
			}
			role, schema, collectionState := "trace_manifest", "unavailable", "partial"
			if name == "node" {
				role, schema, collectionState = "atif", "ATIF-v1.8", "error"
				partial = []byte(`{"schema_version":"ATIF-v1.8","trajectory_id":"t","session_id":"t","agent":{"name":"fixture","version":"1"},"steps":[{"step_id":1,"source":"agent","message":"","tool_calls":[{"tool_call_id":"bad\u0000id","function_name":"read","arguments":{}}]}]}`)
			}
			candidate := func(role, name string, data []byte) traceingest.Candidate {
				t.Helper()
				path := "shared/snapshots/test/" + name
				if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), data, 0600); err != nil {
					t.Fatal(err)
				}
				id := uuid.NewString()
				return traceingest.Candidate{Artifact: domain.ArtifactV2{ID: id, Owner: e.e.Run.Owner, Role: role, Path: "published/" + id, Size: int64(len(data)), SHA256: domain.SHA256(data), State: "staged", RedactionVersion: "test"}, SourcePath: path, Name: name}
			}
			native, projection := candidate("raw_trace", "events.jsonl", raw), candidate(role, "partial.json", partial)
			m := traceingest.Manifest{Schema: "acp.collection/1", AttemptID: e.e.Attempt.ID, Converter: "test-1", ATIFSchema: schema, NativeDelivery: "terminal", Coverage: "complete", Reasons: []string{}, GuardrailEvents: []json.RawMessage{}, Artifacts: []traceingest.Candidate{native, projection}, TraceArtifactID: projection.Artifact.ID,
				Sources: []domain.TraceSource{{SourceID: source, Identity: source, Path: native.SourcePath, FinalSeq: 0, ByteLength: int64(len(raw)), SHA256: domain.SHA256(raw)}}}
			manifest, err := domain.CanonicalJSON(m)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(root, "shared", "collection.json"), manifest, 0600); err != nil {
				t.Fatal(err)
			}
			result, err := (runner.FakeV2{}).Result(e.e.Run, false)
			if err != nil {
				t.Fatal(err)
			}
			completed := false
			if err = e.s.FinalizeV2(e.ctx, e.e, result, func(context.Context, pgx.Tx) error { completed = true; return nil }); err != nil {
				t.Fatal("permanent collection fault prevented business finalization", err)
			}
			view, err := e.s.AttemptV2(e.ctx, e.e.Attempt.ID)
			if err != nil || !completed || view.State != domain.Succeeded || view.EvaluationState != "succeeded" || view.CollectionState != collectionState || view.TraceCompleteness != "gapped" || e.s.Admission.Count() != 0 || len(view.Artifacts) != 2 {
				t.Fatalf("execution/collection facts or occupancy incorrect: %+v completed=%t owners=%d err=%v", view, completed, e.s.Admission.Count(), err)
			}
			file, err := e.s.ArtifactV2(e.ctx, native.Artifact.ID)
			if err != nil {
				t.Fatal("original evidence must remain published", err)
			}
			file.Close()
		})
	}
}

func TestV2QueuedRecoveryErrorPreservesCapacity(t *testing.T) {
	e := newExecutionEnvV2(t)
	e.claim(t)
	second := e.another(t)
	launched := false
	e.s.Harbor = &controlLifecycleV2{
		recover: func(_ context.Context, current runner.ExecutionV2) (runner.ResultV2, bool, error) {
			if current.Attempt.ID == second.Attempt.ID {
				return runner.ResultV2{}, false, &runner.CleanupError{}
			}
			return runner.ResultV2{}, false, nil
		},
		ensure: func(context.Context, runner.ExecutionV2) (runner.ResultV2, error) {
			launched = true
			return runner.ResultV2{}, context.Canceled
		},
	}
	if _, err := e.s.ReconcileAttempts(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	_ = e.s.ExecuteAttemptV2(e.ctx, second.Attempt.ID, *second.Attempt.RiverJobID, func(context.Context, pgx.Tx) error { return nil })
	a, err := store.New(e.s.Pool).Attempt(e.ctx, second.Attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if launched || a.State != domain.Queued || e.s.Admission.Count() != 1 {
		t.Fatalf("queued inspection consumed/bypassed capacity: launched=%t state=%s owners=%d", launched, a.State, e.s.Admission.Count())
	}
}

func TestV2StoppedScanSettlesMissingResources(t *testing.T) {
	for _, name := range []string{"complete_stop", "partial_inspection", "unresolved_stop", "daemon_error", "active_resource"} {
		t.Run(name, func(t *testing.T) {
			e := newExecutionEnvV2(t)
			e.claim(t)
			other := e.another(t)
			if err := store.New(e.s.Pool).MarkRunning(e.ctx, other.Attempt.ID); err != nil {
				t.Fatal(err)
			}
			resource := func(owner runner.ExecutionV2) runner.ResourceV2 {
				return runner.ResourceV2{Key: "supervisor", Kind: "container", Role: "supervisor", Project: runner.HarborProject(owner.Attempt.DeploymentID, owner.Run.Owner, "supervisor"), Labels: map[string]string{"owner": owner.Attempt.ID}, ID: "observed-" + owner.Attempt.ID, State: "created"}
			}
			for _, owner := range []runner.ExecutionV2{e.e, other} {
				if err := e.s.GuardExecutionV2(e.ctx, owner, runner.ControlLaunch, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
					return runner.ObservationV2{State: "created", Resources: []runner.ResourceV2{resource(owner)}}, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			action := runner.ControlStop
			if name == "partial_inspection" {
				action = runner.ControlRecover
			}
			err := e.s.GuardExecutionV2(e.ctx, e.e, action, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
				o := runner.ObservationV2{State: "stopped"}
				switch name {
				case "unresolved_stop":
					o.Unresolved = []string{"agent.create"}
				case "daemon_error":
					return o, &runner.CleanupError{}
				case "active_resource":
					o.Resources = []runner.ResourceV2{resource(e.e)}
				}
				return o, nil
			})
			wantError := name != "complete_stop" && name != "partial_inspection"
			if (err != nil) != wantError {
				t.Fatalf("unexpected stop result: %v", err)
			}
			var state, actualID, otherState string
			var confirmed bool
			if err = e.s.Pool.QueryRow(e.ctx, `SELECT r.state,r.actual_id,s.resources_stopped_at IS NOT NULL FROM execution_resources r JOIN execution_sessions s USING(owner_kind,owner_id) WHERE r.owner_id=$1`, e.e.Attempt.ID).Scan(&state, &actualID, &confirmed); err != nil {
				t.Fatal(err)
			}
			if err = e.s.Pool.QueryRow(e.ctx, `SELECT state FROM execution_resources WHERE owner_id=$1`, other.Attempt.ID).Scan(&otherState); err != nil {
				t.Fatal(err)
			}
			wantState := "created"
			if name == "complete_stop" {
				wantState = "stopped"
			}
			if state != wantState || actualID != resource(e.e).ID || otherState != "created" || confirmed != (name == "complete_stop") {
				t.Fatalf("state=%s id=%s other=%s confirmed=%t", state, actualID, otherState, confirmed)
			}
			if confirmed {
				e.s.Harbor = &controlLifecycleV2{}
				result, err := (runner.FakeV2{}).Result(e.e.Run, false)
				if err != nil {
					t.Fatal(err)
				}
				if err = e.s.FinalizeV2(e.ctx, e.e, result, func(context.Context, pgx.Tx) error { return nil }); err != nil {
					t.Fatal(err)
				}
				if e.current(t).Attempt.State != domain.Succeeded || e.s.Admission.Count() != 0 {
					t.Fatal("confirmed missing resource prevented terminal/capacity release")
				}
			}
		})
	}
}
