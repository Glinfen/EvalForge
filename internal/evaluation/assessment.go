package evaluation

import (
	"encoding/json"
	"time"

	"agentcontrolplane/internal/domain"
)

const AggregateVersion = "acp-aggregate-1"
const RepeatAggregateVersion = "acp-aggregate-2"

type PublicConfiguration struct {
	AgentKind       string                 `json:"agent_kind"`
	Versions        domain.Versions        `json:"versions"`
	Model           string                 `json:"model"`
	ModelParameters domain.ModelParameters `json:"model_parameters"`
	Provider        string                 `json:"provider"`
	PermissionMode  string                 `json:"permission_mode"`
	Network         bool                   `json:"network"`
	Capabilities    domain.Capabilities    `json:"capabilities"`
	Budget          domain.BudgetV2        `json:"budget"`
}

// Protocol is fixed at experiment submission, before any outcomes are known.
type Protocol struct {
	CompletionPolicy    string   `json:"completion_policy,omitempty" enum:"artifact_verification,normal_completion_required"`
	CancellationPolicy  string   `json:"cancellation_policy,omitempty" enum:"exclude_user_cancelled"`
	Cohort              string   `json:"cohort,omitempty" enum:"autonomous,assisted"`
	ComparisonVariables []string `json:"comparison_variables" maxItems:"2" required:"false"`
}

func (p Protocol) Defaults() Protocol {
	if p.CompletionPolicy == "" {
		p.CompletionPolicy = "artifact_verification"
	}
	if p.CancellationPolicy == "" {
		p.CancellationPolicy = "exclude_user_cancelled"
	}
	if p.Cohort == "" {
		p.Cohort = "autonomous"
	}
	if p.ComparisonVariables == nil {
		p.ComparisonVariables = []string{}
	}
	return p
}

type Intervention struct {
	Kind     string               `json:"kind" enum:"manual_code_change,manual_approval,resume"`
	Reason   string               `json:"reason" minLength:"1" maxLength:"1000"`
	Evidence []domain.EvidenceRef `json:"evidence" minItems:"1" maxItems:"20"`
	Source   string               `json:"source" required:"false"`
}

// A metric selects one grade, including all of that grade's targets for the
// metric. Different metrics may use different grades, never different targets
// cherry-picked from different grades.
type MetricSelection struct {
	Metric          string         `json:"metric"`
	GradeID         string         `json:"grade_run_id"`
	DefaultGradeID  string         `json:"default_grade_run_id"`
	Ordinal         int            `json:"grade_ordinal"`
	Reason          string         `json:"replacement_reason"`
	State           domain.State   `json:"state"`
	Stopped         bool           `json:"resources_stopped"`
	EvaluatorID     string         `json:"evaluator_revision_id"`
	EvaluatorSHA256 string         `json:"evaluator_sha256"`
	InputSHA256     string         `json:"input_manifest_sha256"`
	ErrorCategory   string         `json:"error_category"`
	MissingReason   string         `json:"missing_reason"`
	Scores          []domain.Score `json:"scores"`
}

type AssessmentItem struct {
	BinaryPassNotApplicable bool                `json:"binary_pass_not_applicable,omitempty"`
	Performance             *AttemptPerformance `json:"performance,omitempty"`
	LedgerCost              *Cost               `json:"ledger_cost,omitempty"`
	SampleID                string              `json:"sample_id"`
	CaseID                  string              `json:"case_id"`
	CaseRevision            string              `json:"case_revision"`
	ProfileID               string              `json:"profile_id"`
	RepeatIndex             int                 `json:"repeat_index"`
	InputSHA256             string              `json:"input_sha256"`
	AttemptID               string              `json:"attempt_id"`
	DefaultAttemptID        string              `json:"default_attempt_id"`
	Ordinal                 int                 `json:"ordinal"`
	ReplacementReason       string              `json:"replacement_reason"`
	State                   domain.State        `json:"state"`
	Stopped                 bool                `json:"resources_stopped"`
	Cancelled               bool                `json:"cancelled"`
	NormalCompletion        bool                `json:"normal_completion"`
	ErrorCategory           string              `json:"error_category"`
	ErrorSource             string              `json:"error_source"`
	MissingReason           string              `json:"missing_reason"`
	Interventions           []Intervention      `json:"interventions"`
	Metrics                 []MetricSelection   `json:"metrics"`
	// Hashes and public configuration only; no credential reference/host paths.
	Conditions    map[string]string    `json:"conditions"`
	Configuration *PublicConfiguration `json:"configuration,omitempty"`
}

