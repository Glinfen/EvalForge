package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
)

func (s *Service) ExecuteGrade(ctx context.Context, id string, jobID int64, complete queue.Complete) error {
	if s.Harbor == nil || s.Admission == nil {
		return errors.New("grade lifecycle unavailable")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	g, err := st.LockGrade(ctx, id)
	if err != nil {
		return err
	}
	if g.State.Terminal() {
		return nil
	}
	e, err := st.GradeExecution(ctx, g)
	if err != nil {
		return err
	}
	var bound int64
	err = tx.QueryRow(ctx, `SELECT river_job_id FROM grade_work WHERE grade_run_id=$1`, id).Scan(&bound)
	if err != nil {
		return err
	}
	if bound != jobID || e.Attempt.DeploymentID != s.deployment() {
		return errors.New("grade queue identity mismatch")
	}
	ok, fresh := s.Admission.Acquire("grade:" + id)
	if !ok {
		return queue.AdmissionWait()
	}
	committed := false
	defer func() {
		if fresh && !committed {
			s.Admission.Release("grade:" + id)
		}
	}()
	if g.State == domain.Queued {
		if err = st.StartGrade(ctx, id); err != nil {
			return err
		}
		g.State = domain.Running
		e.Grade = &g
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	s.logGrade(e, "grade admitted")
	if e.WorkState() == domain.CleanupRequired || e.CancelRequested() {
		return s.stopGrade(ctx, e, complete)
	}
	if e.Run.Grading.NodeMap != nil && e.Launch == nil {
		if err := s.materializeGradeNodes(ctx, e); err != nil {
			return err
		}
	}
	result, err := s.Harbor.EnsureResult(ctx, e)
	if err != nil {
		var cleanup *runner.CleanupError
		if errors.As(err, &cleanup) {
			s.markGradeCleanup(ctx, id)
		}
		return err
	}
	return s.FinalizeGrade(ctx, e, result, complete)
}

func (s *Service) markGradeCleanup(ctx context.Context, id string) {
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	updated, err := s.Pool.Exec(detached, `UPDATE grade_runs SET state='cleanup_required' WHERE id=$1 AND state IN ('queued','running')`, id)
	if err == nil && updated.RowsAffected() > 0 && s.Admission != nil {
		s.Admission.MarkCleanup("grade:" + id)
	}
}

func (s *Service) collectGrade(ctx context.Context, e runner.ExecutionV2, r runner.ResultV2) (runner.ResultV2, error) {
	var stopped bool
	if err := s.Pool.QueryRow(ctx, `SELECT resources_stopped_at IS NOT NULL FROM execution_sessions WHERE owner_kind='grade' AND owner_id=$1`, e.Run.Owner.ID).Scan(&stopped); err != nil {
		return r, err
	}
	if !stopped {
		return r, errors.New("grade publication requires stopped resources")
	}
	root, err := traceingest.OwnerRoot(s.DataRoot, e.Attempt.DeploymentID, e.Run.Owner)
	if err != nil {
		return r, err
	}
	// A killed process may have no manifest. The sealed failure still completes;
	// partial files cannot fabricate verdicts or become unverified evidence.
	hasPages := false
	for i, a := range r.ArtifactManifest {
		if a.Owner != e.Run.Owner {
			continue
		}
		isPages := a.Role == "score_pages" && e.Run.Grading.NodeMap != nil
		if !isPages && (a.Role != "verifier_record" || e.Run.Grading.Mode != "verifier_replay") || isPages && hasPages {
			return r, evidenceInsufficient()
		}
		source := "shared/" + a.ID + ".json"
		a.State = "published"
		if err = artifacts.Publish(root, source, a); err != nil {
			return r, err
		}
		if err = store.RegisterArtifact(ctx, s.Pool, a); err != nil {
			return r, err
		}
		r.ArtifactManifest[i] = a
		if isPages {
			if r.InitialEvaluation.State != domain.Succeeded || len(r.InitialEvaluation.Scores) > 0 {
				return r, evidenceInsufficient()
			}
			if err := s.stageGradePages(ctx, e.Run, root, a); err != nil {
				return r, err
			}
			hasPages = true
			continue
		}
		f, err := artifacts.OpenPublished(root, a)
		if err != nil {
			return r, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, domain.MaxProtocolBytes+1))
		f.Close()
		if err != nil {
			return r, err
		}
		v, importErr := evaluation.ImportVerifier(e.Run, e.Run.Grading.Evaluator, raw, a)
		if importErr != nil {
			return r, evidenceInsufficient()
		}
		if r.InitialEvaluation.State == domain.Succeeded {
			r.InitialEvaluation = v
		}
	}
	if e.Run.Grading.NodeMap != nil && r.InitialEvaluation.State == domain.Succeeded && !hasPages {
		return r, evidenceInsufficient()
	}
	if e.Run.Grading.Mode == "verifier_replay" && r.InitialEvaluation.State == domain.Succeeded && len(r.InitialEvaluation.Scores) == 0 {
		return r, evidenceInsufficient()
	}
	allowed := map[string]bool{}
	var metrics []string
	if json.Unmarshal(e.Run.Grading.Evaluator.Metrics, &metrics) != nil {
		return r, evidenceInsufficient()
	}
	for _, metric := range metrics {
		allowed[metric] = true
	}
	for _, score := range r.InitialEvaluation.Scores {
		source := "rule"
		if e.Run.Grading.Mode == "verifier_replay" {
			source = "verifier"
		}
		if !allowed[score.MetricKey] || score.MetricVersion != "1" || score.Source != source || score.ProducerRevision != e.Run.Grading.Evaluator.Name+"@"+e.Run.Grading.Evaluator.Revision {
			return r, evidenceInsufficient()
		}
	}
	return runner.SealResultV2(r, e.Run)
}

func (s *Service) FinalizeGrade(ctx context.Context, e runner.ExecutionV2, r runner.ResultV2, complete queue.Complete) error {
	if e.Run.Owner.Kind != "grade" || e.Grade == nil {
		return errors.New("grade owner required")
	}
	if err := r.Validate(e.Run); err != nil {
		return err
	}
	if current, err := store.New(s.Pool).Grade(ctx, e.Run.Owner.ID); err != nil {
		return err
	} else if current.State.Terminal() {
		stored, err := store.New(s.Pool).GradeExecution(ctx, current)
		if err != nil {
			return err
		}
		if stored.Run.InputSHA256 != e.Run.InputSHA256 || stored.Attempt.DeploymentID != s.deployment() {
			return errors.New("grade finalization identity mismatch")
		}
		s.Admission.Release("grade:" + current.ID)
		return nil
	}
	r, err := s.collectGrade(ctx, e, r)
	if err != nil {
		// Permanent file/protocol errors terminate the grade after stop proof. DB
		// errors stay retryable and cannot silently drop a publish transaction.
		var invalid *Error
		if !(errors.As(err, &invalid) && invalid.Status == 422) && !errors.Is(err, artifacts.ErrUnsafe) && !errors.Is(err, artifacts.ErrNotFound) && !errors.Is(err, artifacts.ErrCorrupt) && !errors.Is(err, artifacts.ErrLimit) {
			return err
		}
		r = runner.LostResultV2(e.Run, "collection_error")
		if invalid!=nil && r.InitialEvaluation.Error!=nil{r.InitialEvaluation.Error.Stage="collecting";r.InitialEvaluation.Error.Message=invalid.Message}
		r, err = runner.SealResultV2(r, e.Run)
		if err != nil {
			return err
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
	g, err := st.LockGrade(ctx, e.Run.Owner.ID)
	if err != nil {
		return err
	}
	if g.State.Terminal() {
		s.Admission.Release("grade:" + g.ID)
		return nil
	}
	current, err := st.GradeExecution(ctx, g)
	if err != nil {
		return err
	}
	if current.Run.InputSHA256 != e.Run.InputSHA256 || current.Attempt.DeploymentID != s.deployment() {
		return errors.New("grade finalization identity mismatch")
	}
	pagedCount := 0
	if e.Run.Grading.NodeMap != nil && r.InitialEvaluation.State == domain.Succeeded {
		pagedCount, err = publishGradePages(ctx, tx, g.ID)
		if err != nil { return err }
	}
	count, err := st.PublishGrade(ctx, g, r.InitialEvaluation)
	if err != nil {
		return err
	}
	if e.Run.Grading.NodeMap != nil {
		if _,err = tx.Exec(ctx,`DELETE FROM grade_score_staging WHERE grade_id=$1`,g.ID);err!=nil{return err}
	}
	raw, _ := domain.CanonicalJSON(r)
	if _, err = tx.Exec(ctx, `UPDATE grade_work SET result=$2 WHERE grade_run_id=$1`, g.ID, raw); err != nil {
		return err
	}
	if err = complete(ctx, tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	s.Admission.Release("grade:" + g.ID)
	s.logGrade(e, "grade finalized")
	category := ""
	if r.InitialEvaluation.Error != nil {
		category = r.InitialEvaluation.Error.Category
	}
	observability.Default.Grades.WithLabelValues(string(r.InitialEvaluation.State), category).Inc()
	observability.Default.ScoresPublished.Add(float64(count + pagedCount))
	if g.StartedAt != nil {
		observability.Default.GradeDuration.Observe(time.Since(*g.StartedAt).Seconds())
	}
	if err = s.Harbor.Remove(ctx, e); err != nil {
		s.logGrade(e, "grade removal deferred")
	}
	return nil
}
func (s *Service) stopGrade(ctx context.Context, e runner.ExecutionV2, complete queue.Complete) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(domain.CleanupGraceMS)*time.Millisecond)
	defer cancel()
	if ok, err := s.Harbor.Stop(cleanup, e); err != nil || !ok {
		s.markGradeCleanup(ctx, e.Run.Owner.ID)
		return &runner.CleanupError{}
	}
	result, ready, err := s.Harbor.Recover(cleanup, e)
	if err != nil || !ready {
		s.markGradeCleanup(ctx, e.Run.Owner.ID)
		return &runner.CleanupError{}
	}
	return s.FinalizeGrade(cleanup, e, result, complete)
}
func (s *Service) logGrade(e runner.ExecutionV2, message string) {
	slog.Info(message, "grade_id", e.Run.Owner.ID, "attempt_id", e.Run.AttemptID, "input_sha256", e.Run.InputSHA256, "evaluator_revision_id", e.Run.EvaluatorRevisionID)
}

// Separate bounded cursor; grade recovery never changes the source attempt.
func (s *Service) ReconcileGrades(ctx context.Context, after string) (string, error) {
	if s.Harbor == nil {
		return "", nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT g.id::text,COALESCE(j.state::text,'missing') FROM grade_runs g JOIN execution_sessions s ON s.owner_kind='grade' AND s.owner_id=g.id JOIN grade_work w ON w.grade_run_id=g.id LEFT JOIN river_job j ON j.id=w.river_job_id WHERE s.deployment_id=$1 AND ($2='' OR g.id>NULLIF($2,'')::uuid) AND g.state NOT IN ('succeeded','failed','cancelled') ORDER BY g.id LIMIT 100`, s.deployment(), after)
	if err != nil {
		return after, err
	}
	type row struct{ id, state string }
	items := []row{}
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.id, &r.state); err != nil {
			rows.Close()
			return after, err
		}
		items = append(items, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return after, err
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		g, err := store.New(s.Pool).Grade(ctx, item.id)
		if err != nil {
			return after, err
		}
		if g.State.Terminal() {
			after = item.id
			continue
		}
		e, err := store.New(s.Pool).GradeExecution(ctx, g)
		if err != nil {
			return after, err
		}
		complete := func(ctx context.Context, tx pgx.Tx) error {
			var jobID int64
			if err := tx.QueryRow(ctx, `SELECT river_job_id FROM grade_work WHERE grade_run_id=$1`, g.ID).Scan(&jobID); err != nil {
				return err
			}
			_, err := s.Queue.JobCancelTx(ctx, tx, jobID)
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, rivertype.ErrNotFound) {
				return nil
			}
			return err
		}
		if g.State == domain.CleanupRequired || e.CancelRequested() {
			err = s.stopGrade(ctx, e, complete)
		} else {
			var r runner.ResultV2
			var ready bool
			r, ready, err = s.Harbor.Recover(ctx, e)
			if err == nil && ready {
				err = s.FinalizeGrade(ctx, e, r, complete)
			} else if err == nil && domain.OneOf(item.state, "missing", "cancelled", "discarded", "completed") {
				err = s.stopGrade(ctx, e, complete)
			}
		}
		if err != nil {
			var cleanup *runner.CleanupError
			if (g.State != domain.Queued || e.Launch != nil) && ctx.Err() == nil && errors.As(err, &cleanup) {
				s.markGradeCleanup(ctx, g.ID)
			}
			s.logGrade(e, "grade recovery deferred")
		}
		after = item.id
	}
	if len(items) < 100 {
		after = ""
	}
	return after, nil
}

func (s *Service) CleanupGrades(ctx context.Context, after string) (string, error) {
	if s.Harbor == nil {
		return "", nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT g.id::text FROM grade_runs g JOIN execution_sessions s ON s.owner_kind='grade' AND s.owner_id=g.id WHERE s.deployment_id=$1 AND ($2='' OR g.id>NULLIF($2,'')::uuid) AND g.state IN ('succeeded','failed','cancelled') AND s.resources_stopped_at IS NOT NULL AND (EXISTS(SELECT 1 FROM execution_resources r WHERE r.owner_kind='grade' AND r.owner_id=g.id AND r.state<>'removed') OR ('grade:'||g.id::text)=ANY($3::text[])) ORDER BY g.id LIMIT 100`, s.deployment(), after, s.Admission.KnownOwners())
	if err != nil {
		return after, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return after, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return after, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		g, err := store.New(s.Pool).Grade(ctx, id)
		if err != nil {
			return after, err
		}
		e, err := store.New(s.Pool).GradeExecution(ctx, g)
		if err != nil {
			return after, err
		}
		if ok, err := s.Harbor.Stop(ctx, e); err == nil && ok {
			if err = s.Harbor.Remove(ctx, e); err == nil {
				s.Admission.Release("grade:" + id)
			}
		}
		after = id
	}
	if len(ids) < 100 {
		after = ""
	}
	return after, nil
}
