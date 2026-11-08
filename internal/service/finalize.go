package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
)

func (s *Service) ExecuteAttempt(ctx context.Context, attemptID string, jobID int64, complete queue.Complete) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return errors.New("execution database unavailable")
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.LockAttempt(ctx, attemptID)
	if err != nil {
		return errors.New("attempt unavailable")
	}
	if a.State.Terminal() {
		return nil
	}
	ok, fresh := s.Admission.Acquire("attempt:" + a.ID)
	if !ok {
		return queue.AdmissionWait()
	}
	claimed := false
	defer func() {
		if fresh && !claimed {
			s.Admission.Release("attempt:" + a.ID)
		}
	}()
	if a.DeploymentID != s.deployment() {
		return errors.New("execution belongs to another deployment")
	}
	if a.RiverJobID == nil || *a.RiverJobID != jobID {
		return errors.New("queue/attempt identity mismatch")
	}
	task, err := st.Task(ctx, a.TaskID)
	if err != nil {
		return errors.New("task unavailable")
	}
	e, err := runner.NewExecution(task, a)
	if err != nil {
		return errors.New("immutable execution snapshot invalid")
	}
	if a.State == domain.Queued {
		if err = st.MarkRunning(ctx, a.ID); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return errors.New("attempt claim commit failed")
	}
	claimed = true
	if fresh && a.StartedAt == nil {
		var created time.Time
		if err = s.Pool.QueryRow(ctx, `SELECT created_at FROM attempts WHERE id=$1`, a.ID).Scan(&created); err == nil {
			observability.Default.QueueWait.Observe(time.Since(created).Seconds())
		}
	}
	if s.Runner == nil {
		return errors.New("execution runner unavailable")
	}
	if a.CancelRequestedAt != nil {
		return s.stopAndFinalize(ctx, e, complete)
	}
	result, runErr := s.Runner.EnsureResult(ctx, e)
	if runErr != nil {
		// A River shutdown/timeout is not a user cancellation. Read the durable
		// flag using a separate short context before deciding how to finish.
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		current, readErr := store.New(s.Pool).Attempt(check, a.ID)
		cancel()
		if readErr != nil {
			return errors.New("cannot check execution cancellation")
		}
		if current.State.Terminal() {
			s.Admission.Release("attempt:" + current.ID)
			return nil
		}
		if current.CancelRequestedAt != nil {
			return s.stopAndFinalize(ctx, e, complete)
		}
		var cleanup *runner.CleanupError
		if errors.As(runErr, &cleanup) {
			s.markCleanup(ctx, a.ID)
			return errors.New("execution cleanup required")
		}
		var permanent *runner.PermanentError
		if errors.As(runErr, &permanent) {
			result = runner.Failure(e, permanent.Category)
		} else {
			return errors.New("retryable runner infrastructure failure")
		}
	}
	if err = result.Validate(e); err != nil {
		result = runner.Failure(e, "protocol_error")
	}
	return s.Finalize(ctx, e, result, complete)
}

func (s *Service) stopAndFinalize(ctx context.Context, e runner.Execution, complete queue.Complete) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	started := time.Now()
	stopped, err := s.Runner.Stop(cleanup, e)
	observability.Default.StopDuration.Observe(time.Since(started).Seconds())
	if err != nil || !stopped {
		s.markCleanup(ctx, e.Attempt.ID)
		return errors.New("execution cleanup required")
	}
	return s.Finalize(cleanup, e, runner.Cancelled(e), complete)
}

// Finalize owns the business row lock. Both cancel and completion take the
// Attempt lock before the River row, so the committed winner is unambiguous.
// Only call this after the runner has confirmed physical execution stopped.
func (s *Service) Finalize(ctx context.Context, e runner.Execution, result runner.Result, complete queue.Complete) error {
	if err := result.Validate(e); err != nil {
		return fmt.Errorf("invalid execution result")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return errors.New("finalization database unavailable")
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	current, err := st.LockAttempt(ctx, e.Attempt.ID)
	if err != nil {
		return errors.New("finalization attempt unavailable")
	}
	if current.State.Terminal() {
		s.Admission.Release("attempt:" + current.ID)
		return nil
	}
	if current.CancelRequestedAt != nil {
		result.State = domain.Cancelled
		result.Verdict = domain.NotRun
		category := "cancelled"
		result.ErrorCategory = &category
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	artifacts, err := json.Marshal(result.Artifacts)
	if err != nil {
		return err
	}
	if err = st.Finish(ctx, current.ID, result.State, result.Verdict, result.ErrorCategory, raw, artifacts); err != nil {
		return errors.New("business finalization failed")
	}
	if err = complete(ctx, tx); err != nil {
		return errors.New("queue finalization failed")
	}
	if err = tx.Commit(ctx); err != nil {
		return errors.New("finalization commit failed; durable runner result retained")
	}
	var jobID any
	if current.RiverJobID != nil {
		jobID = *current.RiverJobID
	}
	var category any
	if result.ErrorCategory != nil {
		category = *result.ErrorCategory
	}
	slog.Info("attempt finalized", "task_id", e.Task.ID, "attempt_id", current.ID, "job_id", jobID, "resource_id", "acp-attempt-"+current.ID, "state", result.State, "verdict", result.Verdict, "source_kind", result.SourceKind, "duration_ms", result.DurationMS, "error_category", category)
	s.removeCompleted(ctx, e)
	s.Admission.Release("attempt:" + current.ID)
	return nil
}
