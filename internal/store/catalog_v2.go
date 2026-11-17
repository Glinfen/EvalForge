package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Versioned catalog accessors deliberately do not widen the v1 return types.
func (s *Store) SeedProfileV2(ctx context.Context, p domain.ProfileV2) (domain.ProfileV2, error) {
	if err := p.Config.Validate(p.SourceKind); err != nil {
		return p, err
	}
	raw, err := domain.CanonicalJSON(p.Config)
	if err != nil {
		return p, err
	}
	p.ConfigSHA256 = domain.SHA256(raw)
	p.ID = uuid.NewString()
	err = s.db.QueryRow(ctx, `INSERT INTO agent_profiles(id,name,revision,config_json,config_sha256,runner_image_id,source_kind,enabled,protocol_major) VALUES($1,$2,$3,$4,$5,$6,$7,$8,2) ON CONFLICT(name,revision) DO NOTHING RETURNING id`, p.ID, p.Name, p.Revision, raw, p.ConfigSHA256, p.Config.ExecutorImage, p.SourceKind, p.Enabled).Scan(&p.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.db.QueryRow(ctx, `SELECT id,enabled FROM agent_profiles WHERE name=$1 AND revision=$2 AND config_sha256=$3 AND config_json=$4::jsonb AND source_kind=$5 AND protocol_major=2`, p.Name, p.Revision, p.ConfigSHA256, raw, p.SourceKind).Scan(&p.ID, &p.Enabled)
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrConflict
		}
	}
	return p, err
}
func (s *Store) ProfileV2(ctx context.Context, id string) (domain.ProfileV2, error) {
	var p domain.ProfileV2
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT id,name,revision,config_json,config_sha256,source_kind,enabled FROM agent_profiles WHERE id=$1 AND protocol_major=2`, id).Scan(&p.ID, &p.Name, &p.Revision, &raw, &p.ConfigSHA256, &p.SourceKind, &p.Enabled)
	if err != nil {
		return p, err
	}
	parsed, err := domain.ParseProfile(raw, p.SourceKind)
	if err == nil {
		var ok bool
		p.Config, ok = parsed.(domain.ProfileConfigV2)
		if !ok {
			err = domain.ErrProtocolVersion
		}
	}
	return p, err
}
func (s *Store) SeedDatasetV2(ctx context.Context, m domain.ManifestV2, sourceSHA string) (domain.DatasetV2, error) {
	return s.seedRegisteredDataset(ctx, domain.DatasetRegistration{Manifest: m, SourceSHA256: sourceSHA})
}
func (s *Store) seedRegisteredDataset(ctx context.Context, entry domain.DatasetRegistration) (domain.DatasetV2, error) {
	m, sourceSHA := entry.Manifest, entry.SourceSHA256
	role := entry.Role
	if role == "" {
		role = "registered"
	}
	d := domain.DatasetV2{ID: uuid.NewString(), SourceSHA256: sourceSHA, Manifest: m, Role: role}
	if err := m.Validate(); err != nil {
		return d, err
	}
	raw, err := domain.CanonicalJSON(m)
	if err != nil {
		return d, err
	}
	d.ManifestSHA256 = domain.SHA256(raw)
	err = s.db.QueryRow(ctx, `INSERT INTO dataset_versions(id,name,version,manifest_sha256,source_sha256,manifest_json,protocol_major,dataset_role) VALUES($1,$2,$3,$4,$5,$6,2,$7) ON CONFLICT(name,version) DO NOTHING RETURNING id`, d.ID, m.SuiteID, m.Revision, d.ManifestSHA256, sourceSHA, raw, role).Scan(&d.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.db.QueryRow(ctx, `SELECT id FROM dataset_versions WHERE name=$1 AND version=$2 AND manifest_sha256=$3 AND source_sha256=$4 AND manifest_json=$5::jsonb AND protocol_major=2 AND dataset_role=$6`, m.SuiteID, m.Revision, d.ManifestSHA256, sourceSHA, raw, role).Scan(&d.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrConflict
		}
	}
	return d, err
}
func (s *Store) DatasetV2(ctx context.Context, id string) (domain.DatasetV2, error) {
	return scanDatasetV2(s.db.QueryRow(ctx, `SELECT `+datasetV2Columns+` FROM catalog_datasets_v2 WHERE id=$1`, id))
}

const datasetV2Columns = `id,manifest_sha256,source_sha256,manifest_json,dataset_role,regression_number,COALESCE(regression_parent_id::text,''),members`

func scanDatasetV2(row pgx.Row) (domain.DatasetV2, error) {
	var d domain.DatasetV2
	var raw []byte
	err := row.Scan(&d.ID, &d.ManifestSHA256, &d.SourceSHA256, &raw, &d.Role, &d.RegressionNumber, &d.ParentID, &d.Members)
	if err != nil {
		return d, err
	}
	parsed, err := domain.ParseDataset(raw)
	if err == nil {
		var ok bool
		d.Manifest, ok = parsed.(domain.ManifestV2)
		if !ok {
			err = domain.ErrProtocolVersion
		}
	}
	return d, err
}
func (s *Store) CreateTaskV2(ctx context.Context, datasetID, caseID, profileID string) (domain.Task, error) {
	d, err := s.DatasetV2(ctx, datasetID)
	if err != nil {
		return domain.Task{}, err
	}
	p, err := s.ProfileV2(ctx, profileID)
	if err != nil {
		return domain.Task{}, err
	}
	raw, hash, err := domain.BuildSnapshotV2(d, caseID, p)
	if err != nil {
		return domain.Task{}, err
	}
	t := domain.Task{ProtocolMajor: 2, ID: uuid.NewString(), DatasetVersionID: d.ID, CaseID: caseID, ProfileID: p.ID, InputSnapshot: raw, InputSHA256: hash}
	err = s.db.QueryRow(ctx, `INSERT INTO tasks(id,dataset_version_id,case_id,profile_id,input_snapshot,input_sha256,protocol_major) VALUES($1,$2,$3,$4,$5,$6,2) RETURNING created_at`, t.ID, d.ID, caseID, p.ID, raw, hash).Scan(&t.CreatedAt)
	return t, err
}
