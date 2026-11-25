package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"context"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// An explicit, idempotent consent for one case and one registered route. The
// package is reused byte-for-byte. No second assistant generation is billed.
type CandidateSmokeInput struct {
	CandidatePublish
	Route   string `json:"route_profile_id" format:"uuid"`
	Confirm bool   `json:"confirm_real_model"`
}

func (s *Service) StartAdapterSmoke(ctx context.Context, id, key string, in CandidateSmokeInput) (AcceptedResponse[AnalysisAccepted], error) {
	var empty AcceptedResponse[AnalysisAccepted]
	if !in.Confirm || !domain.ValidID(id) || !domain.ValidID(in.Route) {
		return empty, problem(422, "live_consent_required", "选择运行配置并明确确认一次真实模型验证。")
	}
	return idempotent(s, ctx, "POST /adapter-candidates/"+id+"/live-smoke@"+s.deployment(), key, in, func(tx pgx.Tx) (AnalysisAccepted, error) {
		var out AnalysisAccepted
		var state, hash, proofHash, dataset, caseID string
		var old *domain.ProfileConfigV2
		err := tx.QueryRow(ctx, `SELECT c.state,c.candidate_sha,c.proof_sha,c.profile_config,coalesce(i.dataset_id::text,''),i.case_id FROM adapter_candidates c JOIN adapter_inputs i ON i.run_id=c.generation_id WHERE c.id=$1 AND c.deployment=$2 FOR SHARE OF c`, id, s.deployment()).Scan(&state, &hash, &proofHash, &old, &dataset, &caseID)
		if err != nil {
			return out, err
		}
		if old == nil || !domain.OneOf(state, "verified", "published") || in.SHA != hash || in.Proof != proofHash {
			return out, problem(409, "candidate_proof_mismatch", "请刷新并确认已通过验证的候选。")
		}
		if s.V2SubmissionsDisabled || s.AdapterDataset != dataset || s.AdapterCase != caseID {
			return out, problem(422, "verification_configuration_changed", "部署的验证题目已更改。")
		}
		st := store.New(tx)
		route, err := st.ProfileV2(ctx, in.Route)
		if err != nil {
			return out, err
		}
		c := route.Config
		if !route.Enabled || route.SourceKind != "real" || c.ExecutorImage != old.ExecutorImage || c.Metering == nil || c.Provider != s.MeterProvider || c.CredentialRef != s.MeterAccount || c.Metering.URL != s.MeterURL {
			return out, problem(422, "live_route_unavailable", "选择同一部署、执行镜像和计量账户上已准备的模型配置。")
		}
		_, _, err = s.checkSubmission(ctx, st, PreflightInput{DatasetVersionID: dataset, CaseIDs: []string{caseID}, ProfileIDs: []string{route.ID}, RepeatCount: 1})
		if err != nil {
			return out, err
		}
		c.AgentKind, c.HarborAgent, c.CandidateCLI, c.Versions, c.PermissionMode, c.Capabilities = old.AgentKind, nil, old.CandidateCLI, old.Versions, old.PermissionMode, old.Capabilities
		if err = c.Validate("real"); err != nil {
			return out, err
		}
		raw, err := domain.CanonicalJSON(c)
		if err != nil {
			return out, err
		}
		out = AnalysisAccepted{ID: uuid.NewString(), State: "verifying"}
		_, err = tx.Exec(ctx, `INSERT INTO adapter_candidates(id,generation_id,parent_revision,base_profile,verification_kind,deployment,target,source_sha,candidate_sha,files,inventory,profile_config,config_sha,state)
		SELECT $1,generation_id,id,$3,'live_smoke',deployment,target,source_sha,candidate_sha,files,inventory,$4,$5,'verifying' FROM adapter_candidates WHERE id=$2`, out.ID, id, route.ID, raw, domain.SHA256(raw))
		return out, err
	})
}
