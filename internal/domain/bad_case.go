package domain

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"time"
)

const BadCaseSchema = "acp.bad-case/1"
const BadCaseRedaction = "acp-bad-case-redaction-1"

func BadCaseStatus(v string) bool { return OneOf(v, "open", "triaged", "resolved") }
func BadCaseCategory(v string) bool {
	return OneOf(v, "environment_integration", "agent_behavior", "tool", "verifier", "observation_missing", "unknown")
}

type BadCase struct {
	ID                string
	SampleID          string
	Status            string
	CurrentRevisionID *string
	UpdatedAt         time.Time
}

// Revision IDs are the optimistic version tokens. Sources and prior revisions
// never change when annotations/status advance the head pointer.
type BadCaseRevision struct {
	ID              string          `json:"id"`
	BadCaseID       string          `json:"bad_case_id"`
	ParentID        *string         `json:"parent_revision_id"`
	AssessmentID    *string         `json:"assessment_id"`
	AttemptID       string          `json:"attempt_id"`
	TraceRevisionID *string         `json:"trace_revision_id"`
	NodeKey         *string         `json:"node_key"`
	ScoreID         *string         `json:"score_id"`
	Evidence        []EvidenceRef   `json:"evidence"`
	Annotation      json.RawMessage `json:"annotation"`
	CreatedAt       time.Time       `json:"created_at"`
}

type BadCaseAnnotation struct {
	SchemaVersion string `json:"schema_version"`
	Status        string `json:"status"`
	Category      string `json:"category"`
	Notes         string `json:"notes"`
}

// Same dependency-free bearer/assignment/DSN rules as acp_runner.redact, with
// additional protection for user-authored case notes and host path references.
var badCaseTextRules = []struct {
	Pattern     *regexp.Regexp
	Replacement string
}{
	{regexp.MustCompile(`(?i)\bbearer\s+[^\s"'<>]+`), "Bearer [REDACTED]"},
	{regexp.MustCompile(`(?i)((?:api[_-]?key|access[_-]?token|token|password|secret|credential[_ -]?ref(?:erence)?|authorization)["']?\s*[:=]\s*)["']?[^\s,;"'}]+["']?`), "${1}[REDACTED]"},
	{regexp.MustCompile(`(?i)(postgres(?:ql)?://[^:/\s]+:)[^@\s]+@`), "${1}[REDACTED]@"},
	{regexp.MustCompile(`(?i)\b(?:sk-|ghp_|github_pat_)[A-Za-z0-9_-]{8,}`), "[REDACTED]"},
	{regexp.MustCompile(`(?i)[a-z]:[\\/][^\s"'<>]*|\\\\[^\s"'<>]+`), "[HOST_PATH]"},
	{regexp.MustCompile(`(^|[^A-Za-z0-9._~%/-])/(?:[^\s"'<>]*)`), "${1}[HOST_PATH]"},
}

// PublicTextPatterns returns only the static expressions used to redact public prose.
func PublicTextPatterns() []string {
	patterns := make([]string, 0, len(badCaseTextRules))
	for _, rule := range badCaseTextRules {
		patterns = append(patterns, rule.Pattern.String())
	}
	return patterns
}

func RedactBadCaseText(value string, privateValues ...string) string {
	values := append([]string{}, privateValues...)
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, secret := range values {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[REDACTED]")
		}
	}
	for _, rule := range badCaseTextRules {
		value = rule.Pattern.ReplaceAllString(value, rule.Replacement)
	}
	return value
}
