package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
)

func (s *Store) ExecutionV2(ctx context.Context, a domain.Attempt) (runner.ExecutionV2, bool, error) {
	e := runner.ExecutionV2{Attempt: a}
	var err error
	e.Run, err = s.ExecutionRunV2(ctx, a)
	if err != nil {
		return e, false, err
	}
	var started, deadline, seal *time.Time
	err = s.db.QueryRow(ctx, `SELECT launch_requested_at,deadline,stop_requested_at FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=$1`, a.ID).Scan(&started, &deadline, &seal)
	if started != nil && deadline != nil {
		e.Launch = &runner.LaunchV2{ProtocolVersion: domain.ProtocolV2, Owner: e.Run.Owner, InputSHA256: e.Run.InputSHA256, StartedAt: started.UTC(), Deadline: deadline.UTC()}
		if err == nil {
			err = e.Launch.Validate(e.Run)
		}
	}
	e.Sealed = seal != nil
	return e, e.Sealed, err
}

// Caller holds the attempt lock. The transaction must commit before a file or
// Docker request is issued; retrying this never extends either timestamp.
func (s *Store) FixLaunchV2(ctx context.Context, e runner.ExecutionV2) error {
	_, err := s.db.Exec(ctx, `WITH launch_clock AS MATERIALIZED (SELECT clock_timestamp() AS started_at)
 UPDATE execution_sessions SET launch_requested_at=COALESCE(launch_requested_at,launch_clock.started_at),deadline=COALESCE(deadline,launch_clock.started_at+$2::bigint*interval '1 millisecond') FROM launch_clock WHERE owner_kind=$3 AND owner_id=$1 AND stop_requested_at IS NULL`, e.Run.Owner.ID, e.Run.HardMS(), e.Run.Owner.Kind)
	if err != nil {
		return err
	}
	if e.Run.Owner.Kind == "grade" {
		return nil
	}
	// Materialize one wall-clock value after the lock wait, so neither queued
	// time nor time waiting for another controller consumes execution budget.
	_, err = s.db.Exec(ctx, `UPDATE attempts SET launch_requested_at=COALESCE(launch_requested_at,(SELECT launch_requested_at FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=$1)) WHERE id=$1`, e.Attempt.ID)
	return err
}
func (s *Store) SealExecutionV2(ctx context.Context, id string) error {
	return s.SealOwnerV2(ctx, domain.Owner{Kind: "attempt", ID: id})
}
func (s *Store) SealOwnerV2(ctx context.Context, owner domain.Owner) error {
	_, err := s.db.Exec(ctx, `UPDATE execution_sessions SET stop_requested_at=COALESCE(stop_requested_at,now()) WHERE owner_kind=$2 AND owner_id=$1`, owner.ID, owner.Kind)
	return err
}
func (s *Store) ObserveExecutionV2(ctx context.Context, e runner.ExecutionV2, o runner.ObservationV2) error {
	for _, r := range o.Resources {
		if r.Key == "" || r.ID == "" || !domain.OneOf(r.Kind, "container", "network", "volume") || !domain.OneOf(r.Role, "supervisor", "agent", "verifier", "tools") || !domain.OneOf(r.State, "created", "stopped") {
			return errors.New("invalid resource observation")
		}
		labels, _ := json.Marshal(r.Labels)
		tag, err := s.db.Exec(ctx, `INSERT INTO execution_resources(owner_kind,owner_id,resource_key,kind,compose_project,role,expected_labels,actual_id,validated_at,state)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,now(),$9) ON CONFLICT(owner_kind,owner_id,resource_key) DO UPDATE SET actual_id=EXCLUDED.actual_id,validated_at=COALESCE(execution_resources.validated_at,EXCLUDED.validated_at),state=EXCLUDED.state
 WHERE execution_resources.state<>'removed' AND execution_resources.kind=EXCLUDED.kind AND execution_resources.role=EXCLUDED.role AND execution_resources.compose_project=EXCLUDED.compose_project AND execution_resources.expected_labels=EXCLUDED.expected_labels`, e.Run.Owner.Kind, e.Run.Owner.ID, r.Key, r.Kind, r.Project, r.Role, labels, r.ID, r.State)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("resource observation conflicts with frozen identity")
		}
	}
	return nil
}

