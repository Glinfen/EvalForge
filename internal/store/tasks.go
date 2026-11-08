package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"github.com/google/uuid"
)

func (s *Store) CreateTask(ctx context.Context, datasetID, caseID, profileID string) (domain.Task, error) {
	d, err := s.Dataset(ctx, datasetID)
	if err != nil {
		return domain.Task{}, err
	}
	p, err := s.Profile(ctx, profileID)
	if err != nil {
		return domain.Task{}, err
	}
	raw, hash, err := domain.BuildSnapshot(d, caseID, p)
	if err != nil {
		return domain.Task{}, err
	}
	t := domain.Task{ID: uuid.NewString(), DatasetVersionID: d.ID, CaseID: caseID, ProfileID: p.ID, InputSnapshot: raw, InputSHA256: hash}
	err = s.db.QueryRow(ctx, `INSERT INTO tasks(id,dataset_version_id,case_id,profile_id,input_snapshot,input_sha256) VALUES($1,$2,$3,$4,$5,$6) RETURNING created_at`, t.ID, t.DatasetVersionID, t.CaseID, t.ProfileID, t.InputSnapshot, t.InputSHA256).Scan(&t.CreatedAt)
	return t, err
}
func (s *Store) Task(ctx context.Context, id string) (domain.Task, error) {
	var t domain.Task
	err := s.db.QueryRow(ctx, `SELECT id,dataset_version_id,case_id,profile_id,input_snapshot,input_sha256,created_at,protocol_major FROM tasks WHERE id=$1`, id).Scan(&t.ID, &t.DatasetVersionID, &t.CaseID, &t.ProfileID, &t.InputSnapshot, &t.InputSHA256, &t.CreatedAt, &t.ProtocolMajor)
	return t, err
}
