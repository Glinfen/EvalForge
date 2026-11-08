package store

import (
	"context"
	"encoding/json"
	"time"

	"agentcontrolplane/internal/domain"
	"github.com/jackc/pgx/v5"
)

const attemptColumns = `id,task_id,ordinal,river_job_id,state,verdict,error_category,cancel_requested_at,started_at,finished_at,result_json,artifact_manifest,deployment_id,launch_requested_at,protocol_major`

func scanAttempt(row interface{ Scan(...any) error }) (domain.Attempt, error) {
	var a domain.Attempt
	err := row.Scan(&a.ID, &a.TaskID, &a.Ordinal, &a.RiverJobID, &a.State, &a.Verdict, &a.ErrorCategory, &a.CancelRequestedAt, &a.StartedAt, &a.FinishedAt, &a.Result, &a.ArtifactManifest, &a.DeploymentID, &a.LaunchRequestedAt, &a.ProtocolMajor)
	return a, err
}

func (s *Store) LockAttempt(ctx context.Context, id string) (domain.Attempt, error) {
	return scanAttempt(s.db.QueryRow(ctx, `SELECT `+attemptColumns+` FROM attempts WHERE id=$1 FOR UPDATE`, id))
}

func (s *Store) LockTask(ctx context.Context, id string) error {
	var locked string
	return s.db.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, id).Scan(&locked)
}

func (s *Store) Attempts(ctx context.Context, taskID string) ([]domain.Attempt, error) {
	rows, err := s.db.Query(ctx, `SELECT `+attemptColumns+` FROM attempts WHERE task_id=$1 ORDER BY ordinal DESC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Attempt{}
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) BindJob(ctx context.Context, attemptID string, jobID int64) error {
	tag, err := s.db.Exec(ctx, `UPDATE attempts SET river_job_id=$2 WHERE id=$1 AND state='queued' AND river_job_id IS NULL`, attemptID, jobID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrState
	}
	return nil
}

func (s *Store) Datasets(ctx context.Context) ([]domain.Dataset, error) {
	rows, err := s.db.Query(ctx, `SELECT id,name,version,manifest_sha256,source_sha256,manifest_json FROM dataset_versions WHERE protocol_major=1 ORDER BY name,version,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Dataset{}
	for rows.Next() {
		var d domain.Dataset
		var raw []byte
		if err = rows.Scan(&d.ID, &d.Name, &d.Version, &d.ManifestSHA256, &d.SourceSHA256, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &d.Manifest); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) Profiles(ctx context.Context) ([]domain.Profile, error) {
	rows, err := s.db.Query(ctx, `SELECT id,name,revision,config_json,config_sha256,runner_image_id,source_kind,enabled FROM agent_profiles WHERE protocol_major=1 ORDER BY name,revision,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Profile{}
	for rows.Next() {
		var p domain.Profile
		var raw []byte
		if err = rows.Scan(&p.ID, &p.Name, &p.Revision, &raw, &p.ConfigSHA256, &p.RunnerImageID, &p.SourceKind, &p.Enabled); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &p.Config); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type TaskRow struct {
	Task   domain.Task
	Latest domain.Attempt
}

func (s *Store) TaskPage(ctx context.Context, state string, limit int, before *time.Time, beforeID string) ([]TaskRow, error) {
	rows, err := s.db.Query(ctx, `SELECT t.id,t.dataset_version_id,t.case_id,t.profile_id,t.input_snapshot,t.input_sha256,t.created_at,
	 a.id,a.ordinal,a.state,a.verdict,a.error_category,a.cancel_requested_at,a.started_at,a.finished_at
	 FROM tasks t JOIN LATERAL (SELECT * FROM attempts WHERE task_id=t.id ORDER BY ordinal DESC LIMIT 1) a ON true
	 WHERE t.protocol_major=1 AND ($1='' OR a.state=$1) AND ($2::timestamptz IS NULL OR (t.created_at,t.id)<($2,$3::uuid))
	 ORDER BY t.created_at DESC,t.id DESC LIMIT $4`, state, before, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskRow{}
	for rows.Next() {
		var row TaskRow
		t, a := &row.Task, &row.Latest
		if err = rows.Scan(&t.ID, &t.DatasetVersionID, &t.CaseID, &t.ProfileID, &t.InputSnapshot, &t.InputSHA256, &t.CreatedAt, &a.ID, &a.Ordinal, &a.State, &a.Verdict, &a.ErrorCategory, &a.CancelRequestedAt, &a.StartedAt, &a.FinishedAt); err != nil {
			return nil, err
		}
		a.TaskID = t.ID
		out = append(out, row)
	}
	return out, rows.Err()
}

// BeginRead gives multi-query task details a consistent latest/history snapshot.
func BeginRead(ctx context.Context, p interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}) (pgx.Tx, error) {
	return p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
}
