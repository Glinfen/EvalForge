package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
)

func logReconcile(id, message string) { slog.Warn(message, "attempt_id", id) }

// ReconcileAttempts visits at most 100 nonterminal rows of this deployment.
// The caller carries a cursor so a permanently unreachable first page cannot
// starve later attempts. It never schedules or starts a new execution.
func (s *Service) ReconcileAttempts(ctx context.Context, after string) (string, error) {
	lifecycle, ok := s.Runner.(runner.Lifecycle)
	if !ok && s.Harbor == nil {
		return "", errors.New("runner does not support reconciliation")
	}
	rows, err := store.New(s.Pool).ReconcilePage(ctx, s.deployment(), after)
	if err != nil {
		return after, errors.New("reconcile database unavailable")
	}
	next := ""
	if len(rows) == 100 {
		next = rows[len(rows)-1].ID
	}
	visited := after
	for _, row := range rows {
		if ctx.Err() != nil {
			return visited, ctx.Err()
		}
		item, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := s.reconcileOne(item, lifecycle, row); err != nil {
			logReconcile(row.ID, "attempt reconciliation deferred")
		}
		cancel()
		visited = row.ID
	}
	return next, nil
}
func (s *Service) reconcileOne(ctx context.Context, lifecycle runner.Lifecycle, row store.ReconcileRow) error {
	st := store.New(s.Pool)
	a, err := st.Attempt(ctx, row.ID)
	if err != nil {
		return err
	}
	if a.State.Terminal() || a.DeploymentID != s.deployment() {
		return nil
	}
	if a.ProtocolMajor == 2 {
		return s.reconcileV2(ctx, a, row.JobState)
	}
	if lifecycle == nil {
		return errors.New("v1 lifecycle unavailable")
	}
	task, err := st.Task(ctx, a.TaskID)
	if err != nil {
		return err
	}
	e, err := runner.NewExecution(task, a)
	if err != nil {
		return err
	}
	// Out-of-band collection cannot use JobCompleteTx (River permits that only
	// inside Work). Atomically stop further delivery with the public cancel API;
	// existing cancelled/discarded history remains unchanged. Business is truth.
	finish := func(ctx context.Context, tx pgx.Tx) error {
		if a.RiverJobID == nil {
			return nil
		}
		_, err := s.Queue.JobCancelTx(ctx, tx, *a.RiverJobID)
		if errors.Is(err, rivertype.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if a.CancelRequestedAt != nil {
		return s.stopAndFinalize(ctx, e, finish)
	}
	queueEnded := row.JobState == "missing" || row.JobState == "cancelled" || row.JobState == "discarded" || row.JobState == "completed"
	result, ready, recoverErr := lifecycle.Recover(ctx, e)
	if recoverErr != nil {
		var cleanup *runner.CleanupError
		if errors.As(recoverErr, &cleanup) {
			s.markCleanup(ctx, a.ID)
		} else {
			if queueEnded {
				s.markCleanup(ctx, a.ID)
			}
			return recoverErr
		}
	}
	if ready {
		return s.Finalize(ctx, e, result, finish)
	}
	if a.State == domain.CleanupRequired || recoverErr != nil || queueEnded {
		stopped, err := lifecycle.Stop(ctx, e)
		if err != nil || !stopped {
			s.markCleanup(ctx, a.ID)
			return errors.New("reconcile cleanup required")
		}
		// A stop/timeout may have published a valid result. Prefer it over a generic
		// infrastructure failure, but never create or restart a missing container.
		if result, ready, err = lifecycle.Recover(ctx, e); err != nil {
			return err
		}
		if !ready || result.ErrorCategory != nil && *result.ErrorCategory == "missing_report" {
			result = runner.Failure(e, "infrastructure_error")
		}
		return s.Finalize(ctx, e, result, finish)
	}
	return nil
}

func (s *Service) CleanupCompleted(ctx context.Context, after string) (string, error) {
	inventory, ok := s.Runner.(interface {
		Inventory(context.Context, string) ([]runner.ContainerRef, string, error)
	})
	if !ok {
		return "", nil
	}
	lifecycle := s.Runner.(runner.Lifecycle)
	refs, next, err := inventory.Inventory(ctx, after)
	if err != nil {
		return after, err
	}
	visited := after
	for _, ref := range refs {
		if ctx.Err() != nil {
			return visited, ctx.Err()
		}
		visited = ref.ID
		st := store.New(s.Pool)
		a, err := st.Attempt(ctx, ref.AttemptID)
		if err != nil || !a.State.Terminal() || a.DeploymentID != s.deployment() {
			continue
		}
		task, err := st.Task(ctx, a.TaskID)
		if err != nil {
			continue
		}
		e, err := runner.NewExecution(task, a)
		if err != nil {
			continue
		}
		if stopped, err := lifecycle.Stop(ctx, e); err != nil || !stopped {
			logReconcile(a.ID, "completed container stop deferred")
			continue
		}
		if err = lifecycle.Remove(ctx, e); err != nil {
			logReconcile(a.ID, "completed container cleanup deferred")
		} else {
			s.Admission.Release("attempt:" + a.ID)
		}
	}
	return next, nil
}
func (s *Service) RunReconciler(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	after, cleanupAfter := "", ""
	cleanupV2After := ""
	gradeAfter, gradeCleanupAfter := "", ""
	for {
		var err error
		scan, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = s.ReconcileAnalyses(scan)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("analysis recovery scan deferred")
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		err = s.ReconcileAdapterCandidates(scan)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("adapter verification scan deferred", "error", err)
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		err = s.ReconcilePreparations(scan)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("preparation recovery scan deferred")
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		after, err = s.ReconcileAttempts(scan, after)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("reconcile scan deferred")
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		cleanupAfter, err = s.CleanupCompleted(scan, cleanupAfter)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("container cleanup scan deferred")
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		cleanupV2After, err = s.CleanupCompletedV2(scan, cleanupV2After)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("v2 resource cleanup scan deferred")
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		gradeAfter, err = s.ReconcileGrades(scan, gradeAfter)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("grade recovery scan deferred")
		}
		scan, cancel = context.WithTimeout(ctx, 30*time.Second)
		gradeCleanupAfter, err = s.CleanupGrades(scan, gradeCleanupAfter)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("grade cleanup scan deferred")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
