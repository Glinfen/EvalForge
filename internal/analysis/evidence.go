package analysis

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
)

// Fact is a public projection. Raw prompts, file paths, commands, and provider
// credentials never form part of the model's evidence vocabulary.
type Fact struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Value    string `json:"value"`
	Profile  string `json:"profile_id,omitempty"`
	Sample   string `json:"sample_id,omitempty"`
	Attempt  string `json:"attempt_id,omitempty"`
	Grade    string `json:"grade_id,omitempty"`
	Score    string `json:"score_id,omitempty"`
	Trace    string `json:"trace_revision_id,omitempty"`
	Node     string `json:"node_key,omitempty"`
	Request  string `json:"request_id,omitempty"`
	Revision int64  `json:"revision,omitempty"`
	Page     int    `json:"page,omitempty"`
	Artifact string `json:"artifact_id,omitempty"`
	SHA      string `json:"sha256,omitempty"`
}

func (f Fact) Bind(scope string) Fact {
	f.ID = ""
	b, _ := json.Marshal(f)
	f.ID = "f_" + domain.SHA256(append([]byte(scope+"\n"), b...))[:24]
	return f
}
func display(v any) string { b, _ := json.Marshal(v); return string(b) }

func Select(r evaluation.AssessmentReport, ids []string) (evaluation.AssessmentReport, error) {
	if len(ids) == 0 {
		return r, nil
	}
	selected := map[string]bool{}
	for _, id := range ids {
		selected[id] = true
	}
	m := r.Manifest
	m.Items = nil
	m.Operations = nil
	// Harbor's aggregate was computed for the original population.
	m.HarborMetrics = nil
	for _, item := range r.Manifest.Items {
		if selected[item.SampleID] {
			m.Items = append(m.Items, item)
		}
	}
	if len(m.Items) != len(ids) {
		return r, fmt.Errorf("sample outside assessment")
	}
	for _, op := range r.Manifest.Operations {
		if selected[op.SampleID] {
			m.Operations = append(m.Operations, op)
		}
	}
	return evaluation.BuildReport(r.ID, false, m)
}

func SummaryFacts(r evaluation.AssessmentReport) []Fact {
	out := []Fact{{Kind: "comparison", Label: "assessment_rules", Value: r.Manifest.RulesVersion}}
	for _, p := range r.Manifest.ProfileIDs {
		s := r.Summaries[p]
		add := func(label, value string) {
			out = append(out, Fact{Kind: "comparison", Profile: p, Label: label, Value: value})
		}
		for _, i := range r.Manifest.Items {
			if i.ProfileID == p && i.Configuration != nil {
				add("profile", i.Configuration.AgentKind+" / "+i.Configuration.Model)
				break
			}
		}
		for _, v := range []struct {
			name string
			rate evaluation.Rate
		}{{"planned_pass_rate", s.Planned}, {"valid_pass_rate", s.Valid}, {"grading_coverage", s.Coverage}} {
			add(v.name, display(v.rate))
		}
		add("known_cost_usd", display(s.SelectedCost))
		if len(s.Performance) == 0 {
			add("performance_coverage", "performance metrics were not recorded in this assessment version")
		}
		if native, ok := r.Manifest.HarborMetrics[p]; ok && len(native.Metrics) > 0 {
			add("harbor_metrics", display(native.Metrics))
		}
		if s.Repeats != nil {
			add("repeat_consistency", display(s.Repeats.Classifications))
		}
		for _, k := range slices.Sorted(maps.Keys(s.Performance)) {
			perf := s.Performance[k]
			perf.Attempts = nil
			add(k, display(perf))
		}
		for _, k := range slices.Sorted(maps.Keys(s.Metrics)) {
			if strings.HasPrefix(k, "tool.") {
				add(k, display(s.Metrics[k]))
			}
		}
	}
	if c := r.Comparison; c != nil {
		// A configuration mismatch prevents a controlled comparison. Both raw
		// outcomes still describe what happened on the intersection of scored cases.
		var shared, baseline, candidate int
		for _, p := range c.Pairs {
			a, b := r.Outcomes[p.BaselineSampleID].Bucket, r.Outcomes[p.CandidateSampleID].Bucket
			if !domain.OneOf(a, "passed", "failed") || !domain.OneOf(b, "passed", "failed") {
				continue
			}
			shared++
			if a == "passed" {
				baseline++
			}
			if b == "passed" {
				candidate++
			}
		}
		out = append(out, Fact{Kind: "comparison", Label: "paired_pass", Value: display(map[string]any{"compatible": c.Compatible, "reasons": c.Reasons, "valid_pairs": shared, "controlled_pairs": c.PairedValid, "baseline": c.BaselineProfileID, "candidate": c.CandidateProfileID, "baseline_pass": baseline, "candidate_pass": candidate})})
	}
	return out
}
func ItemFacts(i evaluation.AssessmentItem, outcome evaluation.Outcome, emit func(Fact) error) error {
	base := Fact{Profile: i.ProfileID, Sample: i.SampleID, Attempt: i.AttemptID}
	put := func(kind, label, value string) error {
		f := base
		f.Kind = kind
		f.Label = label
		f.Value = value
		return emit(f)
	}
	if err := put("case", i.CaseID, display(map[string]any{"bucket": outcome.Bucket, "reason": outcome.Reason, "state": i.State, "error_source": i.ErrorSource, "error_category": i.ErrorCategory, "missing": i.MissingReason, "resources_stopped": i.Stopped})); err != nil {
		return err
	}
	for _, m := range i.Metrics {
		for _, score := range m.Scores {
			f := base
			f.Kind = "score"
			f.Label = m.Metric
			f.Grade = m.GradeID
			f.Score = score.ID
			if score.TargetRef != nil {
				f.Trace = score.TargetRef.TraceRevisionID
				f.Node = score.TargetKey
			}
			// Free-form judge explanations and string-valued scores may contain source material.
			var scalar any
			if len(score.Value) <= 128 {
				switch score.ValueType {
				case "boolean", "bool":
					if string(score.Value) == "true" || string(score.Value) == "false" {
						scalar = json.RawMessage(score.Value)
					}
				case "number", "integer", "ratio", "decimal":
					var n json.Number
					if json.Unmarshal(score.Value, &n) == nil && n.String() != "" {
						if _, err := n.Float64(); err == nil {
							scalar = n.String()
						}
					}
				}
			}
			f.Value = display(map[string]any{"status": score.Status, "reason": score.ReasonCode, "unit": score.Unit, "value": scalar})
			if err := emit(f); err != nil {
				return err
			}
		}
	}
	if i.Performance == nil {
		return put("coverage", "performance", "not recorded at sealing")
	}
	perf := i.Performance
	if err := put("stage", "stages_ms", display(perf.Stages)); err != nil {
		return err
	}
	if err := put("coverage", "request_coverage", display(map[string]any{"source": perf.RequestSource, "complete": perf.RequestPopulationComplete, "observed": len(perf.Requests)})); err != nil {
		return err
	}
	for n, q := range perf.Requests {
		f := base
		f.Kind = "request"
		f.Request = q.ID
		f.Revision = q.Revision
		f.SHA = q.SHA256
		f.Page = 1 + n/20
		f.Label = "request"
		f.Value = display(q)
		if err := emit(f); err != nil {
			return err
		}
	}
	return nil
}
