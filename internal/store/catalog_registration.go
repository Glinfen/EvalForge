package store

import (
	"agentcontrolplane/internal/domain"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"time"
)

type CatalogSeedResult struct{ Datasets, Profiles, Evaluators int }

// ImportCatalog must be called inside the caller's transaction. No partial
// registration survives a conflicting entry, including preparation evidence.
func (s *Store) ImportCatalog(ctx context.Context, c domain.CatalogRegistration) (CatalogSeedResult, error) {
	var result CatalogSeedResult
	if err := c.Validate(time.Now().UTC()); err != nil {
		return result, err
	}
	for _, e := range c.Evaluators {
		if err := s.seedEvaluator(ctx, e); err != nil {
			return result, err
		}
		result.Evaluators++
	}
	for _, d := range c.Datasets {
		if _, err := s.seedRegisteredDataset(ctx, d); err != nil {
			return result, err
		}
		result.Datasets++
	}
	datasets, err := s.DatasetsV2(ctx)
	if err != nil {
		return result, err
	}
	evaluators, err := s.Evaluators(ctx)
	if err != nil {
		return result, err
	}
	validDatasets := map[string]bool{}
	for _, d := range datasets {
		valid := true
		for _, item := range d.Manifest.Tasks {
			found := false
			for _, e := range evaluators {
				if item.VerifierRevision == e.Name+"@"+e.Revision && !e.UsesModel {
					found = true
				}
			}
			valid = valid && found
		}
		validDatasets[d.ManifestSHA256] = valid
	}
	for _, d := range c.Datasets {
		raw, err := domain.CanonicalJSON(d.Manifest)
		if err != nil {
			return result, err
		}
		if !validDatasets[domain.SHA256(raw)] {
			return result, errors.New("dataset requires registered non-model verifier revisions")
		}
	}
	for _, entry := range c.Profiles {
		if b := entry.Config.CandidateCLI; b != nil {
			raw, e := domain.CanonicalJSON(entry.Config)
			if e != nil {
				return result, e
			}
			var ok bool
			e = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM adapter_candidates WHERE state IN ('verified','published') AND verification_kind=$1 AND proof_sha=$2 AND config_sha=$3 AND profile_config=$4::jsonb AND source_sha=$5 AND candidate_sha=$6 AND proof->>'manifest_sha256'=ANY($7::text[]))`, entry.Preparation.Evidence.Source, entry.Preparation.Evidence.ProofSHA256, domain.SHA256(raw), raw, b.SourceSHA, b.SHA, entry.Preparation.Evidence.DatasetManifestSHA256s).Scan(&ok)
			if e != nil {
				return result, e
			}
			if !ok || len(entry.Preparation.Evidence.DatasetManifestSHA256s) != 1 {
				return result, errors.New("candidate registration requires server-bound verification evidence")
			}
		}
		for _, hash := range entry.Preparation.Evidence.DatasetManifestSHA256s {
			if !validDatasets[hash] {
				return result, errors.New("preparation references unavailable dataset or verifier")
			}
		}
		p, err := s.SeedProfileV2(ctx, domain.ProfileV2{Name: entry.Name, Revision: entry.Revision, Config: entry.Config, SourceKind: entry.SourceKind, Enabled: entry.Enabled})
		if err != nil {
			return result, err
		}
		raw, err := domain.CanonicalJSON(entry.Preparation.Evidence)
		if err != nil {
			return result, err
		}
		identity, err := domain.CanonicalJSON(struct {
			ProfileID   string
			Preparation domain.Preparation
		}{p.ID, entry.Preparation})
		if err != nil {
			return result, err
		}
		id := uuid.NewSHA1(uuid.NameSpaceOID, identity).String()
		_, err = s.db.Exec(ctx, `INSERT INTO profile_preparations(id,profile_id,config_sha256,executor_image,adapter_version,state,evidence,checked_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(id) DO NOTHING`, id, p.ID, p.ConfigSHA256, p.Config.ExecutorImage, p.Config.Versions.Adapter, entry.Preparation.State, raw, entry.Preparation.CheckedAt)
		if err != nil {
			return result, err
		}
		result.Profiles++
	}
	return result, nil
}
func (s *Store) seedEvaluator(ctx context.Context, e domain.EvaluatorRevision) error {
	// Concurrent imports of the same revision collide on both its UUID and
	// its name/revision key. Resolve either conflict by checking the full row.
	_, err := s.db.Exec(ctx, `INSERT INTO evaluator_revisions(id,name,revision,code_sha256,image,config,requirements,metrics,timeout_ms,network,uses_model) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`, e.ID, e.Name, e.Revision, e.CodeSHA256, e.Image, e.Config, e.Requirements, e.Metrics, e.TimeoutMS, e.Network, e.UsesModel)
	if err != nil {
		return err
	}
	var matches bool
	err = s.db.QueryRow(ctx, `SELECT id=$3 AND code_sha256=$4 AND image=$5 AND config=$6::jsonb AND requirements=$7::jsonb AND metrics=$8::jsonb AND timeout_ms=$9 AND network=$10 AND uses_model=$11 FROM evaluator_revisions WHERE name=$1 AND revision=$2`, e.Name, e.Revision, e.ID, e.CodeSHA256, e.Image, e.Config, e.Requirements, e.Metrics, e.TimeoutMS, e.Network, e.UsesModel).Scan(&matches)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if !matches {
		return ErrConflict
	}
	return nil
}
