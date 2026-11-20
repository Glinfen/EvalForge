package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func (s *Service) ExecuteAttemptV2(ctx context.Context, id string, jobID int64, complete queue.Complete) error {
	if s.Harbor == nil {
		return s.executeFakeV2(ctx, id, jobID, complete)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.LockAttempt(ctx, id)
	if err != nil {
		return err
	}
	if a.ProtocolMajor != 2 || a.DeploymentID != s.deployment() || a.RiverJobID == nil || *a.RiverJobID != jobID {
		return errors.New("v2 queue identity mismatch")
	}
	if a.State.Terminal() {
		return nil
	}
	e, _, err := st.ExecutionV2(ctx, a)
	if err != nil {
		return err
	}
	if e.Launch == nil && !e.Sealed && a.CancelRequestedAt == nil && a.State != domain.CleanupRequired {
		if err = s.checkExecutionPreflight(ctx, st, a.TaskID); err != nil {
			return err
		}
	}
	if e.Run.Snapshot.SourceKind == "real" && !s.RealRunsEnabled {
		return errors.New("real runs disabled")
	}
	ok, fresh := s.Admission.Acquire("attempt:" + id)
	if !ok {
		return river.JobSnooze(5 * time.Second)
	}
	claimed := false
	defer func() {
		if fresh && !claimed {
			s.Admission.Release("attempt:" + id)
		}
	}()
	if a.State == domain.Queued {
		if err = st.MarkRunning(ctx, id); err != nil {
			return err
		}
		e.Attempt.State = domain.Running
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	claimed = true
	if fresh && a.StartedAt == nil {
		var created time.Time
		if err = s.Pool.QueryRow(ctx, `SELECT created_at FROM attempts WHERE id=$1`, id).Scan(&created); err == nil {
			observability.Default.QueueWait.Observe(time.Since(created).Seconds())
		}
	}
	s.logExecution(ctx, e, "execution admitted")
	if a.CancelRequestedAt != nil || a.State == domain.CleanupRequired {
		return s.stopFinalizeV2(ctx, e, complete)
	}
	result, err := s.Harbor.EnsureResult(ctx, e)
	if err != nil {
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		current, readErr := store.New(s.Pool).Attempt(check, id)
		cancel()
		if readErr == nil && current.State.Terminal() {
			s.Admission.Release("attempt:" + id)
			return nil
		}
		if readErr == nil && current.CancelRequestedAt != nil {
			return s.stopFinalizeV2(ctx, e, complete)
		}
		// Worker shutdown leaves a live supervisor alone. Only its fixed
		// watchdog/reconciler deadline or a durable user flag requests stop.
		var cleanup *runner.CleanupError
		if errors.As(err, &cleanup) {
			s.markCleanup(ctx, id)
		}
		return err
	}
	return s.FinalizeV2(ctx, e, result, complete)
}

// DB intent/seal commit precedes filesystem publication and every Docker RPC.
// Reacquiring the same attempt lock rechecks cancellation in that commit gap.
func (s *Service) GuardExecutionV2(ctx context.Context, e runner.ExecutionV2, action runner.ControlAction, work func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback(context.Background())
		}
	}()
	load := func() (runner.ExecutionV2, bool, error) {
		st := store.New(tx)
		if e.Run.Owner.Kind == "grade" {
			g, err := st.LockGrade(ctx, e.Run.Owner.ID)
			if err != nil {
				return e, false, err
			}
			current, err := st.GradeExecution(ctx, g)
			if err == nil && current.Attempt.DeploymentID != s.deployment() {
				err = errors.New("control deployment mismatch")
			}
			return current, current.Sealed, err
		}
		a, err := st.LockAttempt(ctx, e.Attempt.ID)
		if err != nil {
			return e, false, err
		}
		if a.ProtocolMajor != 2 || a.DeploymentID != s.deployment() || a.TaskID != e.Run.SampleID {
			return e, false, errors.New("control identity mismatch")
		}
		return st.ExecutionV2(ctx, a)
	}
	current, sealed, err := load()
	if err != nil {
		return err
	}
	validate := func() error {
		if current.Run.InputSHA256 != e.Run.InputSHA256 {
			return errors.New("control input mismatch")
		}
		switch action {
		case runner.ControlLaunch, runner.ControlStart:
			if sealed || current.WorkState() != domain.Running || current.CancelRequested() || current.Launch != nil && !time.Now().Before(current.Launch.Deadline) {
				return runner.ErrLaunchDenied
			}
		case runner.ControlRemove:
			if !current.WorkState().Terminal() {
				return errors.New("resource removal requires business commit")
			}
		case runner.ControlStop, runner.ControlRecover:
		default:
			return errors.New("invalid v2 control action")
		}
		return nil
	}
	if err = validate(); err != nil {
		return err
	}
	if current.Run.Owner.Kind == "attempt" && (action == runner.ControlLaunch || action == runner.ControlStart) {
		if err = s.checkExecutionPreflight(ctx, store.New(tx), current.Attempt.TaskID); err != nil {
			return err
		}
	}
	fresh := action == runner.ControlLaunch && current.Launch == nil
	if action == runner.ControlStart && current.Launch == nil {
		return runner.ErrLaunchDenied
	}
	if fresh || action == runner.ControlStop && !sealed {
		st := store.New(tx)
		if fresh {
			err = st.FixLaunchV2(ctx, current)
			if err == nil && current.Run.Owner.Kind == "attempt" && current.Run.Snapshot.SourceKind == "real" {
				var token string
				token, err = s.OperationCredential(current)
				if err == nil {
					err = st.EnrollUsage(ctx, current.Run.Owner, current.Run.Snapshot.Config, token)
				}
			}
		} else {
			err = st.SealOwnerV2(ctx, current.Run.Owner)
		}
		if err != nil {
			return err
		}
		if err = tx.Commit(ctx); err != nil {
			return err
		}
		tx, err = s.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		current, sealed, err = load()
		if err != nil {
			return err
		}
		if err = validate(); err != nil {
			return err
		}
	}
	current.FreshLaunch = fresh
	started := time.Now()
	o, err := work(ctx, current)
	if action == runner.ControlStop {
		observability.Default.StopDuration.Observe(time.Since(started).Seconds())
	}
	if err != nil {
		return err
	}
	st := store.New(tx)
	if err = st.ObserveExecutionV2(ctx, current, o); err != nil {
		return err
	}
	if action == runner.ControlStop && o.State == "stopped" {
		if err = st.ConfirmOwnerStoppedV2(ctx, current.Run.Owner, o); err != nil {
			return err
		}
	}
	if action == runner.ControlRemove && o.State == "removed" {
		_, err = tx.Exec(ctx, `UPDATE execution_resources SET state='removed' WHERE owner_kind=$1 AND owner_id=$2 AND state='stopped'`, current.Run.Owner.Kind, current.Run.Owner.ID)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) FinalizeV2(ctx context.Context, e runner.ExecutionV2, result runner.ResultV2, complete queue.Complete) error {
	if err := result.Validate(e.Run); err != nil {
		return err
	}
	if current, err := store.New(s.Pool).Attempt(ctx, e.Attempt.ID); err != nil {
		return err
	} else if current.State.Terminal() {
		if current.DeploymentID != s.deployment() {
			return errors.New("finalization deployment mismatch")
		}
		s.Admission.Release("attempt:" + current.ID)
		return nil
	}
	// File hashing and event batches happen before the short business transaction.
	// A failed DB commit reuses published hashes and immutable source offsets.
	var collectErr error
	result, collectErr = s.collectEvidence(ctx, e, result)
	if collectErr != nil {
		return collectErr
	}
	result, collectErr = s.prepareInitialGrade(ctx, e, result)
	if collectErr != nil {
		return collectErr
	}
	rule, ruleErr := s.automaticRule(ctx, e)
	if ruleErr != nil {
		var invalid *Error
		if !errors.As(ruleErr, &invalid) || invalid.Status != 422 {
			return ruleErr
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.LockAttempt(ctx, e.Attempt.ID)
	if err != nil {
		return err
	}
	if a.DeploymentID != s.deployment() {
		return errors.New("finalization deployment mismatch")
	}
	if a.State.Terminal() {
		s.Admission.Release("attempt:" + a.ID)
		return nil
	}
	e.Attempt = a
	if err = st.FinishExecutionV2(ctx, e, result); err != nil {
		return err
	}
	if rule != nil {
		if _, err = s.insertGrade(ctx, tx, *rule, "rule", false); err != nil {
			return err
		}
	}
	if ruleErr != nil {
		if err = s.failedAutomaticRule(ctx, tx, e); err != nil {
			return err
		}
	}
	if err = complete(ctx, tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	s.Admission.Release("attempt:" + a.ID)
	category := ""
	if result.InitialEvaluation.Error != nil {
		category = result.InitialEvaluation.Error.Category
	}
	observability.Default.Grades.WithLabelValues(string(result.InitialEvaluation.State), category).Inc()
	observability.Default.ScoresPublished.Add(float64(len(result.InitialEvaluation.Scores)))
	if ruleErr != nil {
		observability.Default.Grades.WithLabelValues("failed", "evidence_insufficient").Inc()
	}
	s.logExecution(ctx, e, "execution finalized")
	if err = s.Harbor.Remove(ctx, e); err != nil {
		logReconcile(a.ID, "v2 resource removal deferred")
	}
	return nil
}
func (s *Service) stopFinalizeV2(ctx context.Context, e runner.ExecutionV2, complete queue.Complete) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(domain.CleanupGraceMS)*time.Millisecond)
	defer cancel()
	if ok, err := s.Harbor.Stop(cleanup, e); err != nil || !ok {
		s.markCleanup(ctx, e.Attempt.ID)
		return &runner.CleanupError{}
	}
	result, ready, err := s.Harbor.Recover(cleanup, e)
	if err != nil || !ready {
		s.markCleanup(ctx, e.Attempt.ID)
		return &runner.CleanupError{}
	}
	return s.FinalizeV2(cleanup, e, result, complete)
}
func (s *Service) cancelQueueV2(e runner.ExecutionV2) queue.Complete {
	return func(ctx context.Context, tx pgx.Tx) error {
		if e.Attempt.RiverJobID == nil {
			return nil
		}
		_, err := s.Queue.JobCancelTx(ctx, tx, *e.Attempt.RiverJobID)
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, rivertype.ErrNotFound) {
			return nil
		}
		return err
	}
}
func (s *Service) reconcileV2(ctx context.Context, a domain.Attempt, jobState string) error {
	if s.Harbor == nil {
		return errors.New("v2 lifecycle unavailable")
	}
	e, _, err := store.New(s.Pool).ExecutionV2(ctx, a)
	if err != nil {
		return err
	}
	finish := s.cancelQueueV2(e)
	if a.CancelRequestedAt != nil || a.State == domain.CleanupRequired {
		return s.stopFinalizeV2(ctx, e, finish)
	}
	r, ready, err := s.Harbor.Recover(ctx, e)
	if err != nil {
		// A controller timeout/shutdown says nothing about the owner's health.
		// In particular, do not persist cleanup through WithoutCancel and turn
		// the next worker's adoption into an unsolicited stop.
		// A queued owner without launch intent has never claimed execution
		// capacity. An inspection failure cannot turn it into an admitted owner.
		var cleanup *runner.CleanupError
		if (a.State != domain.Queued || e.Launch != nil) && ctx.Err() == nil && errors.As(err, &cleanup) {
			s.markCleanup(ctx, a.ID)
		}
		return err
	}
	if ready {
		return s.FinalizeV2(ctx, e, r, finish)
	}
	if domain.OneOf(jobState, "missing", "cancelled", "discarded", "completed") {
		return s.stopFinalizeV2(ctx, e, finish)
	}
	return nil
}
func (s *Service) logExecution(ctx context.Context, e runner.ExecutionV2, message string) {
	var experiment string
	_ = s.Pool.QueryRow(ctx, `SELECT experiment_id::text FROM experiment_samples WHERE task_id=$1`, e.Run.SampleID).Scan(&experiment)
	var jobID any
	if e.Attempt.RiverJobID != nil {
		jobID = *e.Attempt.RiverJobID
	}
	slog.Info(message, "experiment_id", experiment, "sample_id", e.Run.SampleID, "attempt_id", e.Attempt.ID, "grade_id", e.Run.InitialGradeID, "job_id", jobID, "resource_id", runner.HarborProject(e.Attempt.DeploymentID, e.Run.Owner, "supervisor"))
}