type Cost struct {
	KnownUSD     string `json:"known_cost_usd"`
	KnownUnits   int64  `json:"known_units"`
	UnknownUnits *int64 `json:"unknown_units"`
	Coverage     string `json:"coverage_state"`
	NTotal       int    `json:"n_total"`
	NComplete    int    `json:"n_complete"`
}

type Operation struct {
	Owner      domain.Owner `json:"owner"`
	SampleID   string       `json:"sample_id"`
	ProfileID  string       `json:"profile_id"`
	Kind       string       `json:"kind"`
	State      domain.State `json:"state"`
	InProgress bool         `json:"in_progress"`
	Cost       Cost         `json:"cost"`
}

type AssessmentManifest struct {
	HarborMetrics   map[string]HarborMetricSet `json:"harbor_metrics,omitempty"`
	RequestLedger   bool                       `json:"request_ledger,omitempty"`
	Dataset         *domain.DatasetSelection   `json:"dataset,omitempty"`
	Schema          string                     `json:"schema"`
	ExperimentID    string                     `json:"experiment_id"`
	RulesVersion    string                     `json:"rules_version"`
	Cutoff          time.Time                  `json:"cutoff"`
	Partial         bool                       `json:"partial"`
	SourceKind      string                     `json:"source_kind"`
	Protocol        Protocol                   `json:"protocol"`
	SelectionPolicy string                     `json:"selection_policy"`
	ProfileIDs      []string                   `json:"profile_ids"`
	RepeatCount     int                        `json:"repeat_count,omitempty"`
	RepeatPolicy    *domain.RepeatPolicy       `json:"repeat_policy,omitempty"`
	Items           []AssessmentItem           `json:"items"`
	Operations      []Operation                `json:"operations"`
}

type Rate struct {
	Value       *float64 `json:"value"`
	Numerator   int      `json:"numerator"`
	Denominator int      `json:"denominator"`
	Reason      string   `json:"reason"`
	Provisional bool     `json:"provisional"`
}
type Distribution struct {
	NValid  int      `json:"n_valid"`
	NTotal  int      `json:"n_total"`
	Unknown int      `json:"unknown"`
	Min     *float64 `json:"min"`
	Max     *float64 `json:"max"`
	P50     *float64 `json:"p50"`
	P95     *float64 `json:"p95"`
}
type MetricAggregate struct {
	Distribution Distribution            `json:"distribution"`
	ByOutcome    map[string]Distribution `json:"by_outcome"`
	Micro        Rate                    `json:"micro"`
	Statuses     map[string]int          `json:"statuses"`
}
type Summary struct {
	Performance         map[string]PerformanceMetric `json:"performance,omitempty"`
	N                   int                          `json:"n_planned"`
	P                   int                          `json:"n_passed"`
	F                   int                          `json:"n_failed"`
	V                   int                          `json:"n_valid"`
	Buckets             map[string]int               `json:"buckets"`
	ErrorSources        map[string]int               `json:"error_sources"`
	Planned             Rate                         `json:"planned_pass_rate"`
	ProvisionalPlanned  Rate                         `json:"provisional_planned_pass_rate"`
	Valid               Rate                         `json:"valid_pass_rate"`
	Coverage            Rate                         `json:"grading_coverage"`
	Metrics             map[string]MetricAggregate   `json:"metrics"`
	SelectedCost        Cost                         `json:"selected_attempt_known_cost_usd"`
	OperationCost       Cost                         `json:"experiment_operation_known_cost_usd"`
	OtherCosts          map[string]Cost              `json:"other_operation_costs"`
	OperationInProgress bool                         `json:"operation_in_progress"`
	Repeats             *RepeatSummary               `json:"repeats,omitempty"`
}

// Ranges only include measured durations or complete costs of independent
// attempts. Decimal strings preserve the precision of the underlying scores.
type RepeatRange struct {
	NValid int     `json:"n_valid"`
	Min    *string `json:"min"`
	Max    *string `json:"max"`
}

