package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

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
