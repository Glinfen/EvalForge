package service

import (
	"agentcontrolplane/internal/domain"
	"context"
	"time"
)

type CatalogDataset struct {
	Harbor           *domain.HarborInventory `json:"harbor,omitempty"`
	Role             string                  `json:"dataset_role"`
	RegressionNumber int                     `json:"regression_number,omitempty"`
	Cases            []CatalogCase           `json:"cases"`
	ID               string                  `json:"id"`
	Name             string                  `json:"name"`
	Revision         string                  `json:"revision"`
	ManifestSHA256   string                  `json:"manifest_sha256"`
	CaseIDs          []string                `json:"case_ids"`
}
type CatalogCase struct {
	ID               string `json:"id"`
	Instruction      string `json:"instruction"`
	EnvironmentImage string `json:"environment_image"`
	VerifierRevision string `json:"verifier_revision"`
	BaselineSHA256   string `json:"baseline_sha256"`
}
type CatalogProfile struct {
	ID                   string                   `json:"id"`
	Name                 string                   `json:"name"`
	Revision             string                   `json:"revision"`
	ConfigSHA256         string                   `json:"config_sha256"`
	SourceKind           string                   `json:"source_kind"`
	AgentKind            string                   `json:"agent_kind"`
	Model                string                   `json:"model"`
	ModelParameters      domain.ModelParameters   `json:"model_parameters"`
	Versions             domain.Versions          `json:"versions"`
	Capabilities         domain.Capabilities      `json:"capabilities"`
	Budget               domain.BudgetV2          `json:"budget"`
	BudgetEnforcement    domain.BudgetEnforcement `json:"budget_enforcement"`
	PreparationState     string                   `json:"preparation_state"`
	PreparationCheckedAt *time.Time               `json:"preparation_checked_at"`
	Connectivity         string                   `json:"connectivity"`
	CredentialState      string                   `json:"credential_state"`
	ResourceState        string                   `json:"resource_state"`
	ReadinessState       string                   `json:"readiness_state"`
	ReadinessCheckedAt   *time.Time               `json:"readiness_checked_at"`
	Ready                bool                     `json:"ready"`
	DisabledReasons      []CheckIssue             `json:"disabled_reasons"`
	Warnings             []CheckIssue             `json:"warnings"`
}
type CatalogEvaluator struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Revision  string `json:"revision"`
	UsesModel bool   `json:"uses_model"`
}
type CatalogView struct {
	SchemaVersion     string             `json:"schema_version"`
	DeploymentPurpose string             `json:"deployment_purpose" enum:"normal,acceptance"`
	CheckedAt         time.Time          `json:"checked_at"`
	Datasets          []CatalogDataset   `json:"datasets"`
	Profiles          []CatalogProfile   `json:"profiles"`
	Evaluators        []CatalogEvaluator `json:"evaluators"`
	Instructions      []string           `json:"instructions"`
}

func (s *Service) CatalogV2(ctx context.Context) (CatalogView, error) {
	data, err := s.loadCatalog(ctx)
	if err != nil {
		return CatalogView{}, translate(err)
	}
	return s.catalogView(data, time.Now().UTC()), nil
}
func (s *Service) catalogView(data catalogState, now time.Time) CatalogView {
	view := CatalogView{SchemaVersion: domain.ProtocolV2, CheckedAt: now, Datasets: []CatalogDataset{}, Profiles: []CatalogProfile{}, Evaluators: []CatalogEvaluator{}, Instructions: []string{"请管理员通过受控目录文件登记题集、配置、评分版本及准备证据。", "凭据仅在 worker 配置；页面不展示凭据值、引用名称或服务器路径。", "已配置凭据不代表模型调用成功；预检不调用模型、不预留资源。", "真实模板完成验收后，由管理员追加 verified 记录；日常运行不能使用 prepared 模板。"}}
	view.DeploymentPurpose = "normal"
	if s.AcceptanceMode {
		view.DeploymentPurpose = "acceptance"
	}
	for _, d := range data.datasets {
		item := CatalogDataset{ID: d.ID, Name: d.Manifest.SuiteID, Revision: d.Manifest.Revision, ManifestSHA256: d.ManifestSHA256, CaseIDs: []string{}, Cases: []CatalogCase{}}
		item.Role, item.RegressionNumber, item.Harbor = d.Role, d.RegressionNumber, d.Manifest.Harbor
		for _, c := range d.Manifest.Tasks {
			item.CaseIDs = append(item.CaseIDs, c.ID)
			item.Cases = append(item.Cases, CatalogCase{c.ID, domain.RedactBadCaseText(c.Instruction), c.EnvironmentImage, c.VerifierRevision, c.BaselineSHA256})
		}
		view.Datasets = append(view.Datasets, item)
	}
	for _, p := range data.profiles {
		prep, r := data.preparations[p.ID], data.readiness[p.ID]
		errs, warnings := s.profileIssues(p, prep, r, now, false, false)
		if s.V2SubmissionsDisabled {
			errs = append(errs, issue("submissions_disabled", "profile_ids", p.ID))
		}
		item := CatalogProfile{ID: p.ID, Name: p.Name, Revision: p.Revision, ConfigSHA256: p.ConfigSHA256, SourceKind: p.SourceKind, AgentKind: p.Config.AgentKind, Model: p.Config.Model, ModelParameters: p.Config.ModelParameters, Versions: p.Config.Versions, Capabilities: p.Config.Capabilities, Budget: p.Config.Budget, PreparationState: "unregistered", Connectivity: "unknown", CredentialState: "unknown", ResourceState: "unknown", ReadinessState: "unavailable", BudgetEnforcement: domain.BudgetEnforcement{Time: "unsupported", Tokens: "unsupported", Cost: "unsupported"}, Ready: len(errs) == 0, DisabledReasons: errs, Warnings: warnings}
		if prep != nil {
			item.PreparationState = prep.State
			item.PreparationCheckedAt = &prep.CheckedAt
			item.Connectivity = prep.Evidence.Connectivity
			item.BudgetEnforcement = prep.Evidence.Budgets
		}
		if r != nil {
			item.CredentialState = r.CredentialState
			item.ResourceState = r.ResourceState
			item.ReadinessCheckedAt = &r.CheckedAt
			item.ReadinessState = "fresh"
			if r.PreparationSHA256 != preparationHash(prep) {
				item.ReadinessState = "unavailable"
			}
			if r.CheckedAt.After(now) || now.Sub(r.CheckedAt) > ReadinessTTL {
				item.ReadinessState = "stale"
			}
		}
		view.Profiles = append(view.Profiles, item)
	}
	for _, e := range data.evaluators {
		view.Evaluators = append(view.Evaluators, CatalogEvaluator{e.ID, e.Name, e.Revision, e.UsesModel})
	}
	return view
}