type CaseRepeats struct {
	CaseID         string      `json:"case_id"`
	CaseRevision   string      `json:"case_revision"`
	PlannedRepeats int         `json:"planned_repeats"`
	ValidRepeats   int         `json:"valid_repeats"`
	PassCount      int         `json:"pass_count"`
	FailCount      int         `json:"fail_count"`
	Classification string      `json:"classification" enum:"all_pass,all_fail,mixed,incomplete,not_applicable"`
	ValidPassRate  Rate        `json:"valid_pass_rate"`
	LatencyMS      RepeatRange `json:"end_to_end_ms"`
	CostUSD        RepeatRange `json:"complete_cost_usd"`
}

type RepeatSummary struct {
	Cases            []CaseRepeats  `json:"cases"`
	Classifications  map[string]int `json:"classifications"`
	RunPassRate      Rate           `json:"run_weighted_valid_pass_rate"`
	Coverage         Rate           `json:"grading_coverage"`
	CaseMeanPassRate *float64       `json:"case_weighted_valid_pass_rate"`
	ValidCases       int            `json:"cases_with_valid_repeats"`
}
type Pair struct {
	CaseID            string `json:"case_id"`
	CaseRevision      string `json:"case_revision"`
	RepeatIndex       int    `json:"repeat_index"`
	BaselineSampleID  string `json:"baseline_sample_id"`
	CandidateSampleID string `json:"candidate_sample_id"`
	Transition        string `json:"transition"`
	Reason            string `json:"reason"`
}
type PairedDelta struct {
	NValid   int            `json:"n_valid"`
	NTotal   int            `json:"n_total"`
	Coverage Rate           `json:"coverage"`
	Unpaired map[string]int `json:"unpaired_reasons"`
	// Decimal strings keep USD sums/differences exact. Means/relative changes
	// use a documented 12-place rounding only when division is non-terminating.
	BaselineMean   *string `json:"baseline_mean"`
	CandidateMean  *string `json:"candidate_mean"`
	MeanDelta      *string `json:"mean_delta"`
	RelativeChange *string `json:"relative_change"`
	Reason         string  `json:"reason"`
}
type Comparison struct {
	BaselineProfileID  string                 `json:"baseline_profile_id"`
	CandidateProfileID string                 `json:"candidate_profile_id"`
	Compatible         bool                   `json:"compatible"`
	Reasons            []string               `json:"incompatibility_reasons"`
	Variables          []string               `json:"declared_variables"`
	PairedValid        int                    `json:"paired_valid"`
	Transitions        map[string]int         `json:"transitions"`
	Pairs              []Pair                 `json:"pairs"`
	PlannedDeltaPP     *float64               `json:"planned_pass_rate_delta_pp"`
	ValidDeltaPP       *float64               `json:"valid_pass_rate_delta_pp"`
	Deltas             map[string]PairedDelta `json:"paired_deltas"`
}
type AssessmentReport struct {
	ID                  string             `json:"id"`
	Provisional         bool               `json:"provisional"`
	ManifestSHA256      string             `json:"manifest_sha256"`
	Manifest            AssessmentManifest `json:"manifest"`
	Summaries           map[string]Summary `json:"summaries"`
	Comparison          *Comparison        `json:"comparison"`
	Outcomes            map[string]Outcome `json:"outcomes"`
	OperationCosts      map[string]Cost    `json:"experiment_operation_costs"`
	OperationInProgress bool               `json:"operation_in_progress"`
}

type Outcome struct {
	Bucket string `json:"bucket"`
	Reason string `json:"reason"`
}

func (s MetricSelection) AttemptScore() *domain.Score {
	for _, v := range s.Scores {
		if v.TargetKind == "attempt" {
			c := v
			return &c
		}
	}
	return nil
}
func (i AssessmentItem) Metric(key string) MetricSelection {
	for _, s := range i.Metrics {
		if s.Metric == key {
			return s
		}
	}
	return MetricSelection{Metric: key, MissingReason: "grade_missing", Scores: []domain.Score{}}
}
func scalar(s MetricSelection) json.RawMessage {
	if v := s.AttemptScore(); v != nil && v.Status == "valid" {
		return v.Value
	}
	return nil
}
