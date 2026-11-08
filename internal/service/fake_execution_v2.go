package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
)

// The fake is a pure calculation; claim, stopped-resource proof, result and
// River completion fit one short transaction. Real external execution must use
// the TASK-06 lifecycle and cannot enter this path.
func (s *Service) executeFakeV2(ctx context.Context, id string, jobID int64, complete queue.Complete) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return errors.New("execution database unavailable")
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.LockAttempt(ctx, id)
	if err != nil {
		return errors.New("attempt unavailable")
	}
	if a.ProtocolMajor != 2 || a.DeploymentID != s.deployment() || a.RiverJobID == nil || *a.RiverJobID != jobID {
		return errors.New("v2 queue/attempt identity mismatch")
	}
	if a.State.Terminal() {
		return nil
	}
	run, err := st.ExecutionRunV2(ctx, a)
	if err != nil {
		return errors.New("v2 session unavailable")
	}
	if run.Snapshot.SourceKind != "fake" {
		return errors.New("real v2 executor unavailable")
	}
	cancelled := a.CancelRequestedAt != nil
	if !cancelled {
		if err = s.checkExecutionPreflight(ctx, st, a.TaskID); err != nil {
			return err
		}
	}
	if !cancelled && a.State == domain.Queued {
		if err = st.MarkRunning(ctx, a.ID); err != nil {
			return err
		}
	}
	if !cancelled {
		if err = st.StartFakeSession(ctx, a, run); err != nil {
			return err
		}
	}
	result, err := (runner.FakeV2{}).Result(run, cancelled)
	if err != nil {
		return errors.New("invalid fake execution")
	}
	if err = st.FinishFakeSession(ctx, a, run, result); err != nil {
		return errors.New("v2 finalization failed")
	}
	if err = complete(ctx, tx); err != nil {
		return errors.New("queue finalization failed")
	}
	if err = tx.Commit(ctx); err != nil {
		return errors.New("v2 finalization commit failed")
	}
	return nil
}

type CancelV2Response struct {
	Status int
	Body   AttemptV2View
}

func (s *Service) CancelV2(ctx context.Context, id string) (CancelV2Response, error) {
	id, err := normalizeID(id)
	if err != nil {
		return CancelV2Response{}, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return CancelV2Response{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.LockAttempt(ctx, id)
	if err != nil {
		return CancelV2Response{}, translate(err)
	}
	if a.ProtocolMajor != 2 {
		return CancelV2Response{}, problem(404, "not_found", "resource not found")
	}
	if a.DeploymentID != s.deployment() {
		return CancelV2Response{}, problem(409, "deployment_mismatch", "attempt belongs to another deployment")
	}
	status := 200
	if !a.State.Terminal() {
		run, err := st.ExecutionRunV2(ctx, a)
		if err != nil {
			return CancelV2Response{}, translate(err)
		}
		if a.RiverJobID == nil {
			return CancelV2Response{}, problem(503, "dependency_unavailable", "queue identity unavailable")
		}
		if err = st.RequestCancellation(ctx, a.ID); err != nil {
			return CancelV2Response{}, translate(err)
		}
		if _, err = s.Queue.JobCancelTx(ctx, tx, *a.RiverJobID); err != nil && !errors.Is(err, rivertype.ErrNotFound) && !errors.Is(err, pgx.ErrNoRows) {
			return CancelV2Response{}, translate(err)
		}
		e, _, err := st.ExecutionV2(ctx, a)
		if err != nil {
			return CancelV2Response{}, translate(err)
		}
		// A queued owner without a launch intent has no external creator. Once
		// intent exists, the reconciler must independently confirm physical stop.
		if e.Launch == nil && run.Snapshot.SourceKind == "fake" {
			result, err := (runner.FakeV2{}).Result(run, true)
			if err != nil {
				return CancelV2Response{}, translate(err)
			}
			if err = st.FinishFakeSession(ctx, a, run, result); err != nil {
				return CancelV2Response{}, translate(err)
			}
		}
		a, err = st.Attempt(ctx, a.ID)
		if err != nil {
			return CancelV2Response{}, translate(err)
		}
		status = 202
	}
	view, err := readAttemptV2(ctx, st, a)
	if err != nil {
		return CancelV2Response{}, translate(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return CancelV2Response{}, translate(err)
	}
	return CancelV2Response{Status: status, Body: view}, nil
}
