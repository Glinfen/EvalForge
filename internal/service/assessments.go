package service

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type MetricOverride struct {
	Metric  string `json:"metric" minLength:"1" maxLength:"100"`
	GradeID string `json:"grade_run_id" format:"uuid"`
	Reason  string `json:"reason" minLength:"1" maxLength:"1000"`
}
type AssessmentSelection struct {
	SampleID      string                    `json:"sample_id" format:"uuid"`
	AttemptID     string                    `json:"attempt_id,omitempty" format:"uuid"`
	Reason        string                    `json:"reason,omitempty" maxLength:"1000"`
	Metrics       []MetricOverride          `json:"metrics,omitempty" maxItems:"20"`
	Interventions []evaluation.Intervention `json:"interventions,omitempty" maxItems:"20"`
}
type AssessmentInput struct {
	ExperimentID      string                `json:"experiment_id" format:"uuid"`
	BaselineProfileID string                `json:"baseline_profile_id,omitempty" format:"uuid"`
	Partial           bool                  `json:"partial"`
	Selections        []AssessmentSelection `json:"selections,omitempty" maxItems:"100"`
}
type AssessmentCreated struct {
	ID             string `json:"id"`
	URL            string `json:"url"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Partial        bool   `json:"partial"`
}
type AssessmentCreatedResponse = AcceptedResponse[AssessmentCreated]

func assessmentReason(v string) bool {
	return strings.TrimSpace(v) != "" && utf8.RuneCountInString(v) <= 1000 && strings.IndexFunc(v, unicode.IsControl) < 0
}
func normalizeAssessment(in AssessmentInput) (AssessmentInput, error) {
	var err error
	in.ExperimentID, err = normalizeID(in.ExperimentID)
	if err != nil {
		return in, err
	}
	if in.BaselineProfileID != "" && !domain.ValidID(in.BaselineProfileID) {
		return in, problem(422, "invalid_input", "invalid baseline profile")
	}
	if len(in.Selections) > domain.MaxExperimentSamples {
		return in, problem(422, "selection_limit", "at most 100 planned samples")
	}
	// Copy before sorting so callers' retry payloads are never mutated.
	in.Selections = append([]AssessmentSelection{}, in.Selections...)
	for j := range in.Selections {
		s := &in.Selections[j]
		if !domain.ValidID(s.SampleID) || s.AttemptID != "" && !domain.ValidID(s.AttemptID) || len(s.Metrics) > 20 || len(s.Interventions) > 20 {
			return in, problem(422, "invalid_input", "invalid assessment selection")
		}
		if s.AttemptID != "" && !assessmentReason(s.Reason) {
			return in, problem(422, "replacement_reason_required", "explicit attempt selection requires a reason")
		}
		s.Metrics = append([]MetricOverride{}, s.Metrics...)
		sort.Slice(s.Metrics, func(a, b int) bool { return s.Metrics[a].Metric < s.Metrics[b].Metric })
		for k, m := range s.Metrics {
			if !domain.ValidID(m.GradeID) || !assessmentReason(m.Reason) || k > 0 && m.Metric == s.Metrics[k-1].Metric || !assessmentMetric(m.Metric) {
				return in, problem(422, "invalid_input", "invalid metric replacement or missing reason")
			}
		}
		s.Interventions = append([]evaluation.Intervention{}, s.Interventions...)
		for k := range s.Interventions {
			v := &s.Interventions[k]
			if !domain.OneOf(v.Kind, "manual_code_change", "manual_approval", "resume") || !assessmentReason(v.Reason) || len(v.Evidence) < 1 || len(v.Evidence) > 20 {
				return in, problem(422, "invalid_input", "intervention requires a reason and bound evidence")
			}
			v.Source = "human_declaration"
		}
	}
	sort.Slice(in.Selections, func(a, b int) bool { return in.Selections[a].SampleID < in.Selections[b].SampleID })
	for j := 1; j < len(in.Selections); j++ {
		if in.Selections[j].SampleID == in.Selections[j-1].SampleID {
			return in, problem(422, "invalid_input", "duplicate sample selection")
		}
	}
	return in, nil
}
func assessmentMetric(key string) bool {
	if key == "task.pass" {
		return true
	}
	for _, k := range evaluation.RuleMetrics {
		if k == key {
			return true
		}
	}
	return false
}

func (s *Service) CreateAssessment(ctx context.Context, key string, in AssessmentInput) (AssessmentCreatedResponse, error) {
	in, err := normalizeAssessment(in)
	if err != nil {
		return AssessmentCreatedResponse{}, err
	}
	return idempotent(s, ctx, "POST /api/v2/assessments", key, in, func(tx pgx.Tx) (AssessmentCreated, error) {
		st := store.New(tx)
		m, err := s.assessmentManifest(ctx, st, in)
		if err != nil {
			return AssessmentCreated{}, err
		}
		if !in.Partial {
			for _, i := range m.Items {
				if bucket, _ := evaluation.Bucket(i, m.Protocol); bucket == "pending" {
					return AssessmentCreated{}, problem(409, "assessment_pending", "selected execution or grading work is not terminal and stopped; save partial or wait")
				}
			}
		}
		r, err := evaluation.BuildReport(uuid.NewString(), false, m)
		if err != nil {
			return AssessmentCreated{}, err
		}
		if err = st.InsertAssessment(ctx, r); err != nil {
			return AssessmentCreated{}, err
		}
		return AssessmentCreated{ID: r.ID, URL: "/api/v2/assessments/" + r.ID, ManifestSHA256: r.ManifestSHA256, Partial: m.Partial}, nil
	}, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
}
func (s *Service) Assessment(ctx context.Context, id string) (evaluation.AssessmentReport, error) {
	id, err := normalizeID(id)
	if err != nil {
		return evaluation.AssessmentReport{}, err
	}
	r, err := store.New(s.Pool).Assessment(ctx, id)
	return r, translate(err)
}
func (s *Service) ProvisionalAssessment(ctx context.Context, id string) (evaluation.AssessmentReport, error) {
	id, err := normalizeID(id)
	if err != nil {
		return evaluation.AssessmentReport{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return evaluation.AssessmentReport{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	m, err := s.assessmentManifest(ctx, store.New(tx), AssessmentInput{ExperimentID: id, Partial: true})
	if err != nil {
		return evaluation.AssessmentReport{}, translate(err)
	}
	return evaluation.BuildReport("", true, m)
}

func (s *Service) assessmentManifest(ctx context.Context, st *store.Store, in AssessmentInput) (evaluation.AssessmentManifest, error) {
	m := evaluation.AssessmentManifest{Schema: "acp.assessment/1", ExperimentID: in.ExperimentID, RulesVersion: evaluation.AggregateVersion, Partial: in.Partial, SelectionPolicy: "first_attempt/first_grade_per_metric", Items: []evaluation.AssessmentItem{}, Operations: []evaluation.Operation{}}
	var err error
	m.Cutoff, err = st.AssessmentCutoff(ctx)
	if err != nil {
		return m, err
	}
	experiment, err := st.Experiment(ctx, in.ExperimentID)
	if err != nil {
		return m, err
	}
	if !experiment.Sealed {
		return m, problem(409, "experiment_unsealed", "experiment plan is not sealed")
	}
	var plan EvaluationPlan
	if err = json.Unmarshal(experiment.EvaluationProtocol, &plan); err != nil {
		return m, err
	}
	passNotApplicable := map[string]bool{}
	for _, planned := range plan.Evaluators {
		evaluator, err := st.Evaluator(ctx, planned.ID)
		if err != nil {
			return m, err
		}
		passNotApplicable[planned.CaseID] = evaluation.HarborPassNotApplicable(evaluator)
	}
	m.Protocol = plan.Protocol.Defaults()
	var experimentPlan ExperimentPlan
	if err = json.Unmarshal(experiment.Plan, &experimentPlan); err != nil {
		return m, err
	}
	if experimentPlan.RepeatCount > 1 {
		m.RulesVersion = evaluation.RepeatAggregateVersion
		m.RepeatCount, m.RepeatPolicy = experimentPlan.RepeatCount, experimentPlan.RepeatPolicy
	}
	m.Dataset = experimentPlan.Dataset
	m.RulesVersion = evaluation.PerformanceVersion
	m.ProfileIDs = experiment.ProfileIDs
	if in.BaselineProfileID != "" {
		if len(m.ProfileIDs) != 2 || m.ProfileIDs[0] != in.BaselineProfileID && m.ProfileIDs[1] != in.BaselineProfileID {
			return m, problem(422, "selection_mismatch", "baseline must be one of two planned profiles")
		}
		if m.ProfileIDs[1] == in.BaselineProfileID {
			m.ProfileIDs = []string{m.ProfileIDs[1], m.ProfileIDs[0]}
		}
	}
	m.SourceKind = experiment.SourceKind
	samples, err := st.AssessmentSamples(ctx, experiment.ID)
	if err != nil {
		return m, assessmentError(err)
	}
	overrides := map[string]AssessmentSelection{}
	for _, v := range in.Selections {
		overrides[v.SampleID] = v
	}
	workCount := 0
	for _, sample := range samples {
		selection := overrides[sample.Task.ID]
		delete(overrides, sample.Task.ID)
		parsed, err := domain.ParseSnapshot(sample.Task.InputSnapshot)
		if err != nil {
			return m, err
		}
		snap, ok := parsed.(domain.SnapshotV2)
		if !ok {
			return m, problem(422, "invalid_input", "v2 sample required")
		}
		caseRaw, _ := domain.CanonicalJSON(snap.Case)
		i := evaluation.AssessmentItem{SampleID: sample.Task.ID, CaseID: sample.Task.CaseID, CaseRevision: domain.SHA256(caseRaw), ProfileID: sample.Task.ProfileID, RepeatIndex: sample.RepeatIndex, InputSHA256: sample.Task.InputSHA256, Interventions: selection.Interventions, Metrics: []evaluation.MetricSelection{}, Conditions: assessmentConditions(snap, m.Protocol)}
		i.BinaryPassNotApplicable = passNotApplicable[i.CaseID]
		c := snap.Config
		i.Configuration = &evaluation.PublicConfiguration{AgentKind: c.AgentKind, Versions: c.Versions, Model: c.Model, ModelParameters: c.ModelParameters, Provider: c.Provider, PermissionMode: c.PermissionMode, Network: c.Network, Capabilities: c.Capabilities, Budget: c.Budget}
		if i.Interventions == nil {
			i.Interventions = []evaluation.Intervention{}
		}
		attempts, err := st.AssessmentAttempts(ctx, sample.Task.ID)
		if err != nil {
			return m, assessmentError(err)
		}
		selected := -1
		if len(attempts) > 0 {
			i.DefaultAttemptID = attempts[0].Attempt.ID
			selected = 0
		}
		if selection.AttemptID != "" {
			selected = -1
			for j, a := range attempts {
				if a.Attempt.ID == selection.AttemptID {
					selected = j
				}
			}
			if selected < 0 {
				return m, problem(422, "selection_mismatch", "selected attempt does not belong to planned sample")
			}
			i.ReplacementReason = selection.Reason
		}
		if selected >= 0 {
			a := attempts[selected]
			i.AttemptID = a.Attempt.ID
			i.Ordinal = a.Attempt.Ordinal
			i.State = a.Attempt.State
			i.Stopped = a.Stopped
			i.Cancelled = a.Attempt.CancelRequestedAt != nil
			if a.Attempt.ErrorCategory != nil {
				i.ErrorCategory = *a.Attempt.ErrorCategory
				i.ErrorSource = evaluation.ErrorSource(i.ErrorCategory)
			}
			var result runner.ResultV2
			if json.Unmarshal(a.Attempt.Result, &result) == nil && result.AgentExecution != nil {
				i.NormalCompletion = result.AgentExecution.State == domain.Succeeded
			}
			i.Metrics, err = selectAssessmentMetrics(a.Grades, selection.Metrics)
			if err != nil {
				return m, err
			}
			i.Performance, err = s.attemptPerformance(ctx, st, i, m.Cutoff)
			if err != nil {
				return m, err
			}
			knownInterventions, err := st.AssessmentInterventions(ctx, i.AttemptID)
			if err != nil {
				return m, assessmentError(err)
			}
			facts := map[string]evaluation.Intervention{}
			for _, v := range append(knownInterventions, i.Interventions...) {
				raw, _ := domain.CanonicalJSON(v)
				facts[domain.SHA256(raw)] = v
			}
			factKeys := []string{}
			for key := range facts {
				factKeys = append(factKeys, key)
			}
			sort.Strings(factKeys)
			i.Interventions = []evaluation.Intervention{}
			for _, key := range factKeys {
				i.Interventions = append(i.Interventions, facts[key])
			}
			for _, v := range i.Interventions {
				if err = st.AssessmentEvidence(ctx, i.AttemptID, v.Evidence); err != nil {
					return m, problem(422, "evidence_mismatch", "intervention evidence must belong to selected attempt")
				}
			}
			for _, metric := range i.Metrics {
				for _, score := range metric.Scores {
					if score.Source == "human" {
						i.Interventions = append(i.Interventions, evaluation.Intervention{Kind: "manual_approval", Reason: "human score", Evidence: score.Evidence, Source: "score"})
						break
					}
				}
			}
			bucket, reason := evaluation.Bucket(i, m.Protocol)
			if bucket == "pending" || bucket == "unscored" {
				i.MissingReason = reason
			}
		} else {
			if len(selection.Metrics) > 0 || len(selection.Interventions) > 0 {
				return m, problem(422, "selection_mismatch", "selection requires an attempt")
			}
			i.MissingReason = "attempt_missing"
		}
		m.Items = append(m.Items, i)
		for _, a := range attempts {
			workCount += 1 + len(a.Grades)
			if workCount > 10000 {
				return m, problem(422, "assessment_limit", "assessment exceeds 10000 operations")
			}
			metrics, err := selectAssessmentMetrics(a.Grades, nil)
			if err != nil {
				return m, err
			}
			if a.Attempt.ID == i.AttemptID {
				metrics = i.Metrics
			}
			owner := domain.Owner{Kind: "attempt", ID: a.Attempt.ID}
			cost := evaluation.ItemCost(evaluation.AssessmentItem{Metrics: metrics})
			ledgerCosts := false
			if snap.SourceKind == "real" {
				usage, err := st.UsageSummary(ctx, owner, m.Cutoff)
				if err != nil {
					return m, err
				}
				if usage.Metered || usage.History != nil {
					ledgerCosts = true
					m.RequestLedger = true
					cost = usage.Cost
					if a.Attempt.ID == i.AttemptID {
						m.Items[len(m.Items)-1].LedgerCost = &cost
					}
				}
			}
			m.Operations = append(m.Operations, evaluation.Operation{Owner: owner, SampleID: i.SampleID, ProfileID: i.ProfileID, Kind: "agent", State: a.Attempt.State, InProgress: !a.Attempt.State.Terminal() || !a.Stopped, Cost: cost})
			for _, g := range a.Grades {
				kind := "deterministic_verification"
				gradeCost := evaluation.UnknownCost()
				if g.Evaluator.UsesModel {
					kind = "model_judge"
					if snap.SourceKind == "real" {
						gs, err := st.UsageSummary(ctx, domain.Owner{Kind: "grade", ID: g.Grade.ID}, m.Cutoff)
						if err != nil {
							return m, err
						}
						gradeCost = gs.Cost
					}
				} else if ledgerCosts {
					// A deterministic verifier has zero model charges; host compute is outside this ledger.
					zero := int64(0)
					gradeCost = evaluation.Cost{KnownUSD: "0", Coverage: "complete", NTotal: 1, NComplete: 1, UnknownUnits: &zero}
				}
				m.Operations = append(m.Operations, evaluation.Operation{Owner: domain.Owner{Kind: "grade", ID: g.Grade.ID}, SampleID: i.SampleID, ProfileID: i.ProfileID, Kind: kind, State: g.Grade.State, InProgress: !g.Grade.State.Terminal() || !g.Stopped, Cost: gradeCost})
			}
		}
	}
	if len(overrides) > 0 {
		return m, problem(422, "selection_mismatch", "selected sample is not an experiment member")
	}
	err = s.nativeAggregates(ctx, st, &m, experiment.DatasetVersionID)
	return m, err
}

func assessmentError(err error) error {
	if errors.Is(err, store.ErrAssessmentLimit) {
		return problem(422, "assessment_limit", "assessment evidence exceeds supported bounds")
	}
	return err
}
func assessmentConditions(s domain.SnapshotV2, p evaluation.Protocol) map[string]string {
	hash := func(v any) string { b, _ := domain.CanonicalJSON(v); return domain.SHA256(b) }
	agent := []any{s.Config.AgentKind, s.Config.Versions.Agent, s.Config.Versions.Adapter, s.Config.Capabilities}
	if candidate := s.Config.CandidateCLI; candidate != nil {
		agent = append(agent, candidate.SourceSHA, candidate.SHA)
	}
	return map[string]string{
		"dataset": s.ManifestSHA256 + ":" + s.SourceSHA256, "source_kind": s.SourceKind,
		"budget": hash(s.Config.Budget), "permissions": hash([]any{s.Config.PermissionMode, s.Config.Network}),
		"environment": hash([]any{s.Config.ExecutorImage, s.Config.Versions.Harbor}), "agent": hash(agent),
		"model": hash([]any{s.Config.Provider, s.Config.Model, s.Config.ModelParameters}), "protocol": hash(p),
	}
}
func selectAssessmentMetrics(grades []store.AssessmentGrade, overrides []MetricOverride) ([]evaluation.MetricSelection, error) {
	keys := append([]string{"task.pass"}, evaluation.RuleMetrics...)
	sort.Strings(keys)
	result := []evaluation.MetricSelection{}
	for _, key := range keys {
		m := evaluation.MetricSelection{Metric: key, MissingReason: "grade_missing", Scores: []domain.Score{}}
		var chosen *store.AssessmentGrade
		for j := range grades {
			g := &grades[j]
			if key == "task.pass" && g.Grade.Trigger == "initial" || key != "task.pass" && g.Grade.Trigger == "rule" {
				chosen = g
				break
			}
		}
		if chosen != nil {
			m.DefaultGradeID = chosen.Grade.ID
		}
		for _, o := range overrides {
			if o.Metric == key {
				chosen = nil
				m.Reason = o.Reason
				for j := range grades {
					if grades[j].Grade.ID == o.GradeID {
						chosen = &grades[j]
						break
					}
				}
				if chosen == nil {
					return nil, problem(422, "selection_mismatch", "grade must belong to selected attempt")
				}
			}
		}
		if chosen != nil {
			// Compare the actual per-metric selection order, including an explicit
			// choice of the first grade, rather than just presence of a reason.
			for _, candidate := range grades {
				var registered []string
				_ = json.Unmarshal(candidate.Evaluator.Metrics, &registered)
				for _, k := range registered {
					if k == key {
						m.Ordinal++
						break
					}
				}
				if candidate.Grade.ID == chosen.Grade.ID {
					break
				}
			}
			var supported []string
			_ = json.Unmarshal(chosen.Evaluator.Metrics, &supported)
			found := false
			for _, k := range supported {
				found = found || k == key
			}
			if !found && m.Reason != "" {
				return nil, problem(422, "metric_unsupported", "evaluator does not register the selected metric")
			}
			m.GradeID = chosen.Grade.ID
			m.State = chosen.Grade.State
			m.Stopped = chosen.Stopped
			m.EvaluatorID = chosen.Evaluator.ID
			m.InputSHA256 = chosen.Grade.InputSHA256
			raw, _ := domain.CanonicalJSON(chosen.Evaluator)
			m.EvaluatorSHA256 = domain.SHA256(raw)
			if chosen.Grade.ErrorCategory != nil {
				m.ErrorCategory = *chosen.Grade.ErrorCategory
			}
			for _, score := range chosen.Scores {
				if score.MetricKey == key {
					m.Scores = append(m.Scores, score)
				}
			}
			if !m.State.Terminal() || !m.Stopped {
				m.MissingReason = "grading_unfinished"
			} else if len(m.Scores) > 0 {
				m.MissingReason = ""
			} else if m.State == domain.Failed {
				m.MissingReason = "grading_failed"
			} else {
				m.MissingReason = "score_missing"
			}
		}
		result = append(result, m)
	}
	return result, nil
}
