package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
)

const gradeColumns = `id,attempt_id,evaluator_revision_id,input_manifest,input_sha256,trigger,retry_of,parent_id,state,error_category,cancel_requested_at,started_at,finished_at,created_at`

func scanGrade(row interface{ Scan(...any) error }) (g domain.GradeRun, err error) {
	err = row.Scan(&g.ID, &g.AttemptID, &g.EvaluatorRevisionID, &g.InputManifest, &g.InputSHA256, &g.Trigger, &g.RetryOf, &g.ParentID, &g.State, &g.ErrorCategory, &g.CancelRequestedAt, &g.StartedAt, &g.FinishedAt, &g.CreatedAt)
	return
}
func (s *Store) Grade(ctx context.Context, id string) (domain.GradeRun, error) {
	return scanGrade(s.db.QueryRow(ctx, `SELECT `+gradeColumns+` FROM grade_runs WHERE id=$1`, id))
}
func (s *Store) LockGrade(ctx context.Context, id string) (domain.GradeRun, error) {
	return scanGrade(s.db.QueryRow(ctx, `SELECT `+gradeColumns+` FROM grade_runs WHERE id=$1 FOR UPDATE`, id))
}
func (s *Store) Grades(ctx context.Context, id string) ([]domain.GradeRun, error) {
	rows, err := s.db.Query(ctx, `SELECT `+gradeColumns+` FROM grade_runs WHERE attempt_id=$1 ORDER BY created_at,id LIMIT 100`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.GradeRun{}
	for rows.Next() {
		g, err := scanGrade(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
func (s *Store) Evaluator(ctx context.Context, id string) (e domain.EvaluatorRevision, err error) {
	err = s.db.QueryRow(ctx, `SELECT id,name,revision,code_sha256,image,config,requirements,metrics,timeout_ms,network,uses_model FROM evaluator_revisions WHERE id=$1`, id).Scan(&e.ID, &e.Name, &e.Revision, &e.CodeSHA256, &e.Image, &e.Config, &e.Requirements, &e.Metrics, &e.TimeoutMS, &e.Network, &e.UsesModel)
	return
}
func (s *Store) RegisterEvaluator(ctx context.Context, e domain.EvaluatorRevision) error {
	return s.seedEvaluator(ctx, e)
}
func (s *Store) InsertGrade(ctx context.Context, g domain.GradeRun, run runner.RunV2, deployment string, jobID int64) error {
	if run.Validate() != nil || run.Grading == nil || run.Owner.Kind != "grade" || g.ID != run.Owner.ID {
		return errors.New("invalid grade session")
	}
	raw, err := domain.CanonicalJSON(run)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO grade_runs(id,attempt_id,evaluator_revision_id,input_manifest,input_sha256,trigger,retry_of,parent_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, g.ID, g.AttemptID, g.EvaluatorRevisionID, raw, domain.SHA256(raw), g.Trigger, g.RetryOf, g.ParentID)
	if err != nil {
		return err
	}
	plan, _ := domain.CanonicalJSON(map[string]any{"schema_version": "2.0", "source_kind": run.Snapshot.SourceKind, "mode": run.Grading.Mode, "resources": []string{"supervisor", "verifier"}})
	_, err = s.db.Exec(ctx, `INSERT INTO execution_sessions(owner_kind,owner_id,attempt_id,grade_run_id,deployment_id,supervisor_name,trial_id,input_sha256,executor_image,resource_plan,resource_plan_sha256) VALUES('grade',$1,$2,$1,$3,$4,$5,$6,$7,$8,$9)`, g.ID, g.AttemptID, deployment, runner.HarborProject(deployment, run.Owner, "supervisor"), "trial-"+g.ID, run.InputSHA256, run.ExecutorImage, plan, domain.SHA256(plan))
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO grade_work(grade_run_id,river_job_id) VALUES($1,$2)`, g.ID, jobID)
	return err
}
func (s *Store) GradeExecution(ctx context.Context, g domain.GradeRun) (e runner.ExecutionV2, err error) {
	e.Grade = &g
	e.Attempt, err = s.Attempt(ctx, g.AttemptID)
	if err != nil {
		return
	}
	e.Run, err = runner.ParseRunV2(g.InputManifest)
	if err != nil {
		return
	}
	var started, deadline, seal *time.Time
	var hash, image, deployment, planHash string
	var plan []byte
	err = s.db.QueryRow(ctx, `SELECT launch_requested_at,deadline,stop_requested_at,input_sha256,executor_image,deployment_id,resource_plan,resource_plan_sha256 FROM execution_sessions WHERE owner_kind='grade' AND owner_id=$1`, g.ID).Scan(&started, &deadline, &seal, &hash, &image, &deployment, &plan, &planHash)
	if err != nil {
		return
	}
	canonical, _ := domain.CanonicalJSON(json.RawMessage(plan))
	raw, _ := domain.CanonicalJSON(json.RawMessage(g.InputManifest))
	if e.Run.Grading == nil || e.Run.Owner != (domain.Owner{Kind: "grade", ID: g.ID}) || e.Run.AttemptID != g.AttemptID || e.Run.SampleID != e.Attempt.TaskID || e.Run.InputSHA256 != hash || e.Run.ExecutorImage != image || deployment != e.Attempt.DeploymentID || domain.SHA256(canonical) != planHash || domain.SHA256(raw) != g.InputSHA256 {
		err = errors.New("grade session identity mismatch")
		return
	}
	if started != nil && deadline != nil {
		e.Launch = &runner.LaunchV2{ProtocolVersion: domain.ProtocolV2, Owner: e.Run.Owner, InputSHA256: hash, StartedAt: started.UTC(), Deadline: deadline.UTC()}
		err = e.Launch.Validate(e.Run)
	}
	e.Sealed = seal != nil
	return
}
func (s *Store) StartGrade(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `UPDATE grade_runs SET state='running',started_at=COALESCE(started_at,now()) WHERE id=$1 AND state='queued'`, id)
	return err
}

// Caller holds the grade lock. Scores and terminal state publish atomically.
func (s *Store) PublishGrade(ctx context.Context, g domain.GradeRun, v runner.EvaluationV2) (int, error) {
	if g.State.Terminal() {
		return 0, nil
	}
	if v.GradeRunID != g.ID {
		return 0, errors.New("grade identity mismatch")
	}
	if g.State == domain.Queued {
		if err := s.StartGrade(ctx, g.ID); err != nil {
			return 0, err
		}
	}
	for _, score := range v.Scores {
		score.CreatedAt = time.Now().UTC()
		if err := score.Validate(); err != nil {
			return 0, err
		}
		target, _ := json.Marshal(score.TargetRef)
		ev, _ := json.Marshal(score.Evidence)
		_, err := s.db.Exec(ctx, `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,target_ref,status,reason_code,value_type,value,unit,source,producer_revision,evidence,explanation,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, score.ID, g.ID, score.MetricKey, score.MetricVersion, score.TargetKind, score.TargetKey, target, score.Status, score.ReasonCode, score.ValueType, score.Value, score.Unit, score.Source, score.ProducerRevision, ev, score.Explanation, score.CreatedAt)
		if err != nil {
			return 0, err
		}
	}
	var category *string
	if v.Error != nil {
		category = &v.Error.Category
	}
	_, err := s.db.Exec(ctx, `UPDATE grade_runs SET state=$2,error_category=$3,finished_at=now() WHERE id=$1`, g.ID, v.State, category)
	return len(v.Scores), err
}
func (s *Store) Scores(ctx context.Context, id string, after string, limit int) ([]domain.Score, error) {
	rows, err := s.db.Query(ctx, `SELECT id,grade_run_id,metric_key,metric_version,target_kind,target_key,target_ref,status,reason_code,value_type,value,unit,source,producer_revision,evidence,explanation,created_at FROM scores WHERE grade_run_id=$1 AND ($2='' OR id>NULLIF($2,'')::uuid) ORDER BY id LIMIT $3`, id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Score{}
	for rows.Next() {
		var s domain.Score
		err = rows.Scan(&s.ID, &s.GradeRunID, &s.MetricKey, &s.MetricVersion, &s.TargetKind, &s.TargetKey, &s.TargetRef, &s.Status, &s.ReasonCode, &s.ValueType, &s.Value, &s.Unit, &s.Source, &s.ProducerRevision, &s.Evidence, &s.Explanation, &s.CreatedAt)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
