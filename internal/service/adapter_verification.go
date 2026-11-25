package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/trace"
	"github.com/jackc/pgx/v5"
)

type AdapterProof struct {
	Kind             string                     `json:"kind"`
	Model            string                     `json:"model"`
	Provider         string                     `json:"provider"`
	Exit             string                     `json:"agent_exit"`
	Deployment       string                     `json:"deployment"`
	Source           string                     `json:"source_sha256"`
	Candidate        string                     `json:"candidate_sha256"`
	ProfileSHA       string                     `json:"config_sha256"`
	Image            string                     `json:"executor_image"`
	Bridge           string                     `json:"bridge"`
	Dataset          string                     `json:"dataset_version_id"`
	Manifest         string                     `json:"manifest_sha256"`
	Case             string                     `json:"case_id"`
	Experiment       string                     `json:"experiment_id"`
	Attempt          string                     `json:"attempt_id"`
	InputSHA         string                     `json:"input_sha256"`
	Endpoint         string                     `json:"endpoint"`
	Wire             string                     `json:"wire"`
	Requests         int                        `json:"physical_requests"`
	Unattended       bool                       `json:"unattended"`
	ResourcesStopped bool                       `json:"resources_stopped"`
	Verifier         string                     `json:"verifier_artifact_sha256"`
	Rewards          map[string]json.RawMessage `json:"rewards"`
	Trace            string                     `json:"trace"`
	TraceReason      string                     `json:"trace_reason,omitempty"`
}
type CandidatePublish struct {
	SHA   string `json:"candidate_sha256"`
	Proof string `json:"proof_sha256"`
}

func (s *Service) checkCandidateAttempt(ctx context.Context, st *store.Store, sample string, e domain.Experiment) error {
	if s.V2SubmissionsDisabled || s.AdapterDataset == "" || s.AdapterCase == "" {
		return problem(422, "verification_disabled", "验证题目或实验提交不可用。")
	}
	base, err := st.CandidateAttemptBase(ctx, s.deployment(), sample, e.ID, e.AcceptanceManifestSHA256, s.AdapterDataset, s.AdapterCase)
	if errors.Is(err, pgx.ErrNoRows) {
		return problem(422, "verification_scope_mismatch", "候选、镜像、题目或运行范围已变化。")
	}
	if err != nil {
		return err
	}
	_, _, err = s.checkSubmission(ctx, st, PreflightInput{DatasetVersionID: s.AdapterDataset, CaseIDs: []string{s.AdapterCase}, ProfileIDs: []string{base}, RepeatCount: 1, fixedCandidateProbe: e.Purpose == "candidate_verification"})
	return err
}

