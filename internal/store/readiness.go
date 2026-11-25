package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
)

func (s *Store) DatasetMetricSource(ctx context.Context, id string) (source, revision, version string, metrics []json.RawMessage, err error) {
	err = s.db.QueryRow(ctx, `SELECT source||'/'||name,revision,harbor_version,metrics FROM harbor_dataset_sources WHERE dataset_id=$1`, id).Scan(&source, &revision, &version, &metrics)
	return
}

func (s *Store) ProfilesV2(ctx context.Context) ([]domain.ProfileV2, error) {
	rows, err := s.db.Query(ctx, `SELECT id,name,revision,config_json,config_sha256,source_kind,enabled FROM agent_profiles p WHERE protocol_major=2 AND NOT EXISTS(SELECT 1 FROM adapter_candidates c WHERE c.verification_profile_id=p.id) ORDER BY name,revision,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ProfileV2{}
	for rows.Next() {
		var p domain.ProfileV2
		var raw []byte
		if err = rows.Scan(&p.ID, &p.Name, &p.Revision, &raw, &p.ConfigSHA256, &p.SourceKind, &p.Enabled); err != nil {
			return nil, err
		}
		if err = domain.DecodeStrict(raw, &p.Config); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (s *Store) DatasetsV2(ctx context.Context) ([]domain.DatasetV2, error) {
	rows, err := s.db.Query(ctx, `SELECT `+datasetV2Columns+` FROM catalog_datasets_v2 ORDER BY name,version,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.DatasetV2{}
	for rows.Next() {
		d, err := scanDatasetV2(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *Store) Evaluators(ctx context.Context) ([]domain.EvaluatorRevision, error) {
	rows, err := s.db.Query(ctx, `SELECT id,name,revision,code_sha256,image,config,requirements,metrics,timeout_ms,network,uses_model FROM evaluator_revisions ORDER BY name,revision,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.EvaluatorRevision{}
	for rows.Next() {
		var e domain.EvaluatorRevision
		if err = rows.Scan(&e.ID, &e.Name, &e.Revision, &e.CodeSHA256, &e.Image, &e.Config, &e.Requirements, &e.Metrics, &e.TimeoutMS, &e.Network, &e.UsesModel); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RegisteredRules returns the newest supported implementation for a frozen image.
func (s *Store) RegisteredRules(ctx context.Context, current domain.EvaluatorRevision, supportedHashes []string) (domain.EvaluatorRevision, error) {
	var id string
	err := s.db.QueryRow(ctx, `SELECT id FROM evaluator_revisions
		WHERE image=$1 AND name=$2 AND code_sha256=ANY($3::text[]) AND network=false AND uses_model=false
		ORDER BY array_position($3::text[], code_sha256::text), (requirements ? 'atif_versions') DESC, revision DESC LIMIT 1`,
		current.Image, current.Name, supportedHashes).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return current, nil
	}
	if err != nil {
		return current, err
	}
	registered, err := s.Evaluator(ctx, id)
	if err != nil || registered.CodeSHA256 != current.CodeSHA256 {
		return registered, err
	}
	return current, nil
}
func (s *Store) Preparation(ctx context.Context, p domain.ProfileV2) (*domain.Preparation, error) {
	var prep domain.Preparation
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT state,checked_at,evidence FROM profile_preparations WHERE profile_id=$1 AND config_sha256=$2 AND executor_image=$3 AND adapter_version=$4 ORDER BY checked_at DESC,id DESC LIMIT 1`, p.ID, p.ConfigSHA256, p.Config.ExecutorImage, p.Config.Versions.Adapter).Scan(&prep.State, &prep.CheckedAt, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = domain.DecodeStrict(raw, &prep.Evidence); err != nil {
		return nil, err
	}
	return &prep, nil
}
func (s *Store) Readiness(ctx context.Context, deployment string, p domain.ProfileV2) (*domain.Readiness, error) {
	r := domain.Readiness{DeploymentID: deployment, ProfileID: p.ID, ConfigSHA256: p.ConfigSHA256, ExecutorImage: p.Config.ExecutorImage, AdapterVersion: p.Config.Versions.Adapter}
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT credential_state,resource_state,reason_codes,checked_at,preparation_sha256 FROM deployment_readiness WHERE deployment_id=$1 AND profile_id=$2 AND config_sha256=$3 AND executor_image=$4 AND adapter_version=$5`, deployment, p.ID, p.ConfigSHA256, p.Config.ExecutorImage, p.Config.Versions.Adapter).Scan(&r.CredentialState, &r.ResourceState, &raw, &r.CheckedAt, &r.PreparationSHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(raw, &r.ReasonCodes)
	return &r, err
}

// A late observation cannot replace a newer one. Identity is the entire key;
// mutable health values are the only columns in the conflict update.
func (s *Store) PutReadiness(ctx context.Context, r domain.Readiness) error {
	if !domain.OneOf(r.CredentialState, "configured", "unconfigured", "unknown") || !domain.OneOf(r.ResourceState, "ready", "not_ready", "unknown") || r.CheckedAt.IsZero() {
		return errors.New("invalid readiness observation")
	}
	if r.ReasonCodes == nil {
		r.ReasonCodes = []string{}
	}
	raw, err := json.Marshal(r.ReasonCodes)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO deployment_readiness(deployment_id,profile_id,config_sha256,executor_image,adapter_version,credential_state,resource_state,reason_codes,checked_at,preparation_sha256) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT(deployment_id,profile_id,config_sha256,executor_image,adapter_version) DO UPDATE SET credential_state=EXCLUDED.credential_state,resource_state=EXCLUDED.resource_state,reason_codes=EXCLUDED.reason_codes,checked_at=EXCLUDED.checked_at,preparation_sha256=EXCLUDED.preparation_sha256 WHERE deployment_readiness.checked_at<EXCLUDED.checked_at`, r.DeploymentID, r.ProfileID, r.ConfigSHA256, r.ExecutorImage, r.AdapterVersion, r.CredentialState, r.ResourceState, raw, r.CheckedAt, r.PreparationSHA256)
	return err
}

// PreparedMembers are exact resource bindings from a confirmed worker job.
func (s *Store) PreparedMembers(ctx context.Context, deployment string) (map[[3]string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT dataset_id, profile_id, case_id FROM available_harbor_members WHERE deployment=$1`, deployment)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[3]string]bool{}
	for rows.Next() {
		var k [3]string
		if err = rows.Scan(&k[0], &k[1], &k[2]); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}
