package service

import (
	"context"
	"errors"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
)

// Short control operations share the existing row lock with Cancel/Finalize.
// Execution waits never hold a database lock. No lease or separate lock service.
func (s *Service) GuardExecution(ctx context.Context, e runner.Execution, action runner.ControlAction, work func(context.Context, domain.Attempt) error) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return errors.New("control database unavailable")
	}
	defer tx.Rollback(context.Background())
	a, err := store.New(tx).LockAttempt(ctx, e.Attempt.ID)
	if err != nil {
		return errors.New("control attempt unavailable")
	}
	if a.DeploymentID != s.deployment() || a.TaskID != e.Task.ID {
		return errors.New("control identity mismatch")
	}
	validate := func() error {
		switch action {
		case runner.ControlLaunch, runner.ControlStart:
			if a.State != domain.Running || a.CancelRequestedAt != nil {
				return runner.ErrLaunchDenied
			}
		case runner.ControlRemove:
			if !a.State.Terminal() {
				return errors.New("cannot remove container before business commit")
			}
		case runner.ControlStop, runner.ControlRecover:
		default:
			return errors.New("invalid control action")
		}
		return nil
	}
	if err = validate(); err != nil {
		return err
	}
	if action == runner.ControlStart && a.LaunchRequestedAt == nil {
		// Commit intent BEFORE any start RPC. A killed controller or lost local
		// journal can never erase the evidence that execution may have started.
		if _, err = tx.Exec(ctx, "UPDATE attempts SET launch_requested_at=now() WHERE id=$1", a.ID); err != nil {
			return errors.New("cannot persist launch intent")
		}
		if err = tx.Commit(ctx); err != nil {
			return errors.New("launch intent commit unavailable")
		}
		tx, err = s.Pool.Begin(ctx)
		if err != nil {
			return errors.New("control database unavailable")
		}
		defer tx.Rollback(context.Background())
		a, err = store.New(tx).LockAttempt(ctx, e.Attempt.ID)
		if err != nil {
			return errors.New("control attempt unavailable")
		}
		if err = validate(); err != nil {
			return err
		}
	}
	// Recheck state after the intent commit, then hold the row lock across the
	// short control RPC. No execution wait holds a database lock.
	return work(ctx, a)
}

func (s *Service) removeCompleted(ctx context.Context, e runner.Execution) {
	if lifecycle, ok := s.Runner.(runner.Lifecycle); ok {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := lifecycle.Remove(cleanup, e); err != nil {
			logReconcile(e.Attempt.ID, "container cleanup deferred")
		}
	}
}
func (s *Service) markCleanup(ctx context.Context, id string) {
	s.Admission.MarkCleanup("attempt:" + id)
	update, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := store.New(s.Pool).MarkCleanupRequired(update, id); err != nil {
		logReconcile(id, "cleanup state update deferred")
	}
}
