package domain

import (
	"errors"
	"regexp"
	"time"
)

// Registration files are administrator input, never API response DTOs.
type CatalogRegistration struct {
	SchemaVersion string                `json:"schema_version"`
	Datasets      []DatasetRegistration `json:"datasets"`
	Profiles      []ProfileRegistration `json:"profiles"`
	Evaluators    []EvaluatorRevision   `json:"evaluators"`
}
type DatasetRegistration struct {
	Manifest     ManifestV2 `json:"manifest"`
	SourceSHA256 string     `json:"source_sha256"`
	Role         string     `json:"dataset_role,omitempty" contract:"optional"`
}
type ProfileRegistration struct {
	Name        string          `json:"name"`
	Revision    string          `json:"revision"`
	Config      ProfileConfigV2 `json:"config"`
	SourceKind  string          `json:"source_kind"`
	Enabled     bool            `json:"enabled"`
	Preparation Preparation     `json:"preparation"`
}
type BudgetEnforcement struct {
	Time   string `json:"time"`
	Tokens string `json:"tokens"`
	Cost   string `json:"cost"`
}
type PreparationEvidence struct {
	DatasetManifestSHA256s   []string          `json:"dataset_manifest_sha256s"`
	Versions                 Versions          `json:"versions"`
	Source                   string            `json:"source"`
	ProofSHA256              string            `json:"proof_sha256"`
	AcceptanceManifestSHA256 string            `json:"acceptance_manifest_sha256"`
	Connectivity             string            `json:"connectivity"`
	Unattended               bool              `json:"unattended"`
	Budgets                  BudgetEnforcement `json:"budgets"`
}
type Preparation struct {
	State     string              `json:"state"`
	CheckedAt time.Time           `json:"checked_at"`
	Evidence  PreparationEvidence `json:"evidence"`
}
type Readiness struct {
	PreparationSHA256 string
	DeploymentID      string
	ProfileID         string
	ConfigSHA256      string
	ExecutorImage     string
	AdapterVersion    string
	CredentialState   string
	ResourceState     string
	ReasonCodes       []string
	CheckedAt         time.Time
}
type AcceptanceProfile struct {
	ID           string `json:"id"`
	ConfigSHA256 string `json:"config_sha256"`
}
type AcceptancePlan struct {
	SchemaVersion    string              `json:"schema_version"`
	DeploymentID     string              `json:"deployment_id"`
	DatasetVersionID string              `json:"dataset_version_id"`
	ManifestSHA256   string              `json:"manifest_sha256"`
	Profiles         []AcceptanceProfile `json:"profiles"`
	CaseIDs          []string            `json:"case_ids"`
	RepeatCount      *int                `json:"repeat_count,omitempty" contract:"optional"`
}

func (p AcceptancePlan) PlannedRepeats() int {
	if p.RepeatCount == nil {
		return 1
	}
	return *p.RepeatCount
}

var CatalogName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,127}$`)
var catalogModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*(/[a-zA-Z0-9][a-zA-Z0-9_.-]*)?$`)

