package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func traceUUID(s string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(s)).String() }

// Serialize quota accounting with the owning session, across concurrent retries.
func RegisterArtifact(ctx context.Context, pool *pgxpool.Pool, a domain.ArtifactV2) error {
	if !a.Valid() || a.State != "published" {
		return ErrConflict
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	var owner string
	if err = tx.QueryRow(ctx, `SELECT owner_id FROM execution_sessions WHERE owner_kind=$1 AND owner_id=$2 FOR UPDATE`, a.Owner.Kind, a.Owner.ID).Scan(&owner); err != nil {
		return err
	}
	var old domain.ArtifactV2
	old, _, err = New(tx).ArtifactV2(ctx, a.ID)
	if err == nil {
		if old != a {
			return ErrConflict
		}
		return tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var total, raw int64
	if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(size),0),COALESCE(sum(size) FILTER(WHERE role='raw_trace'),0) FROM artifacts WHERE owner_kind=$1 AND owner_id=$2`, a.Owner.Kind, a.Owner.ID).Scan(&total, &raw); err != nil {
		return err
	}
	if total+a.Size > domain.MaxRunBytes || a.Role == "raw_trace" && raw+a.Size > domain.MaxRawTraceBytes {
		return ErrConflict
	}
	_, err = tx.Exec(ctx, `INSERT INTO artifacts(id,owner_kind,owner_id,role,relative_path,size,sha256,state,redaction_version) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ID, a.Owner.Kind, a.Owner.ID, a.Role, a.Path, a.Size, a.SHA256, a.State, a.RedactionVersion)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Store) ArtifactV2(ctx context.Context, id string) (a domain.ArtifactV2, deployment string, err error) {
	err = s.db.QueryRow(ctx, `SELECT a.id,a.owner_kind,a.owner_id,a.role,a.relative_path,a.size,a.sha256,a.state,a.redaction_version,s.deployment_id FROM artifacts a JOIN execution_sessions s ON (s.owner_kind,s.owner_id)=(a.owner_kind,a.owner_id) WHERE a.id=$1 AND a.state='published'`, id).Scan(&a.ID, &a.Owner.Kind, &a.Owner.ID, &a.Role, &a.Path, &a.Size, &a.SHA256, &a.State, &a.RedactionVersion, &deployment)
	return
}
