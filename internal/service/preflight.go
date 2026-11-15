package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"context"
	"math/big"
	"strings"
	"time"
)

const ReadinessTTL = 120 * time.Second

type CheckIssue struct {
	Code      string `json:"code"`
	Field     string `json:"field"`
	ProfileID string `json:"profile_id,omitempty"`
	Message   string `json:"message"`
}
type PreflightInput struct {
	DatasetVersionID         string   `json:"dataset_version_id" format:"uuid"`
	ProfileIDs               []string `json:"profile_ids" minItems:"1" maxItems:"2"`
	CaseIDs                  []string `json:"case_ids" minItems:"1" maxItems:"50"`
	Purpose                  string   `json:"purpose,omitempty" enum:"normal,acceptance" default:"normal"`
	AcceptanceManifestSHA256 string   `json:"acceptance_manifest_sha256,omitempty"`
	RequireNativeTrace       bool     `json:"require_native_trace,omitempty"`
	RequireLiveTrace         bool     `json:"require_live_trace,omitempty"`
	RequireCostLimit         bool     `json:"require_cost_limit,omitempty"`
	MaxTotalCostUSD          string   `json:"max_total_cost_usd,omitempty"`
}
type PreflightView struct {
	Ready       bool         `json:"ready"`
	CheckedAt   time.Time    `json:"checked_at"`
	Scope       []string     `json:"scope"`
	Purpose     string       `json:"purpose"`
	SourceKind  string       `json:"source_kind"`
	SampleCount int          `json:"sample_count"`
	Errors      []CheckIssue `json:"errors"`
	Warnings    []CheckIssue `json:"warnings"`
}
type catalogState struct {
	datasets     []domain.DatasetV2
	profiles     []domain.ProfileV2
	evaluators   []domain.EvaluatorRevision
	preparations map[string]*domain.Preparation
	readiness    map[string]*domain.Readiness
}

func (s *Service) loadCatalog(ctx context.Context) (catalogState, error) {
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return catalogState{}, err
	}
	defer tx.Rollback(ctx)
	return s.loadCatalogFrom(ctx, store.New(tx))
}

// Submission reuses the same gate inside its business transaction.
func (s *Service) loadCatalogFrom(ctx context.Context, st *store.Store) (catalogState, error) {
	data := catalogState{preparations: map[string]*domain.Preparation{}, readiness: map[string]*domain.Readiness{}}
	var err error
	if data.datasets, err = st.DatasetsV2(ctx); err != nil {
		return data, err
	}
	if data.profiles, err = st.ProfilesV2(ctx); err != nil {
		return data, err
	}
	if data.evaluators, err = st.Evaluators(ctx); err != nil {
		return data, err
	}
	for _, p := range data.profiles {
		if data.preparations[p.ID], err = st.Preparation(ctx, p); err != nil {
			return data, err
		}
		if data.readiness[p.ID], err = st.Readiness(ctx, s.deployment(), p); err != nil {
			return data, err
		}
	}
	return data, nil
}
func (s *Service) Preflight(ctx context.Context, input PreflightInput) (PreflightView, error) {
	data, err := s.loadCatalog(ctx)
	if err != nil {
		return PreflightView{}, translate(err)
	}
	view := s.checkPreflight(input, data, time.Now().UTC())
	if s.V2SubmissionsDisabled {
		view.Ready = false
		view.Errors = append(view.Errors, issue("submissions_disabled", "profile_ids", ""))
	}
	return view, nil
}
func issue(code, field, id string) CheckIssue {
	return CheckIssue{Code: code, Field: field, ProfileID: id, Message: checkMessages[code]}
}

