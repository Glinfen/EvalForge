package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"github.com/google/uuid"
)

var ErrAssessmentLimit = errors.New("assessment evidence limit exceeded")

func (s *Store) AssessmentInterventions(ctx context.Context, attempt string) ([]evaluation.Intervention, error) {
	rows, err := s.db.Query(ctx, `SELECT annotation_bytes FROM attempt_interventions WHERE attempt_id=$1 ORDER BY annotation_sha256 LIMIT 1001`, attempt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []evaluation.Intervention{}
	for rows.Next() {
		var raw []byte
		var v evaluation.Intervention
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if len(out) > 1000 {
		return nil, ErrAssessmentLimit
	}
	return out, rows.Err()
}

func (s *Store) AssessmentEvidence(ctx context.Context, attempt string, refs []domain.EvidenceRef) error {
	for _, r := range refs {
		if !domain.SHA256Pattern.MatchString(r.SHA256) {
			return ErrConflict
		}
		var ok bool
		var err error
		switch r.Kind {
		case "artifact":
			if !domain.ValidID(r.ID) {
				return ErrConflict
			}
			err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts a WHERE a.id=$1 AND a.sha256=$2 AND (a.owner_kind='attempt' AND a.owner_id=$3 OR a.owner_kind='grade' AND EXISTS(SELECT 1 FROM grade_runs g WHERE g.id=a.owner_id AND g.attempt_id=$3)))`, r.ID, r.SHA256, attempt).Scan(&ok)
		case "input_manifest":
			if r.ID != attempt {
				return ErrConflict
			}
			err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=$1 AND input_sha256=$2)`, attempt, r.SHA256).Scan(&ok)
		default:
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if !ok {
			return ErrConflict
		}
	}
	return nil
}

type AssessmentSample struct {
	Task        domain.Task
	RepeatIndex int
}
type AssessmentGrade struct {
	Grade     domain.GradeRun
	Stopped   bool
	Evaluator domain.EvaluatorRevision
	Scores    []domain.Score
}
type AssessmentAttempt struct {
	Attempt domain.Attempt
	Stopped bool
	Grades  []AssessmentGrade
}

func (s *Store) AssessmentCutoff(ctx context.Context) (v time.Time, err error) {
	err = s.db.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&v)
	return v.UTC(), err
}
func (s *Store) AssessmentSamples(ctx context.Context, experiment string) ([]AssessmentSample, error) {
	rows, err := s.db.Query(ctx, `SELECT t.id,t.case_id,t.profile_id,t.input_snapshot,t.input_sha256,m.repeat_index FROM experiment_samples m JOIN tasks t ON t.id=m.task_id WHERE m.experiment_id=$1 ORDER BY t.case_id,t.profile_id,m.repeat_index LIMIT $2`, experiment, domain.MaxExperimentSamples+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssessmentSample{}
	for rows.Next() {
		var v AssessmentSample
		if err = rows.Scan(&v.Task.ID, &v.Task.CaseID, &v.Task.ProfileID, &v.Task.InputSnapshot, &v.Task.InputSHA256, &v.RepeatIndex); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if len(out) > domain.MaxExperimentSamples {
		return nil, ErrAssessmentLimit
	}
	return out, rows.Err()
}

// No latest/100-row grade listing here: every operation contributes to cost.
// Explicit bounds reject the request instead of silently dropping history.
func (s *Store) AssessmentAttempts(ctx context.Context, task string) ([]AssessmentAttempt, error) {
	rows, err := s.db.Query(ctx, `SELECT a.id,COALESCE(s.resources_stopped_at IS NOT NULL,false) FROM attempts a LEFT JOIN execution_sessions s ON s.owner_kind='attempt' AND s.owner_id=a.id WHERE a.task_id=$1 ORDER BY ordinal LIMIT 1001`, task)
	if err != nil {
		return nil, err
	}
	out := []AssessmentAttempt{}
	for rows.Next() {
		var v AssessmentAttempt
		if err = rows.Scan(&v.Attempt.ID, &v.Stopped); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(out) > 1000 {
		return nil, ErrAssessmentLimit
	}
	for i := range out {
		out[i].Attempt, err = s.Attempt(ctx, out[i].Attempt.ID)
		if err != nil {
			return nil, err
		}
		out[i].Grades, err = s.assessmentGrades(ctx, out[i].Attempt.ID, out[i].Stopped)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
func (s *Store) assessmentGrades(ctx context.Context, attempt string, stopped bool) ([]AssessmentGrade, error) {
	rows, err := s.db.Query(ctx, `SELECT g.id,CASE WHEN s.owner_id IS NOT NULL THEN s.resources_stopped_at IS NOT NULL WHEN g.trigger='initial' THEN $2 ELSE g.state='failed' AND NOT EXISTS(SELECT 1 FROM grade_work w WHERE w.grade_run_id=g.id) END FROM grade_runs g LEFT JOIN execution_sessions s ON s.owner_kind='grade' AND s.owner_id=g.id WHERE g.attempt_id=$1 ORDER BY g.created_at,g.id LIMIT 1001`, attempt, stopped)
	if err != nil {
		return nil, err
	}
	out := []AssessmentGrade{}
	for rows.Next() {
		var v AssessmentGrade
		if err = rows.Scan(&v.Grade.ID, &v.Stopped); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(out) > 1000 {
		return nil, ErrAssessmentLimit
	}
	for i := range out {
		v := &out[i]
		v.Grade, err = s.Grade(ctx, v.Grade.ID)
		if err != nil {
			return nil, err
		}
		v.Evaluator, err = s.Evaluator(ctx, v.Grade.EvaluatorRevisionID)
		if err != nil {
			return nil, err
		}
		v.Scores, err = s.Scores(ctx, v.Grade.ID, "", 20001)
		if err != nil {
			return nil, err
		}
		if len(v.Scores) > 20000 {
			return nil, ErrAssessmentLimit
		}
	}
	return out, nil
}

func (s *Store) InsertAssessment(ctx context.Context, r evaluation.AssessmentReport) error {
	manifest, err := domain.CanonicalJSON(r.Manifest)
	if err != nil {
		return err
	}
	body, err := domain.CanonicalJSON(r)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO assessments(id,experiment_id,rules_version,cutoff,manifest,manifest_sha256,partial,manifest_bytes,report_bytes) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, r.ID, r.Manifest.ExperimentID, r.Manifest.RulesVersion, r.Manifest.Cutoff, manifest, r.ManifestSHA256, r.Manifest.Partial, manifest, body)
	if err != nil {
		return err
	}
	for _, i := range r.Manifest.Items {
		for _, v := range i.Interventions {
			if v.Source != "human_declaration" {
				continue
			}
			if err = s.AssessmentEvidence(ctx, i.AttemptID, v.Evidence); err != nil {
				return err
			}
			raw, err := domain.CanonicalJSON(v)
			if err != nil {
				return err
			}
			hash := domain.SHA256(raw)
			_, err = s.db.Exec(ctx, `INSERT INTO attempt_interventions(id,attempt_id,annotation,annotation_bytes,annotation_sha256) VALUES($1,$2,$3,$4,$5) ON CONFLICT(attempt_id,annotation_sha256) DO NOTHING`, uuid.NewSHA1(uuid.MustParse(i.AttemptID), []byte(hash)).String(), i.AttemptID, raw, raw, hash)
			if err != nil {
				return err
			}
		}
		item, err := domain.CanonicalJSON(i)
		if err != nil {
			return err
		}
		_, err = s.db.Exec(ctx, `INSERT INTO assessment_items(assessment_id,experiment_id,task_id,attempt_id,grade_run_id,missing_state,materialized) VALUES($1,$2,$3,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,$6,$7)`, r.ID, r.Manifest.ExperimentID, i.SampleID, i.AttemptID, i.Metric("task.pass").GradeID, i.MissingReason, item)
		if err != nil {
			return err
		}
		for _, m := range i.Metrics {
			data, err := domain.CanonicalJSON(m)
			if err != nil {
				return err
			}
			_, err = s.db.Exec(ctx, `INSERT INTO assessment_metric_selections(assessment_id,task_id,metric_key,attempt_id,grade_run_id,materialized) VALUES($1,$2,$3,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,$6)`, r.ID, i.SampleID, m.Metric, i.AttemptID, m.GradeID, data)
			if err != nil {
				return err
			}
		}
	}
	_, err = s.db.Exec(ctx, `UPDATE assessments SET state='sealed' WHERE id=$1`, r.ID)
	return err
}

func (s *Store) Assessment(ctx context.Context, id string) (evaluation.AssessmentReport, error) {
	var raw, manifest []byte
	var hash string
	var r evaluation.AssessmentReport
	err := s.db.QueryRow(ctx, `SELECT report_bytes,manifest_bytes,manifest_sha256 FROM assessments WHERE id=$1 AND state='sealed' AND report_bytes IS NOT NULL`, id).Scan(&raw, &manifest, &hash)
	if err != nil {
		return r, err
	}
	if domain.SHA256(manifest) != hash {
		return r, errors.New("assessment hash mismatch")
	}
	err = json.Unmarshal(raw, &r)
	return r, err
}

type SealedReport struct {
	ID             string    `json:"id"`
	Cutoff         time.Time `json:"cutoff"`
	Partial        bool      `json:"partial"`
	ManifestSHA256 string    `json:"manifest_sha256"`
}

func (s *Store) ReportHistory(ctx context.Context, experiment string, limit int, before *time.Time, id string) ([]SealedReport, error) {
	rows, err := s.db.Query(ctx, `SELECT id,cutoff,partial,manifest_sha256 FROM assessments
		WHERE experiment_id=$1 AND state='sealed' AND report_bytes IS NOT NULL
		 AND ($2::timestamptz IS NULL OR (cutoff,id)<($2,$3::uuid))
		ORDER BY cutoff DESC,id DESC LIMIT $4`, experiment, before, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SealedReport{}
	for rows.Next() {
		var r SealedReport
		if err := rows.Scan(&r.ID, &r.Cutoff, &r.Partial, &r.ManifestSHA256); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
