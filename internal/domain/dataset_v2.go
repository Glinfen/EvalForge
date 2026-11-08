package domain

import "fmt"

type CaseV2 struct {
	ID               string `json:"id"`
	Instruction      string `json:"instruction"`
	BaselineSHA256   string `json:"baseline_sha256"`
	EnvironmentImage string `json:"environment_image"`
	VerifierRevision string `json:"verifier_revision"`
	TaskPath         string `json:"task_path"`
}
type ManifestV2 struct {
	SchemaVersion string   `json:"schema_version"`
	SuiteID       string   `json:"suite_id"`
	Revision      string   `json:"revision"`
	Tasks         []CaseV2 `json:"tasks"`
}
type DatasetV2 struct {
	ID             string     `json:"id"`
	ManifestSHA256 string     `json:"manifest_sha256"`
	SourceSHA256   string     `json:"source_sha256"`
	Manifest       ManifestV2 `json:"manifest"`
}

func (m ManifestV2) Validate() error {
	if m.SchemaVersion != ProtocolV2 || m.SuiteID == "" || m.Revision == "" || len(m.Tasks) == 0 {
		return fmt.Errorf("invalid v2 manifest")
	}
	seen := map[string]bool{}
	for _, c := range m.Tasks {
		if c.ID == "" || seen[c.ID] || c.Instruction == "" || !SHA256Pattern.MatchString(c.BaselineSHA256) || !ImagePattern.MatchString(c.EnvironmentImage) || c.VerifierRevision == "" || !safePath(c.TaskPath) {
			return fmt.Errorf("invalid v2 case")
		}
		seen[c.ID] = true
	}
	return nil
}