// One bounded transition per row. A crash rolls back experiment, attempt,
// River job and proof binding together. Locked candidates cannot be double run.
func (s *Service) ReconcileAdapterCandidates(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT c.id FROM adapter_candidates c LEFT JOIN attempts a ON a.id=c.attempt_id WHERE c.deployment=$1 AND c.state='verifying' AND c.next_check_at<=clock_timestamp() AND (c.attempt_id IS NULL OR a.finished_at IS NOT NULL) ORDER BY c.next_check_at,c.created_at LIMIT 4 FOR UPDATE OF c SKIP LOCKED`, s.deployment())
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err = s.verifyAdapter(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Service) verifyAdapter(ctx context.Context, tx pgx.Tx, id string) error {
	var proof AdapterProof
	var cfg domain.ProfileConfigV2
	var base string
	err := tx.QueryRow(ctx, `SELECT c.verification_kind,c.deployment,c.source_sha,c.candidate_sha,c.config_sha,c.profile_config,coalesce(i.dataset_id::text,''),i.case_id,c.base_profile,coalesce(c.experiment_id::text,''),coalesce(c.attempt_id::text,'') FROM adapter_candidates c JOIN adapter_inputs i ON i.run_id=c.generation_id WHERE c.id=$1`, id).Scan(&proof.Kind, &proof.Deployment, &proof.Source, &proof.Candidate, &proof.ProfileSHA, &cfg, &proof.Dataset, &proof.Case, &base, &proof.Experiment, &proof.Attempt)
	if err != nil {
		return err
	}
	fail := func(state, reason string) error {
		_, e := tx.Exec(ctx, `UPDATE adapter_candidates SET state=$2,reason=$3 WHERE id=$1`, id, state, reason)
		return e
	}
	raw, err := domain.CanonicalJSON(cfg)
	if err != nil || domain.SHA256(raw) != proof.ProfileSHA || !domain.EvaluationModeConfigured(cfg) || cfg.CandidateCLI == nil || cfg.CandidateCLI.SHA != proof.Candidate || cfg.CandidateCLI.SourceSHA != proof.Source {
		return fail("needs_changes", "candidate_integrity_mismatch")
	}
	st := store.New(tx)
	if proof.Attempt == "" {
		if s.V2SubmissionsDisabled || s.AdapterDataset != proof.Dataset || s.AdapterCase != proof.Case {
			return fail("unsupported", "verification_configuration_changed")
		}
		in := PreflightInput{DatasetVersionID: proof.Dataset, CaseIDs: []string{proof.Case}, ProfileIDs: []string{base}, RepeatCount: 1}
		in.fixedCandidateProbe = proof.Kind == "scripted_endpoint"
		data, _, e := s.checkSubmission(ctx, st, in)
		var issue *Error
		if errors.As(e, &issue) {
			return fail("unsupported", issue.Code)
		}
		if e != nil {
			return e
		}
		p, e := st.SeedProfileV2(ctx, domain.ProfileV2{Name: "candidate-verification-" + id, Revision: "1", Config: cfg, SourceKind: "real", Enabled: true})
		if e != nil {
			return e
		}
		in.ProfileIDs = []string{p.ID}
		in.Purpose = "candidate_verification"
		if proof.Kind == "live_smoke" {
			in.Purpose = "candidate_live_smoke"
		}
		in.AcceptanceManifestSHA256 = proof.Candidate
		run, e := s.insertExperiment(ctx, tx, st, ExperimentInput{PreflightInput: in, Name: "CLI 接入验证 · " + cfg.AgentKind}, data, "real")
		if e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `UPDATE adapter_candidates SET verification_profile_id=$2,experiment_id=$3,attempt_id=(SELECT a.id FROM attempts a JOIN experiment_samples es ON es.task_id=a.task_id WHERE es.experiment_id=$3) WHERE id=$1`, id, p.ID, run.ExperimentID)
		return e
	}
	var state, grade, category, artifactID string
	err = tx.QueryRow(ctx, `SELECT a.state,coalesce(a.error_category,''),g.state,x.resources_stopped_at IS NOT NULL,x.input_sha256,t.input_snapshot->>'manifest_sha256',
	coalesce((SELECT id::text FROM artifacts WHERE owner_kind='attempt' AND owner_id=a.id AND role='verifier_record' AND state='published' LIMIT 1),''),
	coalesce(tr.completeness,'unavailable'),coalesce(nullif(tr.reason,''),'')
	FROM attempts a JOIN tasks t ON t.id=a.task_id JOIN execution_sessions x ON x.owner_kind='attempt' AND x.owner_id=a.id JOIN grade_runs g ON g.id=x.initial_grade_id LEFT JOIN trace_collections tr ON tr.attempt_id=a.id WHERE a.id=$1 AND a.deployment_id=$2`, proof.Attempt, proof.Deployment).Scan(&state, &category, &grade, &proof.ResourcesStopped, &proof.InputSHA, &proof.Manifest, &artifactID, &proof.Trace, &proof.TraceReason)
	if err != nil {
		return err
	}
	if state != "succeeded" {
		return fail("needs_changes", "agent_"+state+"_"+category)
	}
	if grade == "queued" || grade == "running" || grade == "cleanup_required" {
		return nil
	}
	if !proof.ResourcesStopped || grade != "succeeded" || artifactID == "" {
		return fail("needs_changes", "missing_harbor_verification")
	}
	artifact, deployment, err := st.ArtifactV2(ctx, artifactID)
	if err != nil {
		return err
	}
	root, err := trace.OwnerRoot(s.DataRoot, deployment, artifact.Owner)
	if err != nil {
		return err
	}
	file, err := artifacts.OpenPublishedFile(root, artifact)
	if err != nil {
		return fail("needs_changes", "verifier_artifact_unavailable")
	}
	record, err := io.ReadAll(io.LimitReader(file, domain.MaxProtocolBytes+1))
	file.Close()
	var vr evaluation.VerifierRecord
	if err != nil || domain.SHA256(record) != artifact.SHA256 || domain.DecodeStrict(record, &vr) != nil || vr.State != "succeeded" || vr.Rewards == nil || len(*vr.Rewards) == 0 {
		return fail("needs_changes", "missing_harbor_rewards")
	}
	var total int
	var receiptWindow bool
	err = tx.QueryRow(ctx, `SELECT (SELECT finished_at > clock_timestamp()-interval '2 minutes' FROM attempts WHERE id=$1),count(*),count(*) FILTER(WHERE EXISTS(SELECT 1 FROM usage_revisions v WHERE v.request_id=r.id AND (($2='scripted_endpoint' AND v.state='no_charge' AND v.evidence->>'source'='scripted_endpoint') OR ($2='live_smoke' AND v.state IN ('pending','estimated','provider_billed','no_charge') AND v.evidence->>'source' IN ('native','invoice') AND v.evidence->>'transport'='completed' AND v.evidence->>'outcome'='success')))) FROM usage_requests r WHERE r.owner_kind='attempt' AND r.owner_id=$1`, proof.Attempt, proof.Kind).Scan(&receiptWindow, &total, &proof.Requests)
	if err != nil {
		return err
	}
	if receiptWindow && total > 0 && proof.Requests != total {
		_, err = tx.Exec(ctx, `UPDATE adapter_candidates SET next_check_at=clock_timestamp()+interval '5 seconds' WHERE id=$1`, id)
		return err
	}
	if proof.Requests == 0 || proof.Requests != total {
		return fail("needs_changes", "verification_receipts_incomplete")
	}
	if proof.Trace == "unavailable" && proof.TraceReason == "" {
		proof.TraceReason = "agent_did_not_export_atif"
	}
	proof.Unattended = true
	proof.Verifier = artifact.SHA256
	proof.Rewards = *vr.Rewards
	proof.Endpoint = "control-plane-scripted-v1"
	if proof.Kind == "live_smoke" {
		proof.Endpoint = cfg.Metering.URL
	}
	proof.Provider = cfg.Provider
	proof.Model = cfg.Model
	proof.Exit = state
	proof.Bridge = cfg.Versions.Adapter
	proof.Image = cfg.ExecutorImage
	m, _ := cfg.CandidateCLI.Manifest()
	proof.Wire = m.Wire
	raw, err = domain.CanonicalJSON(proof)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE adapter_candidates SET state='verified',proof=$2,proof_sha=$3 WHERE id=$1`, id, raw, domain.SHA256(raw))
	return err
}
func (s *Service) PublishAdapter(ctx context.Context, id string, in CandidatePublish) (AdapterCandidate, error) {
	if !domain.ValidID(id) {
		return AdapterCandidate{}, problem(422, "invalid_id", "invalid candidate id")
	}
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var state, target, hash, proofHash, configHash string
		var cfg *domain.ProfileConfigV2
		var proof *AdapterProof
		err := tx.QueryRow(ctx, `SELECT state,target,candidate_sha,proof_sha,config_sha,profile_config,proof FROM adapter_candidates WHERE id=$1 AND deployment=$2 FOR UPDATE`, id, s.deployment()).Scan(&state, &target, &hash, &proofHash, &configHash, &cfg, &proof)
		if err != nil {
			return err
		}
		if in.SHA != hash || in.Proof != proofHash || cfg == nil || proof == nil || !domain.OneOf(state, "verified", "published") {
			return problem(409, "candidate_not_publishable", "候选、验证状态或证据哈希已变化。")
		}
		raw, _ := domain.CanonicalJSON(proof)
		frozen, _ := domain.CanonicalJSON(cfg)
		if domain.SHA256(raw) != proofHash || domain.SHA256(frozen) != configHash || cfg.CandidateCLI == nil || cfg.CandidateCLI.SHA != hash || proof.Deployment != s.deployment() || proof.ProfileSHA != configHash || proof.Candidate != hash || proof.Source != cfg.CandidateCLI.SourceSHA || !domain.EvaluationModeConfigured(*cfg) {
			return problem(409, "candidate_proof_mismatch", "候选或证明完整性校验失败。")
		}
		if state == "published" {
			return nil
		}
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "publish-adapter:"+s.deployment()+":"+target)
		if err != nil {
			return err
		}
		var newer bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM adapter_candidates newer,adapter_candidates old WHERE old.id=$1 AND newer.deployment=old.deployment AND newer.target=old.target AND (newer.generation_id<>old.generation_id OR (newer.verification_kind=old.verification_kind AND newer.config_sha=old.config_sha)) AND (newer.created_at,newer.id)>(old.created_at,old.id))`, id).Scan(&newer)
		if err != nil {
			return err
		}
		if newer {
			return problem(409, "candidate_superseded", "该目标有更新的修订。")
		}
		st := store.New(tx)
		// Include the full config hash so changes to image, route and model
		// yield a new immutable profile even when guest files are identical.
		name := cfg.AgentKind + "@" + s.deployment()
		revision := configHash
		entry := domain.ProfileRegistration{Name: name, Revision: revision, SourceKind: "real", Enabled: true, Config: *cfg, Preparation: domain.Preparation{State: "verified", CheckedAt: time.Now().UTC().Truncate(time.Microsecond), Evidence: domain.PreparationEvidence{DatasetManifestSHA256s: []string{proof.Manifest}, Versions: cfg.Versions, Source: proof.Kind, ProofSHA256: proofHash, Connectivity: "reachable", Unattended: true, Budgets: domain.BudgetEnforcement{Time: "enforced", Cost: "estimated", Tokens: "unsupported"}}}}
		_, err = st.ImportCatalog(ctx, domain.CatalogRegistration{SchemaVersion: "2.0", Profiles: []domain.ProfileRegistration{entry}})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE adapter_candidates SET state='published',profile_id=(SELECT id FROM agent_profiles WHERE name=$2 AND revision=$3 AND config_sha256=$3) WHERE id=$1`, id, name, revision)
		return err
	})
	if err != nil {
		return AdapterCandidate{}, translate(err)
	}
	return s.AdapterCandidate(ctx, id)
}
