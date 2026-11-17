package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrDatasetTooLarge = errors.New("dataset manifest exceeds the v2 protocol size limit")

func (s *Store) SeedDataset(ctx context.Context, raw []byte, sourceSHA string) (domain.Dataset, error) {
	var m domain.Manifest
	parsed, parseErr := domain.ParseDataset(raw)
	if parseErr != nil {
		return domain.Dataset{}, parseErr
	}
	var ok bool
	if m, ok = parsed.(domain.Manifest); !ok {
		return domain.Dataset{}, domain.ErrProtocolVersion
	}
	d := domain.Dataset{ID: uuid.NewString(), Name: m.SuiteID, Version: m.Revision, ManifestSHA256: domain.SHA256(raw), SourceSHA256: sourceSHA, Manifest: m}
	var id string
	err := s.db.QueryRow(ctx, `INSERT INTO dataset_versions(id,name,version,manifest_sha256,source_sha256,manifest_json) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(name,version) DO NOTHING RETURNING id`, d.ID, d.Name, d.Version, d.ManifestSHA256, d.SourceSHA256, raw).Scan(&id)
	if err == nil {
		return d, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return d, err
	}
	err = s.db.QueryRow(ctx, `SELECT id FROM dataset_versions WHERE name=$1 AND version=$2 AND manifest_sha256=$3 AND source_sha256=$4 AND manifest_json=$5::jsonb`, d.Name, d.Version, d.ManifestSHA256, d.SourceSHA256, raw).Scan(&d.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrConflict
	}
	return d, err
}
func (s *Store) Dataset(ctx context.Context, id string) (domain.Dataset, error) {
	var d domain.Dataset
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT id,name,version,manifest_sha256,source_sha256,manifest_json FROM dataset_versions WHERE id=$1 AND protocol_major=1`, id).Scan(&d.ID, &d.Name, &d.Version, &d.ManifestSHA256, &d.SourceSHA256, &raw)
	if err != nil {
		return d, err
	}
	err = json.Unmarshal(raw, &d.Manifest)
	return d, err
}

// PublishRegression runs in the same transaction as the reviewed case lock and
// idempotency record. Unique version and parent constraints arbitrate writers.
func (s *Store) PublishRegression(ctx context.Context, d domain.DatasetV2) error {
	raw, err := domain.CanonicalJSON(d.Manifest)
	if err != nil {
		return err
	}
	// The catalog reader validates PostgreSQL's JSONB serialization with
	// DecodeStrict. Apply the same size limit to those bytes before publication.
	var size int
	if err = s.db.QueryRow(ctx, `SELECT octet_length($1::jsonb::text)`, raw).Scan(&size); err != nil {
		return err
	}
	if size > domain.MaxProtocolBytes {
		return ErrDatasetTooLarge
	}
	lineage, err := domain.CanonicalJSON(d.Members)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO dataset_versions
		(id,name,version,manifest_sha256,source_sha256,manifest_json,protocol_major,dataset_role,regression_number,regression_parent_id)
		VALUES ($1,$2,$3,$4,$5,$6,2,'development_regression',$7,NULLIF($8,'')::uuid)`,
		d.ID, d.Manifest.SuiteID, d.Manifest.Revision, domain.SHA256(raw), domain.SHA256(lineage), raw, d.RegressionNumber, d.ParentID)
	if err != nil {
		return err
	}
	for _, c := range d.Manifest.Tasks {
		m := d.Members[c.ID]
		_, err = s.db.Exec(ctx, `INSERT INTO regression_members
			(dataset_version_id,case_id,bad_case_id,bad_case_revision_id,task_dataset_version_id,selection,expected_behavior)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, d.ID, c.ID, m.BadCaseID, m.BadCaseRevisionID, m.TaskDatasetVersionID, m.Selection, m.ExpectedBehavior)
		if err != nil {
			return err
		}
	}
	return nil
}

type RegressionUse struct {
	DatasetVersionID string   `json:"dataset_version_id"`
	Name             string   `json:"name"`
	Revision         string   `json:"revision"`
	CaseID           string   `json:"case_id"`
	ExperimentIDs    []string `json:"experiment_ids" doc:"Up to ten most recent experiments that selected this member."`
}

func (s *Store) BadCaseRegressionUses(ctx context.Context, id, revision string) ([]RegressionUse, error) {
	rows, err := s.db.Query(ctx, `SELECT d.id,d.name,d.version,m.case_id,ARRAY(
		SELECT e.id::text FROM experiments e WHERE e.dataset_version_id=d.id
		  AND EXISTS (SELECT 1 FROM experiment_samples s WHERE s.experiment_id=e.id AND s.case_id=m.case_id)
		ORDER BY e.created_at DESC,e.id DESC LIMIT 10)
		FROM regression_members m JOIN dataset_versions d ON d.id=m.dataset_version_id
		WHERE m.bad_case_id=$1 AND m.bad_case_revision_id=$2 ORDER BY d.name,d.regression_number DESC`, id, revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RegressionUse{}
	for rows.Next() {
		var use RegressionUse
		if err := rows.Scan(&use.DatasetVersionID, &use.Name, &use.Revision, &use.CaseID, &use.ExperimentIDs); err != nil {
			return nil, err
		}
		out = append(out, use)
	}
	return out, rows.Err()
}
