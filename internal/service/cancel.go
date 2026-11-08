package service

import (
	"context"
	"encoding/json"
	"errors"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
)

type CancelResponse struct {
	Status     int
	Attempt    domain.Attempt
	SourceKind string
}

func (s *Service) Cancel(ctx context.Context, attemptID string) (CancelResponse, error) {
	id, err := normalizeID(attemptID)
	if err != nil {
		return CancelResponse{}, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return CancelResponse{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.LockAttempt(ctx, id)
	if err != nil {
		return CancelResponse{}, translate(err)
	}
	if a.ProtocolMajor == 2 {
		return CancelResponse{}, problem(404, "not_found", "resource not found")
	}
	task, err := st.Task(ctx, a.TaskID)
	if err != nil {
		return CancelResponse{}, translate(err)
	}
	var snap domain.Snapshot
	if err = json.Unmarshal(task.InputSnapshot, &snap); err != nil {
		return CancelResponse{}, translate(err)
	}
	if a.State.Terminal() {
		return CancelResponse{Status: 200, Attempt: a, SourceKind: snap.SourceKind}, nil
	}
	if a.RiverJobID == nil {
		return CancelResponse{}, problem(503, "dependency_unavailable", "attempt has no queue delivery")
	}
	queued := a.State == domain.Queued
	if err = st.RequestCancellation(ctx, id); err != nil {
		return CancelResponse{}, translate(err)
	}
	// River history may already have been pruned. The business cancellation
	// must still commit; other queue/database failures must still roll back.
	if _, err = s.Queue.JobCancelTx(ctx, tx, *a.RiverJobID); err != nil && !errors.Is(err, rivertype.ErrNotFound) && !errors.Is(err, pgx.ErrNoRows) {
		return CancelResponse{}, translate(err)
	}
	if queued {
		if err = st.Finish(ctx, id, domain.Cancelled, domain.NotRun, nil, nil, nil); err != nil {
			return CancelResponse{}, translate(err)
		}
	}
	a, err = st.Attempt(ctx, id)
	if err != nil {
		return CancelResponse{}, translate(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return CancelResponse{}, translate(err)
	}
	return CancelResponse{Status: 202, Attempt: a, SourceKind: snap.SourceKind}, nil
}