// The caller holds the attempt lock and has persisted observations in this
// transaction. Only the complete ControlStop scan can settle missing resources;
// a partial inspection, unknown RPC or failed daemon query cannot do so.
func (s *Store) ConfirmStoppedV2(ctx context.Context, id string, o runner.ObservationV2) error {
	return s.ConfirmOwnerStoppedV2(ctx, domain.Owner{Kind: "attempt", ID: id}, o)
}
func (s *Store) ConfirmOwnerStoppedV2(ctx context.Context, owner domain.Owner, o runner.ObservationV2) error {
	if o.State != "stopped" || len(o.Unresolved) != 0 {
		return errors.New("incomplete resource stop proof")
	}
	for _, r := range o.Resources {
		if r.State != "stopped" {
			return errors.New("active resource in stop proof")
		}
	}
	// Present resources were just observed as stopped. Any previously validated
	// created row left over is now absent from the sealed owner's complete scan.
	// Retain its immutable ID/history and record stop; removal stays post-commit.
	_, err := s.db.Exec(ctx, `UPDATE execution_resources SET state='stopped'
 WHERE owner_kind=$2 AND owner_id=$1 AND state='created' AND validated_at IS NOT NULL
 AND EXISTS(SELECT 1 FROM execution_sessions WHERE owner_kind=$2 AND owner_id=$1 AND stop_requested_at IS NOT NULL)`, owner.ID, owner.Kind)
	if err != nil {
		return err
	}
	// The transaction began before the external stop scan. Timestamp its proof
	// when we record it, retaining the first confirmation across later scans.
	tag, err := s.db.Exec(ctx, `UPDATE execution_sessions SET resources_stopped_at=COALESCE(resources_stopped_at,clock_timestamp()) WHERE owner_kind=$2 AND owner_id=$1 AND stop_requested_at IS NOT NULL AND NOT EXISTS(SELECT 1 FROM execution_resources WHERE owner_kind=$2 AND owner_id=$1 AND state NOT IN ('stopped','removed'))`, owner.ID, owner.Kind)
	if err == nil && tag.RowsAffected() != 1 {
		err = errors.New("resources not confirmed stopped")
	}
	return err
}
func (s *Store) FinishExecutionV2(ctx context.Context, e runner.ExecutionV2, result runner.ResultV2) error {
	if err := result.Validate(e.Run); err != nil {
		return err
	}
	state := result.AgentExecution.State
	var category *string
	if result.AgentExecution.Error != nil {
		category = &result.AgentExecution.Error.Category
	}
	if e.Attempt.CancelRequestedAt != nil {
		state = domain.Cancelled
		v := "user_cancelled"
		category = &v
	}
	// Preserve actual agent/verifier facts when the cancellation wins the row
	// lock. The business state may be cancelled while a completed grade survives.
	g, err := s.LockGrade(ctx, e.Run.InitialGradeID)
	if err != nil {
		return err
	}
	_, err = s.PublishGrade(ctx, g, result.InitialEvaluation)
	if err != nil {
		return err
	}
	raw, err := domain.CanonicalJSON(result)
	if err != nil {
		return err
	}
	return s.Finish(ctx, e.Attempt.ID, state, domain.NotRun, category, raw, json.RawMessage(`[]`))
}
func gradeCategory(r runner.ResultV2) *string {
	if r.InitialEvaluation.Error != nil {
		return &r.InitialEvaluation.Error.Category
	}
	return nil
}

func (s *Store) AdmissionOwners(ctx context.Context, deployment string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT 'attempt:'||a.id::text FROM attempts a LEFT JOIN execution_sessions s ON s.owner_kind='attempt' AND s.owner_id=a.id WHERE a.deployment_id=$1 AND (a.state IN ('running','cancelling','cleanup_required') OR a.launch_requested_at IS NOT NULL AND a.state='queued' OR s.launch_requested_at IS NOT NULL AND s.resources_stopped_at IS NULL)
 UNION SELECT 'grade:'||s.owner_id::text FROM execution_sessions s JOIN grade_runs g ON g.id=s.owner_id WHERE s.deployment_id=$1 AND s.owner_kind='grade' AND (g.state IN ('running','cleanup_required') OR s.resources_stopped_at IS NULL AND s.launch_requested_at IS NOT NULL)`, deployment)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
