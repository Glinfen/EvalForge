package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CreateAttempt requires a caller-owned transaction; task row lock serializes
// ordinal allocation and the partial unique index is the final concurrency guard.
func CreateAttempt(ctx context.Context, tx pgx.Tx, taskID string, deployment ...string) (domain.Attempt, error) {
	var major int
	if err := tx.QueryRow(ctx, `SELECT protocol_major FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&major); err != nil {
		return domain.Attempt{}, err
	}
	a := domain.Attempt{ID: uuid.NewString(), TaskID: taskID, State: domain.Queued, Verdict: domain.NotRun}
	a.ProtocolMajor = major
	a.DeploymentID = "mvp"
	if len(deployment) > 0 {
		a.DeploymentID = deployment[0]
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM attempts WHERE task_id=$1 AND state IN ('queued','running','cancelling','cleanup_required'))`, taskID).Scan(&active); err != nil {
		return a, err
	}
	if active {
		return a, ErrConflict
	}
	err := tx.QueryRow(ctx, `INSERT INTO attempts(id,task_id,ordinal,deployment_id,protocol_major) SELECT $1,$2,COALESCE(max(ordinal),0)+1,$3,$4 FROM attempts WHERE task_id=$2 RETURNING ordinal`, a.ID, taskID, a.DeploymentID, major).Scan(&a.Ordinal)
	return a, err
}
func (s *Store) Attempt(ctx context.Context, id string) (domain.Attempt, error) {
	return scanAttempt(s.db.QueryRow(ctx, `SELECT `+attemptColumns+` FROM attempts WHERE id=$1`, id))
}
func (s *Store) MarkRunning(ctx context.Context, id string) error {
	tag, err := s.db.Exec(ctx, `UPDATE attempts SET state='running',started_at=COALESCE(started_at,now()) WHERE id=$1 AND state='queued' AND cancel_requested_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrState
	}
	return nil
}
func (s *Store) RequestCancellation(ctx context.Context, id string) error {
	tag, err := s.db.Exec(ctx, `UPDATE attempts SET state=CASE WHEN state='cleanup_required' THEN state ELSE 'cancelling' END,cancel_requested_at=COALESCE(cancel_requested_at,now()) WHERE id=$1 AND state IN ('queued','running','cancelling','cleanup_required')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrState
	}
	return nil
}
func (s *Store) MarkCleanupRequired(ctx context.Context, id string) error {
	tag, err := s.db.Exec(ctx, `UPDATE attempts SET state='cleanup_required' WHERE id=$1 AND state IN ('running','cancelling','cleanup_required')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrState
	}
	return nil
}

// Finish only accepts terminal results; cancellation and terminal immutability
// are checked again in SQL. Callers must first confirm execution has stopped.
func (s *Store) Finish(ctx context.Context, id string, state domain.State, verdict domain.Verdict, category *string, result, artifacts json.RawMessage) error {
	if !state.Terminal() {
		return ErrState
	}
	tag, err := s.db.Exec(ctx, `UPDATE attempts SET state=$2,verdict=$3,error_category=$4,result_json=$5,artifact_manifest=$6,finished_at=now() WHERE id=$1 AND state IN ('queued','running','cancelling','cleanup_required') AND (cancel_requested_at IS NULL OR $2='cancelled')`, id, state, verdict, category, result, artifacts)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrState
	}
	return nil
}
