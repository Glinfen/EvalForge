package domain

import (
	"encoding/json"
	"time"
)

type Experiment struct {
	ID                       string          `json:"id"`
	Name                     string          `json:"name"`
	Purpose                  string          `json:"purpose"`
	AcceptanceManifestSHA256 string          `json:"acceptance_manifest_sha256,omitempty"`
	DatasetVersionID         string          `json:"dataset_version_id"`
	ProfileIDs               []string        `json:"profile_ids"`
	EvaluationProtocol       json.RawMessage `json:"evaluation_protocol"`
	SourceKind               string          `json:"source_kind"`
	Plan                     json.RawMessage `json:"plan"`
	Sealed                   bool            `json:"sealed"`
	CreatedAt                time.Time       `json:"created_at"`
}

// Evaluator identities are frozen at submission, without private configuration.
type PlannedEvaluator struct {
	CaseID     string `json:"case_id"`
	ID         string `json:"evaluator_revision_id"`
	Revision   string `json:"revision"`
	CodeSHA256 string `json:"code_sha256"`
}
type ExperimentSample struct {
	ExperimentID string `json:"experiment_id"`
	SampleID     string `json:"sample_id"`
	CaseID       string `json:"case_id"`
	ProfileID    string `json:"profile_id"`
	RepeatIndex  int    `json:"repeat_index"`
}
type Assessment struct {
	ID             string          `json:"id"`
	ExperimentID   string          `json:"experiment_id"`
	RulesVersion   string          `json:"rules_version"`
	Cutoff         time.Time       `json:"cutoff"`
	Manifest       json.RawMessage `json:"manifest"`
	ManifestSHA256 string          `json:"manifest_sha256"`
	Partial        bool            `json:"partial"`
}
type BadCaseRevision struct {
	ID              string          `json:"id"`
	BadCaseID       string          `json:"bad_case_id"`
	AssessmentID    *string         `json:"assessment_id"`
	AttemptID       string          `json:"attempt_id"`
	TraceRevisionID *string         `json:"trace_revision_id"`
	ScoreID         *string         `json:"score_id"`
	Evidence        []EvidenceRef   `json:"evidence"`
	Annotation      json.RawMessage `json:"annotation"`
}