func (p Preparation) Validate(profile ProfileV2, now time.Time) error {
	e := p.Evidence
	if len(e.DatasetManifestSHA256s) == 0 && e.Source != "scripted_endpoint" || len(e.DatasetManifestSHA256s) > 50 {
		return errors.New("preparation must bind reviewed datasets")
	}
	if e.Source == "live_smoke" && profile.Config.CandidateCLI == nil {
		return errors.New("live smoke requires a verified CLI candidate")
	}
	seen := map[string]bool{}
	for _, hash := range e.DatasetManifestSHA256s {
		if !SHA256Pattern.MatchString(hash) || seen[hash] {
			return errors.New("invalid preparation dataset")
		}
		seen[hash] = true
	}
	if !OneOf(p.State, "prepared", "verified", "disabled") || p.CheckedAt.IsZero() || p.CheckedAt.Nanosecond()%1000 != 0 || p.CheckedAt.After(now) || e.Versions != profile.Config.Versions || !SHA256Pattern.MatchString(e.ProofSHA256) || !OneOf(e.Source, "administrator", "fake_contract", "real_acceptance", "scripted_endpoint", "live_smoke") || !OneOf(e.Connectivity, "reachable", "unreachable", "unknown", "not_applicable") {
		return errors.New("invalid preparation evidence")
	}
	for _, v := range []string{e.Budgets.Time, e.Budgets.Tokens, e.Budgets.Cost} {
		if !OneOf(v, "enforced", "estimated", "unsupported") {
			return errors.New("invalid budget enforcement")
		}
	}
	if p.State == "verified" {
		if !e.Unattended || e.Budgets.Time != "enforced" {
			return errors.New("verification requires unattended and hard deadline proof")
		}
		if profile.SourceKind == "fake" {
			if e.Source != "fake_contract" || e.AcceptanceManifestSHA256 != "" {
				return errors.New("fake verification requires fake contract evidence")
			}
		} else if !OneOf(e.Source, "real_acceptance", "scripted_endpoint", "live_smoke") || e.Source == "real_acceptance" && !SHA256Pattern.MatchString(e.AcceptanceManifestSHA256) || e.Connectivity != "reachable" {
			return errors.New("real verification requires completed acceptance evidence")
		}
	}
	if e.AcceptanceManifestSHA256 != "" && !SHA256Pattern.MatchString(e.AcceptanceManifestSHA256) {
		return errors.New("invalid acceptance evidence hash")
	}
	return nil
}
func (c CatalogRegistration) Validate(now time.Time) error {
	// The catalog file already has a 1 MiB bound. A dataset may register more
	// verifier revisions than a single experiment can select.
	if c.SchemaVersion != ProtocolV2 || len(c.Datasets)+len(c.Profiles)+len(c.Evaluators) == 0 || len(c.Datasets) > 50 || len(c.Profiles) > 50 {
		return errors.New("invalid catalog registration")
	}
	for _, d := range c.Datasets {
		if d.Manifest.Validate() != nil || !CatalogName.MatchString(d.Manifest.SuiteID) || !CatalogName.MatchString(d.Manifest.Revision) || !SHA256Pattern.MatchString(d.SourceSHA256) || !OneOf(d.Role, "", "registered", "independent_evaluation", "development_source") {
			return errors.New("invalid catalog dataset")
		}
		for _, item := range d.Manifest.Tasks {
			if !CatalogName.MatchString(item.ID) {
				return errors.New("invalid case identifier")
			}
		}
	}
	for _, p := range c.Profiles {
		if len(p.Config.Budget.MaxCostUSD) > 40 {
			return errors.New("invalid budget amount")
		}
		if !CatalogName.MatchString(p.Name) || !CatalogName.MatchString(p.Revision) || p.Config.Validate(p.SourceKind) != nil {
			return errors.New("invalid catalog profile")
		}
		for _, version := range []string{p.Config.Versions.Harbor, p.Config.Versions.Agent, p.Config.Versions.Adapter} {
			if !CatalogName.MatchString(version) {
				return errors.New("invalid catalog version")
			}
		}
		if p.SourceKind == "real" && (!CatalogName.MatchString(p.Config.Provider) || !catalogModel.MatchString(p.Config.Model)) {
			return errors.New("invalid model identity")
		}
		if err := p.Preparation.Validate(ProfileV2{Config: p.Config, SourceKind: p.SourceKind}, now); err != nil {
			return err
		}
	}
	for _, e := range c.Evaluators {
		if !ValidID(e.ID) || !CatalogName.MatchString(e.Name) || !CatalogName.MatchString(e.Revision) || !SHA256Pattern.MatchString(e.CodeSHA256) || !ImagePattern.MatchString(e.Image) || e.TimeoutMS <= 0 || len(e.Config) == 0 || len(e.Requirements) == 0 || len(e.Metrics) == 0 {
			return errors.New("invalid catalog evaluator")
		}
	}
	return nil
}
