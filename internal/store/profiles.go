package store

import (
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *Store) SeedProfile(ctx context.Context, p domain.Profile) (domain.Profile, error) {
	if err := p.Config.Validate(p.SourceKind); err != nil {
		return p, err
	}
	if !config.ImageID.MatchString(p.RunnerImageID) {
		return p, errors.New("profile requires fixed runner image identity")
	}
	raw, err := domain.CanonicalJSON(p.Config)
	if err != nil {
		return p, err
	}
	p.ConfigSHA256 = domain.SHA256(raw)
	p.ID = uuid.NewString()
	var id string
	err = s.db.QueryRow(ctx, `INSERT INTO agent_profiles(id,name,revision,config_json,config_sha256,runner_image_id,source_kind,enabled) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(name,revision) DO NOTHING RETURNING id`, p.ID, p.Name, p.Revision, raw, p.ConfigSHA256, p.RunnerImageID, p.SourceKind, p.Enabled).Scan(&id)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return p, err
	}
	err = s.db.QueryRow(ctx, `SELECT id,enabled FROM agent_profiles WHERE name=$1 AND revision=$2 AND config_sha256=$3 AND runner_image_id=$4 AND source_kind=$5 AND config_json=$6::jsonb`, p.Name, p.Revision, p.ConfigSHA256, p.RunnerImageID, p.SourceKind, raw).Scan(&p.ID, &p.Enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrConflict
	}
	return p, err
}
func (s *Store) Profile(ctx context.Context, id string) (domain.Profile, error) {
	var p domain.Profile
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT id,name,revision,config_json,config_sha256,runner_image_id,source_kind,enabled FROM agent_profiles WHERE id=$1 AND protocol_major=1`, id).Scan(&p.ID, &p.Name, &p.Revision, &raw, &p.ConfigSHA256, &p.RunnerImageID, &p.SourceKind, &p.Enabled)
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(raw, &p.Config)
	return p, err
}
