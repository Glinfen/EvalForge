package domain

import (
	"fmt"
	"regexp"
	"strings"
)

type CaseV2 struct {
	ID               string `json:"id"`
	Instruction      string `json:"instruction"`
	BaselineSHA256   string `json:"baseline_sha256"`
	EnvironmentImage string `json:"environment_image"`
	VerifierRevision string `json:"verifier_revision"`
	TaskPath         string `json:"task_path"`
}
type ManifestV2 struct {
	SchemaVersion string           `json:"schema_version"`
	SuiteID       string           `json:"suite_id"`
	Revision      string           `json:"revision"`
	Tasks         []CaseV2         `json:"tasks"`
	Harbor        *HarborInventory `json:"harbor,omitempty" contract:"optional"`
}

// Members contains every discovered case. Only prepared members have executable Tasks.
type HarborInventory struct {
	Source   string         `json:"source"`
	Revision string         `json:"revision,omitempty" contract:"optional"`
	Members  []HarborMember `json:"members"`
}

type HarborMember struct {
	ID             string `json:"id"`
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty" contract:"optional"`
	Split          string `json:"split,omitempty" contract:"optional"`
	SourceSHA256   string `json:"source_sha256,omitempty" contract:"optional"`
	UpstreamRef    string `json:"upstream_ref,omitempty" contract:"optional"`
	VerifierMode   string `json:"verifier_mode,omitempty" contract:"optional"`
	RequiredWallMS int64  `json:"required_wall_ms,omitempty" contract:"optional"`
	Replay         bool   `json:"replay"`
}

var harborReference = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./@:+-]{0,255}$`)

func (h HarborInventory) validate(tasks map[string]bool) error {
	if !harborReference.MatchString(h.Source) || h.Revision != "" && !harborReference.MatchString(h.Revision) || len(h.Members) == 0 {
		return fmt.Errorf("invalid Harbor source")
	}
	seen := map[string]bool{}
	prepared := 0
	for _, m := range h.Members {
		folded := strings.ToLower(m.ID)
		if !CatalogName.MatchString(m.ID) || seen[folded] || m.RequiredWallMS < 0 || !OneOf(m.Split, "", "development", "holdout") ||
			m.SourceSHA256 != "" && !SHA256Pattern.MatchString(m.SourceSHA256) ||
			m.UpstreamRef != "" && !harborReference.MatchString(m.UpstreamRef) ||
			!OneOf(m.VerifierMode, "", "separate", "shared") || m.Replay && m.VerifierMode != "separate" {
			return fmt.Errorf("invalid Harbor member %q", m.ID)
		}
		seen[folded] = true
		switch m.State {
		case "prepared":
			if !tasks[m.ID] || m.Reason != "" || m.SourceSHA256 == "" || m.VerifierMode == "" {
				return fmt.Errorf("missing Harbor executable binding")
			}
			prepared++
		case "blocked":
			if tasks[m.ID] || !OneOf(m.Reason, "source_unavailable", "invalid_task", "source_changed", "multi_step", "unsupported_environment", "unsupported_policy", "image_required", "image_source_mismatch", "invalid_image_binding", "workspace_mismatch", "unsupported_artifact", "image_build_failed","hardware_unavailable","mcp_unavailable","multi_service","verifier_image_required") {
				return fmt.Errorf("invalid Harbor compatibility reason")
			}
		default:
			return fmt.Errorf("invalid Harbor member state")
		}
	}
	if prepared != len(tasks) {
		return fmt.Errorf("missing Harbor inventory member")
	}
	return nil
}

type DatasetV2 struct {
	ID               string                      `json:"id"`
	ManifestSHA256   string                      `json:"manifest_sha256"`
	SourceSHA256     string                      `json:"source_sha256"`
	Manifest         ManifestV2                  `json:"manifest"`
	Role             string                      `json:"dataset_role"`
	RegressionNumber int                         `json:"regression_number,omitempty"`
	ParentID         string                      `json:"parent_dataset_version_id,omitempty"`
	Members          map[string]RegressionMember `json:"members,omitempty"`
}

const RegressionRole = "development_regression"

// Public dataset identity and only the reviewed members selected for a run.
type DatasetSelection struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	Revision       string             `json:"revision"`
	Role           string             `json:"dataset_role"`
	ManifestSHA256 string             `json:"manifest_sha256"`
	ParentID       string             `json:"parent_dataset_version_id,omitempty"`
	Members        []RegressionMember `json:"members,omitempty"`
}

type RegressionMember struct {
	CaseID               string `json:"case_id"`
	BadCaseID            string `json:"bad_case_id"`
	BadCaseRevisionID    string `json:"bad_case_revision_id"`
	OriginalExperimentID string `json:"original_experiment_id"`
	OriginalAttemptID    string `json:"original_attempt_id"`
	TaskDatasetVersionID string `json:"task_dataset_version_id"`
	TaskManifestSHA256   string `json:"task_manifest_sha256"`
	SourceSHA256         string `json:"source_sha256"`
	Selection            string `json:"selection"`
	ExpectedBehavior     string `json:"expected_behavior"`
}

func (m ManifestV2) Validate() error {
	if m.SchemaVersion != ProtocolV2 || m.SuiteID == "" || m.Revision == "" || len(m.Tasks) == 0 && m.Harbor == nil {
		return fmt.Errorf("invalid v2 manifest")
	}
	seen := map[string]bool{}
	for _, c := range m.Tasks {
		if c.ID == "" || seen[c.ID] || c.Instruction == "" || !SHA256Pattern.MatchString(c.BaselineSHA256) || !ImagePattern.MatchString(c.EnvironmentImage) || c.VerifierRevision == "" || !safePath(c.TaskPath) {
			return fmt.Errorf("invalid v2 case")
		}
		seen[c.ID] = true
	}
	if m.Harbor != nil {
		return m.Harbor.validate(seen)
	}
	return nil
}
