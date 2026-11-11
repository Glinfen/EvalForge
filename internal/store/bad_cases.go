package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentcontrolplane/internal/domain"
	"github.com/jackc/pgx/v5"
)

var ErrBadCaseVersion = errors.New("bad case revision conflict")

const badCaseRevisionColumns = `id,bad_case_id,parent_revision_id,assessment_id,attempt_id,trace_revision_id,node_key,score_id,evidence,annotation,created_at`

func scanBadCaseRevision(row interface{ Scan(...any) error }) (r domain.BadCaseRevision, err error) {
	err = row.Scan(&r.ID, &r.BadCaseID, &r.ParentID, &r.AssessmentID, &r.AttemptID, &r.TraceRevisionID, &r.NodeKey, &r.ScoreID, &r.Evidence, &r.Annotation, &r.CreatedAt)
	return
}
func (s *Store) BadCase(ctx context.Context, id string, lock bool) (c domain.BadCase, err error) {
	query := `SELECT id,task_id,status,current_revision_id,updated_at FROM bad_cases WHERE id=$1`
	if lock {
		query += ` FOR UPDATE`
	}
	err = s.db.QueryRow(ctx, query, id).Scan(&c.ID, &c.SampleID, &c.Status, &c.CurrentRevisionID, &c.UpdatedAt)
	return
}
func (s *Store) BadCaseRevision(ctx context.Context, id, revision string) (domain.BadCaseRevision, error) {
	return scanBadCaseRevision(s.db.QueryRow(ctx, `SELECT `+badCaseRevisionColumns+` FROM bad_case_revisions WHERE bad_case_id=$1 AND id=$2`, id, revision))
}
func (s *Store) InsertBadCase(ctx context.Context, id, sample, status string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO bad_cases(id,task_id,status) VALUES($1,$2,$3)`, id, sample, status)
	return err
}
func (s *Store) AppendBadCaseRevision(ctx context.Context, r domain.BadCaseRevision, status string) (domain.BadCaseRevision, error) {
	evidence, err := domain.CanonicalJSON(r.Evidence)
	if err != nil {
		return r, err
	}
	err = s.db.QueryRow(ctx, `INSERT INTO bad_case_revisions(id,bad_case_id,parent_revision_id,assessment_id,attempt_id,trace_revision_id,node_key,score_id,evidence,annotation,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,GREATEST(clock_timestamp(),COALESCE((SELECT created_at+interval '1 microsecond' FROM bad_case_revisions WHERE id=$3),'-infinity'::timestamptz))) RETURNING created_at`, r.ID, r.BadCaseID, r.ParentID, r.AssessmentID, r.AttemptID, r.TraceRevisionID, r.NodeKey, r.ScoreID, evidence, r.Annotation).Scan(&r.CreatedAt)
	if err != nil {
		return r, err
	}
	tag, err := s.db.Exec(ctx, `UPDATE bad_cases SET current_revision_id=$2,status=$3,updated_at=$4 WHERE id=$1 AND current_revision_id IS NOT DISTINCT FROM $5::uuid`, r.BadCaseID, r.ID, status, r.CreatedAt, r.ParentID)
	if err == nil && tag.RowsAffected() != 1 {
		err = ErrBadCaseVersion
	}
	return r, err
}

type BadCaseFilter struct{ Status, Category, ExperimentID, SampleID, SourceKind string }
type BadCasePageRow struct {
	ID        string
	UpdatedAt time.Time
}

func (s *Store) BadCasePage(ctx context.Context, f BadCaseFilter, limit int, before *time.Time, id string) ([]BadCasePageRow, error) {
	rows, err := s.db.Query(ctx, `SELECT c.id,c.updated_at FROM bad_cases c JOIN bad_case_revisions r ON r.id=c.current_revision_id JOIN tasks t ON t.id=c.task_id JOIN experiment_samples m ON m.task_id=t.id JOIN experiments e ON e.id=m.experiment_id WHERE t.protocol_major=2 AND ($1='' OR c.status=$1) AND ($2='' OR CASE WHEN r.annotation->>'schema_version'='acp.bad-case/1' THEN r.annotation->>'category' ELSE 'unknown' END=$2) AND ($3='' OR e.id=NULLIF($3,'')::uuid) AND ($4='' OR c.task_id=NULLIF($4,'')::uuid) AND ($5='' OR e.source_kind=$5) AND ($6::timestamptz IS NULL OR (c.updated_at,c.id)<($6,$7::uuid)) ORDER BY c.updated_at DESC,c.id DESC LIMIT $8`, f.Status, f.Category, f.ExperimentID, f.SampleID, f.SourceKind, before, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BadCasePageRow{}
	for rows.Next() {
		var r BadCasePageRow
		if err = rows.Scan(&r.ID, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) BadCaseRevisions(ctx context.Context, id string, limit int, before *time.Time, afterID string) ([]domain.BadCaseRevision, error) {
	rows, err := s.db.Query(ctx, `SELECT `+badCaseRevisionColumns+` FROM bad_case_revisions WHERE bad_case_id=$1 AND ($2::timestamptz IS NULL OR (created_at,id)<($2,$3::uuid)) ORDER BY created_at DESC,id DESC LIMIT $4`, id, before, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.BadCaseRevision{}
	for rows.Next() {
		r, err := scanBadCaseRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) BadCaseTrace(ctx context.Context, id, attempt string) (r domain.TraceRevision, err error) {
	err = s.db.QueryRow(ctx, `SELECT id,attempt_id,native_manifest_sha256,converter_revision,atif_schema,artifact_id,artifact_sha256,coverage FROM trace_revisions WHERE id=$1 AND attempt_id=$2`, id, attempt).Scan(&r.ID, &r.AttemptID, &r.NativeManifestSHA256, &r.ConverterRevision, &r.ATIFSchema, &r.ArtifactID, &r.ArtifactSHA256, &r.Coverage)
	return
}
func (s *Store) BadCaseNode(ctx context.Context, trace, key string) (n domain.TraceNode, err error) {
	err = s.db.QueryRow(ctx, `SELECT node_key,node_order,target_kind,target_ref,step_id,is_error FROM trace_nodes WHERE trace_revision_id=$1 AND node_key=$2`, trace, key).Scan(&n.NodeKey, &n.NodeOrder, &n.TargetKind, &n.TargetRef, &n.StepID, &n.Error)
	return
}
func (s *Store) BadCaseScore(ctx context.Context, id, attempt string) (score domain.Score, err error) {
	err = s.db.QueryRow(ctx, `SELECT s.id,s.grade_run_id,s.metric_key,s.metric_version,s.target_kind,s.target_key,s.target_ref,s.status,s.reason_code,s.value_type,s.value,s.unit,s.source,s.producer_revision,s.evidence,s.explanation,s.created_at FROM scores s JOIN grade_runs g ON g.id=s.grade_run_id WHERE s.id=$1 AND g.attempt_id=$2`, id, attempt).Scan(&score.ID, &score.GradeRunID, &score.MetricKey, &score.MetricVersion, &score.TargetKind, &score.TargetKey, &score.TargetRef, &score.Status, &score.ReasonCode, &score.ValueType, &score.Value, &score.Unit, &score.Source, &score.ProducerRevision, &score.Evidence, &score.Explanation, &score.CreatedAt)
	return
}
func (s *Store) BadCaseAssessment(ctx context.Context, id, attempt, score string) (hash string, err error) {
	err = s.db.QueryRow(ctx, `SELECT a.manifest_sha256 FROM assessments a JOIN assessment_items i ON i.assessment_id=a.id WHERE a.id=$1 AND a.state='sealed' AND i.attempt_id=$2 AND ($3='' OR EXISTS(SELECT 1 FROM assessment_metric_selections m WHERE m.assessment_id=a.id AND m.task_id=i.task_id AND m.materialized->'scores' @> jsonb_build_array(jsonb_build_object('score_id',$3::text))))`, id, attempt, score).Scan(&hash)
	return
}
func (s *Store) BadCaseInputEvidence(ctx context.Context, attempt string) (r domain.EvidenceRef, err error) {
	r.Kind = "input_manifest"
	r.ID = attempt
	err = s.db.QueryRow(ctx, `SELECT input_sha256 FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=$1`, attempt).Scan(&r.SHA256)
	return
}
func (s *Store) BadCaseArtifact(ctx context.Context, id, attempt string) (a domain.ArtifactV2, deployment string, err error) {
	err = s.db.QueryRow(ctx, `SELECT a.id,a.owner_kind,a.owner_id,a.role,a.relative_path,a.size,a.sha256,a.state,a.redaction_version,s.deployment_id FROM artifacts a JOIN execution_sessions s ON (s.owner_kind,s.owner_id)=(a.owner_kind,a.owner_id) WHERE a.id=$1 AND s.attempt_id=$2`, id, attempt).Scan(&a.ID, &a.Owner.Kind, &a.Owner.ID, &a.Role, &a.Path, &a.Size, &a.SHA256, &a.State, &a.RedactionVersion, &deployment)
	return
}
func (s *Store) BadCaseEvidenceBound(ctx context.Context, attempt, score string, r domain.EvidenceRef) (ok bool, err error) {
	switch r.Kind {
	case "artifact":
		if !domain.ValidID(r.ID) {
			return false, nil
		}
		a, _, e := s.BadCaseArtifact(ctx, r.ID, attempt)
		if errors.Is(e, pgx.ErrNoRows) {
			return false, nil
		}
		return e == nil && a.SHA256 == r.SHA256 && domain.OneOf(a.State, "published", "missing", "quarantined"), e
	case "input_manifest":
		err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM grade_runs WHERE id::text=$2 AND attempt_id=$1 AND input_sha256=$3) OR EXISTS(SELECT 1 FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=$1 AND owner_id::text=$2 AND input_sha256=$3)`, attempt, r.ID, r.SHA256).Scan(&ok)
	case "event":
		err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trace_events WHERE attempt_id=$1 AND ingest_seq::text=$2 AND sha256=$3)`, attempt, r.ID, r.SHA256).Scan(&ok)
	case "error":
		if score == "" {
			return false, nil
		}
		raw, _ := json.Marshal([]domain.EvidenceRef{r})
		err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM scores s JOIN grade_runs g ON g.id=s.grade_run_id WHERE s.id=$1 AND g.attempt_id=$2 AND s.evidence @> $3::jsonb)`, score, attempt, raw).Scan(&ok)
	}
	return
}

// Receipt bytes, not arbitrary event content, determine availability. A legacy
// JSONB row whose canonical bytes no longer match its hash stays unavailable.
func (s *Store) BadCaseEventAvailable(ctx context.Context, attempt, id, hash string) (bool, error) {
	var payload []byte
	err := s.db.QueryRow(ctx, `SELECT COALESCE(p.canonical_payload,e.payload::text) FROM trace_events e LEFT JOIN trace_event_payloads p USING(attempt_id,source_id,source_seq) WHERE e.attempt_id=$1 AND e.ingest_seq::text=$2 AND e.sha256=$3`, attempt, id, hash).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	canonical, err := domain.CanonicalJSON(json.RawMessage(payload))
	if err != nil {
		return false, nil
	}
	return domain.SHA256(canonical) == hash, nil
}
