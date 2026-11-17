package domain

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"time"
)

var DecimalPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

type EvidenceRef struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	SHA256  string `json:"sha256"`
	Pointer string `json:"pointer"`
}
type TargetRef struct {
	TraceRevisionID string `json:"trace_revision_id"`
	TrajectoryID    string `json:"trajectory_id"`
	StepID          string `json:"step_id"`
	CallID          string `json:"call_id"`
	EventID         string `json:"event_id"`
}
type Score struct {
	ID               string          `json:"score_id"`
	GradeRunID       string          `json:"grade_run_id"`
	MetricKey        string          `json:"metric_key"`
	MetricVersion    string          `json:"metric_version"`
	TargetKind       string          `json:"target_kind"`
	TargetKey        string          `json:"target_key"`
	TargetRef        *TargetRef      `json:"target_ref"`
	Status           string          `json:"status"`
	ReasonCode       string          `json:"reason_code"`
	ValueType        string          `json:"value_type"`
	Value            json.RawMessage `json:"value"`
	Unit             string          `json:"unit"`
	Source           string          `json:"source"`
	ProducerRevision string          `json:"producer_revision"`
	Evidence         []EvidenceRef   `json:"evidence"`
	Explanation      string          `json:"explanation"`
	CreatedAt        time.Time       `json:"created_at"`
}

func OneOf(value string, values ...string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func (s Score) Validate() error {
	if !ValidID(s.ID) || !ValidID(s.GradeRunID) || s.MetricKey == "" || s.MetricVersion == "" || s.TargetKey == "" || s.ProducerRevision == "" || s.CreatedAt.IsZero() {
		return fmt.Errorf("invalid score identity")
	}
	if !OneOf(s.TargetKind, "attempt", "step", "tool_call", "model_call", "guardrail_event") || !OneOf(s.Source, "verifier", "rule", "judge", "human") {
		return fmt.Errorf("invalid score target or source")
	}
	if s.TargetKind != "attempt" && (s.TargetRef == nil || !ValidID(s.TargetRef.TraceRevisionID) || s.TargetRef.TrajectoryID == "" || s.TargetRef.StepID == "") {
		return fmt.Errorf("trace target requires stable revision and node")
	}
	if s.TargetRef != nil && (s.TargetKind == "tool_call" || s.TargetKind == "model_call") && s.TargetRef.CallID == "" {
		return fmt.Errorf("missing call identity")
	}
	if s.TargetRef != nil && s.TargetKind == "guardrail_event" && s.TargetRef.EventID == "" {
		return fmt.Errorf("missing event identity")
	}
	if !OneOf(s.Status, "valid", "not_supported", "not_applicable", "missing", "error") || !OneOf(s.ValueType, "boolean", "number", "category", "text", "decimal") {
		return fmt.Errorf("invalid score type/status")
	}
	if len(s.Evidence) == 0 {
		return fmt.Errorf("score requires evidence")
	}
	if s.Unit == "USD" && s.ValueType != "decimal" {
		return fmt.Errorf("USD must be decimal")
	}
	if s.MetricKey == "task.pass" && (s.ValueType != "boolean" || s.TargetKind != "attempt") {
		return fmt.Errorf("task.pass is an attempt boolean")
	}
	for _, e := range s.Evidence {
		if !OneOf(e.Kind, "artifact", "event", "input_manifest", "error") || e.ID == "" || !SHA256Pattern.MatchString(e.SHA256) {
			return fmt.Errorf("invalid score evidence")
		}
	}
	var value any
	if err := json.Unmarshal(s.Value, &value); err != nil {
		return err
	}
	if s.Status != "valid" {
		if value != nil || s.ReasonCode == "" {
			return fmt.Errorf("non-valid score must have null value and reason")
		}
		return nil
	}
	if value == nil || s.ReasonCode != "" {
		return fmt.Errorf("valid score requires value without missing reason")
	}
	switch s.ValueType {
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("expected boolean")
		}
	case "number":
		v, ok := value.(float64)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("expected finite number")
		}
	case "category", "text":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("expected string")
		}
	case "decimal":
		v, ok := value.(string)
		if !ok || !DecimalPattern.MatchString(v) {
			return fmt.Errorf("expected decimal string")
		}
	}
	if s.Unit == "USD" && s.ValueType != "decimal" {
		return fmt.Errorf("USD must be decimal")
	}
	if s.MetricKey == "task.pass" && (s.ValueType != "boolean" || s.TargetKind != "attempt") {
		return fmt.Errorf("task.pass is an attempt boolean")
	}
	return nil
}

type EvaluatorRevision struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Revision     string          `json:"revision"`
	CodeSHA256   string          `json:"code_sha256"`
	Image        string          `json:"image"`
	Config       json.RawMessage `json:"config"`
	Requirements json.RawMessage `json:"requirements"`
	Metrics      json.RawMessage `json:"metrics"`
	TimeoutMS    int64           `json:"timeout_ms"`
	Network      bool            `json:"network"`
	UsesModel    bool            `json:"uses_model"`
}

const HarborRewards = "harbor_rewards_v1"

func (e EvaluatorRevision) NativeHarborVerifier() bool {
	var cfg struct {
		RewardMapping string `json:"reward_mapping"`
	}
	return e.Name == "harbor-native-verifier" && json.Unmarshal(e.Config, &cfg) == nil && cfg.RewardMapping == HarborRewards
}

type GradeRun struct {
	ID                  string          `json:"id"`
	AttemptID           string          `json:"attempt_id"`
	EvaluatorRevisionID string          `json:"evaluator_revision_id"`
	InputManifest       json.RawMessage `json:"input_manifest"`
	InputSHA256         string          `json:"input_sha256"`
	Trigger             string          `json:"trigger"`
	RetryOf             *string         `json:"retry_of"`
	ParentID            *string         `json:"parent_id"`
	State               State           `json:"state"`
	ErrorCategory       *string         `json:"error_category"`
	CancelRequestedAt   *time.Time      `json:"cancel_requested_at"`
	StartedAt           *time.Time      `json:"started_at"`
	FinishedAt          *time.Time      `json:"finished_at"`
	CreatedAt           time.Time       `json:"created_at"`
}