var checkMessages = map[string]string{
	"submissions_disabled": "管理员已暂停 v2 新执行与复评；历史结果仍可查看，请联系管理员完成部署检查后启用。",
	"dataset_unavailable":  "请选择已登记的题集版本。", "profile_unavailable": "请选择已登记且启用的配置。", "selection_limit": "请选择 1 至 50 道题和最多两个不同配置。",
	"case_unavailable": "选择的题目不属于该题集版本。", "mixed_source_kind": "模拟配置与真实配置不能用于同一次比较。", "version_unsupported": "该配置的执行协议或 Harbor 版本尚不支持。",
	"preparation_missing": "请管理员登记该版本的准备证据。", "template_unverified": "该模板尚未通过验证，日常运行不可用。", "template_disabled": "管理员已禁用该模板。",
	"preparation_invalid": "准备证据与配置不匹配，请管理员重新检查。", "unattended_unverified": "该配置缺少无人值守权限验证。", "connectivity_unverified": "执行环境连通性尚未验证，请管理员检查。",
	"worker_unavailable": "没有匹配的 worker 就绪记录。", "worker_stale": "worker 就绪记录已过期，请检查 worker。", "worker_unknown": "worker 检查尚未获得确定结果。",
	"credentials_missing": "该配置所需凭据未在 worker 配置。", "resources_unavailable": "worker 的镜像、目录或磁盘检查未通过。", "real_runs_disabled": "本部署尚未开启真实运行。",
	"budget_not_enforceable": "该配置不能强制执行所要求的预算。", "cost_estimated": "金额仅可估算，不能作为硬限制。", "budget_invalid": "预算必须为有效的十进制金额。", "total_budget_exceeded": "所选配置和题数的预算合计超过本次上限。",
	"capability_unsupported": "该配置不支持所要求的轨迹能力。", "evaluator_unavailable": "题目引用的评分版本尚未登记或不适用于无模型验证。",
	"acceptance_not_authorized": "验收用途必须匹配隔离部署中管理员批准的固定清单。", "preflight_not_reservation": "预检不预留资源；启动前仍会重新核查。",
}

func (s *Service) profileIssues(p domain.ProfileV2, prep *domain.Preparation, ready *domain.Readiness, now time.Time, acceptance bool) ([]CheckIssue, []CheckIssue) {
	errors, warnings := []CheckIssue{}, []CheckIssue{}
	add := func(code string) { errors = append(errors, issue(code, "profile_ids", p.ID)) }
	if !p.Enabled {
		add("profile_unavailable")
	}
	if p.Config.Validate(p.SourceKind) != nil || p.Config.Versions.Harbor != "0.25.0" {
		add("version_unsupported")
	}
	if p.SourceKind == "real" && !s.RealRunsEnabled {
		add("real_runs_disabled")
	}
	if prep == nil {
		add("preparation_missing")
	} else {
		if prep.Validate(p, now) != nil {
			add("preparation_invalid")
		}
		if prep.State == "disabled" {
			add("template_disabled")
		} else if prep.State != "verified" && !acceptance {
			add("template_unverified")
		}
		if !prep.Evidence.Unattended {
			add("unattended_unverified")
		}
		if p.SourceKind == "real" && prep.Evidence.Connectivity != "reachable" {
			add("connectivity_unverified")
		}
		if prep.Evidence.Budgets.Time != "enforced" {
			add("budget_not_enforceable")
		}
		if prep.Evidence.Budgets.Cost != "enforced" {
			warnings = append(warnings, issue("cost_estimated", "budget", p.ID))
		}
	}
	switch {
	case ready == nil:
		add("worker_unavailable")
	case ready.PreparationSHA256 != preparationHash(prep):
		add("worker_unavailable")
	case ready.CheckedAt.IsZero() || ready.CheckedAt.After(now) || now.Sub(ready.CheckedAt) > ReadinessTTL:
		add("worker_stale")
	default:
		if ready.CredentialState == "unknown" || ready.ResourceState == "unknown" {
			add("worker_unknown")
		}
		if ready.CredentialState == "unconfigured" {
			add("credentials_missing")
		}
		if ready.ResourceState == "not_ready" {
			add("resources_unavailable")
		}
	}
	return errors, warnings
}
func (s *Service) acceptanceAllowed(in PreflightInput, data catalogState) bool {
	plan := s.AcceptanceManifest
	if !s.AcceptanceMode || !s.RealRunsEnabled || !strings.HasPrefix(s.deployment(), "acceptance-") || plan == nil || plan.DeploymentID != s.deployment() || !domain.SHA256Pattern.MatchString(s.AcceptanceManifestSHA256) || in.AcceptanceManifestSHA256 != s.AcceptanceManifestSHA256 || plan.DatasetVersionID != in.DatasetVersionID || len(plan.Profiles) != len(in.ProfileIDs) || len(plan.CaseIDs) != len(in.CaseIDs) {
		return false
	}
	found := false
	for _, d := range data.datasets {
		if d.ID == plan.DatasetVersionID && d.ManifestSHA256 == plan.ManifestSHA256 {
			found = true
		}
	}
	if !found {
		return false
	}
	for _, id := range in.ProfileIDs {
		matched := false
		for _, bound := range plan.Profiles {
			for _, p := range data.profiles {
				if id == bound.ID && p.ID == id && p.ConfigSHA256 == bound.ConfigSHA256 && p.SourceKind == "real" {
					matched = true
				}
			}
		}
		if !matched {
			return false
		}
	}
	for _, id := range in.CaseIDs {
		matched := false
		for _, allowed := range plan.CaseIDs {
			if id == allowed {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
func (s *Service) checkPreflight(in PreflightInput, data catalogState, now time.Time) PreflightView {
	if in.Purpose == "" {
		in.Purpose = "normal"
	}
	out := PreflightView{CheckedAt: now, Scope: []string{"catalog_identity", "preparation_evidence", "capabilities", "budget", "worker_snapshot"}, Purpose: in.Purpose, Errors: []CheckIssue{}, Warnings: []CheckIssue{issue("preflight_not_reservation", "", "")}}
	add := func(code, field string) { out.Errors = append(out.Errors, issue(code, field, "")) }
	if len(in.ProfileIDs) < 1 || len(in.ProfileIDs) > 2 || len(in.CaseIDs) < 1 || len(in.CaseIDs) > 50 {
		add("selection_limit", "profile_ids")
	}
	for _, ids := range [][]string{in.ProfileIDs, in.CaseIDs} {
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				add("selection_limit", "selection")
			}
			seen[id] = true
		}
	}
	var dataset *domain.DatasetV2
	for i := range data.datasets {
		if data.datasets[i].ID == in.DatasetVersionID {
			dataset = &data.datasets[i]
		}
	}
	if dataset == nil {
		add("dataset_unavailable", "dataset_version_id")
	} else {
		for _, id := range in.CaseIDs {
			found := false
			for _, c := range dataset.Manifest.Tasks {
				if c.ID == id {
					found = true
					validEvaluator := false
					for _, e := range data.evaluators {
						if c.VerifierRevision == e.Name+"@"+e.Revision && !e.UsesModel {
							validEvaluator = true
						}
					}
					if !validEvaluator {
						add("evaluator_unavailable", "case_ids")
					}
				}
			}
			if !found {
				add("case_unavailable", "case_ids")
			}
		}
	}
	acceptance := in.Purpose == "acceptance" && s.acceptanceAllowed(in, data)
	if !domain.OneOf(in.Purpose, "normal", "acceptance") || in.Purpose == "acceptance" && !acceptance || in.Purpose == "normal" && in.AcceptanceManifestSHA256 != "" {
		add("acceptance_not_authorized", "purpose")
	}
	total := new(big.Rat)
	for _, id := range in.ProfileIDs {
		var p *domain.ProfileV2
		for i := range data.profiles {
			if data.profiles[i].ID == id {
				p = &data.profiles[i]
			}
		}
		if p == nil {
			add("profile_unavailable", "profile_ids")
			continue
		}
		if out.SourceKind == "" {
			out.SourceKind = p.SourceKind
		} else if out.SourceKind != p.SourceKind {
			add("mixed_source_kind", "profile_ids")
		}
		prep := data.preparations[id]
		errs, warnings := s.profileIssues(*p, prep, data.readiness[id], now, acceptance)
		out.Errors = append(out.Errors, errs...)
		out.Warnings = append(out.Warnings, warnings...)
		if prep != nil && dataset != nil {
			bound := false
			for _, hash := range prep.Evidence.DatasetManifestSHA256s {
				if hash == dataset.ManifestSHA256 {
					bound = true
				}
			}
			if !bound {
				out.Errors = append(out.Errors, issue("preparation_invalid", "dataset_version_id", id))
			}
		}
		if in.RequireNativeTrace && !p.Config.Capabilities.NativeTrace || in.RequireLiveTrace && !p.Config.Capabilities.LiveTrace {
			out.Errors = append(out.Errors, issue("capability_unsupported", "capabilities", id))
		}
		if in.RequireCostLimit && (prep == nil || prep.Evidence.Budgets.Cost != "enforced") {
			out.Errors = append(out.Errors, issue("budget_not_enforceable", "require_cost_limit", id))
		}
		cost, ok := budgetAmount(p.Config.Budget.MaxCostUSD)
		if !ok {
			add("budget_invalid", "budget")
		} else {
			total.Add(total, cost)
		}
	}
	if in.MaxTotalCostUSD != "" {
		cap, ok := budgetAmount(in.MaxTotalCostUSD)
		if !ok {
			add("budget_invalid", "max_total_cost_usd")
		} else {
			total.Mul(total, new(big.Rat).SetInt64(int64(len(in.CaseIDs))))
			if total.Cmp(cap) > 0 {
				add("total_budget_exceeded", "max_total_cost_usd")
			}
		}
	}
	out.SampleCount = len(in.CaseIDs) * len(in.ProfileIDs)
	out.Ready = len(out.Errors) == 0
	return out
}

func budgetAmount(raw string) (*big.Rat, bool) {
	if len(raw) > 40 || !domain.DecimalPattern.MatchString(raw) {
		return nil, false
	}
	return new(big.Rat).SetString(raw)
}
