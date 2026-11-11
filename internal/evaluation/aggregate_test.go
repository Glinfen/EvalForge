package evaluation

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"testing"

	"agentcontrolplane/internal/domain"
)

type assessmentGolden struct {
	Name     string             `json:"name"`
	Manifest AssessmentManifest `json:"manifest"`
	Expected struct {
		N, P, F, V               int
		Planned, Valid, Coverage *float64
		Buckets                  map[string]int
		KnownCost                string `json:"known_cost"`
		CostCoverage             string `json:"cost_coverage"`
		Latency                  *Distribution
	} `json:"expected"`
}

func goldens(t *testing.T) []assessmentGolden {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/vnext/evaluation/assessments.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []assessmentGolden
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}
func TestAssessmentGolden(t *testing.T) {
	for _, tc := range goldens(t) {
		t.Run(tc.Name, func(t *testing.T) {
			r, err := BuildReport("fixed", false, tc.Manifest)
			if err != nil {
				t.Fatal(err)
			}
			s := r.Summaries["base"]
			e := tc.Expected
			if s.N != e.N || s.P != e.P || s.F != e.F || s.V != e.V {
				t.Fatalf("counts %+v", s)
			}
			for key, pair := range map[string][2]*float64{"planned": {s.Planned.Value, e.Planned}, "valid": {s.Valid.Value, e.Valid}, "coverage": {s.Coverage.Value, e.Coverage}} {
				if (pair[0] == nil) != (pair[1] == nil) || pair[0] != nil && math.Abs(*pair[0]-*pair[1]) > 1e-12 {
					t.Fatalf("%s: %v vs %v", key, pair[0], pair[1])
				}
			}
			total := 0
			for _, n := range s.Buckets {
				total += n
			}
			if total != s.N {
				t.Fatal("bucket partition", s.Buckets)
			}
			for b, n := range e.Buckets {
				if s.Buckets[b] != n {
					t.Fatal(b, s.Buckets)
				}
			}
			if e.KnownCost != "" && (s.SelectedCost.KnownUSD != e.KnownCost || s.SelectedCost.Coverage != e.CostCoverage) {
				t.Fatal(s.SelectedCost)
			}
			if e.Latency != nil && !reflect.DeepEqual(s.Metrics["latency.agent_ms"].Distribution, *e.Latency) {
				t.Fatal(s.Metrics)
			}
			if tc.Name == "G02" && (s.Planned.Reason != "pending" || !s.Valid.Provisional || !s.Coverage.Provisional || *s.ProvisionalPlanned.Value != .25) {
				t.Fatal(s)
			}
			if s.V == 0 && s.Valid.Reason != "empty_denominator" {
				t.Fatal(s.Valid)
			}
		})
	}
}
func TestAssessmentComparisonCoverageAndCompatibility(t *testing.T) {
	m := goldens(t)[0].Manifest
	m.ProfileIDs = []string{"base", "candidate"}
	for _, i := range append([]AssessmentItem{}, m.Items...) {
		i.ProfileID = "candidate"
		i.SampleID += "-candidate"
		if i.CaseID == "fail" {
			i.Metrics = append([]MetricSelection{}, i.Metrics...)
			i.Metrics[0].Scores = append([]domain.Score{}, i.Metrics[0].Scores...)
			i.Metrics[0].Scores[0].Value = json.RawMessage("true")
		}
		m.Items = append(m.Items, i)
	}
	r, err := BuildReport("id", false, m)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Comparison
	if !c.Compatible || c.PairedValid != 2 || c.Transitions["fail_to_pass"] != 1 || c.Transitions["unpaired"] != 2 || c.PlannedDeltaPP == nil || *c.PlannedDeltaPP != 25 {
		t.Fatalf("comparison %+v", c)
	}
	m.Items[4].Conditions = map[string]string{"source_kind": "fake", "environment": "fixed", "budget": "fixed", "agent": "other"}
	r, _ = BuildReport("id", false, m)
	if r.Comparison.Compatible || r.Comparison.PlannedDeltaPP != nil {
		t.Fatal("undeclared agent comparison", r.Comparison)
	}
	m.Protocol.ComparisonVariables = []string{"agent"}
	r, _ = BuildReport("id", false, m)
	if !r.Comparison.Compatible {
		t.Fatal(r.Comparison)
	}
	m.Items[4].Conditions["budget"] = "different"
	r, _ = BuildReport("id", false, m)
	if r.Comparison.Compatible {
		t.Fatal("budget comparison accepted")
	}
	m.Items = m.Items[:len(m.Items)-1]
	r, _ = BuildReport("id", false, m)
	if r.Comparison.Transitions["unpaired"] < 2 {
		t.Fatal("missing pair became improvement")
	}
}
func TestAssessmentCostsAndPairedDeltas(t *testing.T) {
	m := goldens(t)[2].Manifest
	m.ProfileIDs = []string{"base", "candidate"}
	for _, i := range append([]AssessmentItem{}, m.Items...) {
		i.ProfileID = "candidate"
		i.SampleID += "-candidate"
		m.Items = append(m.Items, i)
	}
	r, _ := BuildReport("id", false, m)
	d := r.Comparison.Deltas["cost.known_usd"]
	if d.NValid != 2 || d.NTotal != 3 || d.BaselineMean == nil || *d.BaselineMean != "0.15" || *d.MeanDelta != "0" || d.Coverage.Value == nil || *d.Coverage.Value != 2.0/3 {
		t.Fatal(d)
	}
	c := SumCosts([]Cost{{KnownUSD: "999999999999999999999.99", UnknownUnits: ptr(int64(0)), Coverage: "complete", NTotal: 1, NComplete: 1}, {KnownUSD: "0.01", UnknownUnits: ptr(int64(0)), Coverage: "complete", NTotal: 1, NComplete: 1}})
	if c.KnownUSD != "1000000000000000000000" || c.Coverage != "complete" {
		t.Fatal(c)
	}
	for n := range m.Items {
		for j := range m.Items[n].Metrics {
			if m.Items[n].Metrics[j].Metric == "cost.known_usd" {
				m.Items[n].Metrics[j].Scores[0].Value = json.RawMessage(`"0"`)
			}
		}
	}
	r, _ = BuildReport("id", false, m)
	d = r.Comparison.Deltas["cost.known_usd"]
	if d.RelativeChange != nil || d.Reason != "zero_baseline" {
		t.Fatal(d)
	}
}
func TestAssessmentBucketPriorityAndEmptyPopulation(t *testing.T) {
	i := goldens(t)[4].Manifest.Items[0]
	i.State = domain.Cancelled
	i.Cancelled = true
	i.Stopped = false
	if b, _ := Bucket(i, Protocol{}); b != "pending" {
		t.Fatal(b)
	}
	i.Stopped = true
	if b, _ := Bucket(i, Protocol{}); b != "intervened" {
		t.Fatal(b)
	}
	i.Interventions = nil
	if b, _ := Bucket(i, Protocol{}); b != "cancelled" {
		t.Fatal(b)
	}
	s := Summarize(nil, nil, Protocol{})
	if s.Planned.Value != nil || s.Valid.Value != nil || s.Coverage.Value != nil || s.Planned.Reason != "empty_denominator" {
		t.Fatal(s)
	}
	d := distribution([]float64{0, 10}, 2)
	if *d.P50 != 5 || *d.P95 != 9.5 {
		t.Fatal("percentile_cont", d)
	}
}

func TestAssessmentExplicitFirstGradeCannotMaskSelectionMismatch(t *testing.T) {
	m := goldens(t)[0].Manifest
	m.Items = m.Items[:1]
	m.ProfileIDs = []string{"base", "candidate"}
	candidate := m.Items[0]
	candidate.ProfileID = "candidate"
	candidate.SampleID = "candidate"
	candidate.Metrics = append([]MetricSelection{}, candidate.Metrics...)
	m.Items[0].Metrics[0].Reason = "explicit first"
	m.Items[0].Metrics[0].Ordinal = 1
	candidate.Metrics[0].Reason = "explicit second"
	candidate.Metrics[0].GradeID = "second-grade"
	candidate.Metrics[0].Ordinal = 2
	m.Items = append(m.Items, candidate)
	r, err := BuildReport("id", false, m)
	if err != nil {
		t.Fatal(err)
	}
	if r.Comparison.Compatible || r.Comparison.PlannedDeltaPP != nil || r.Comparison.Transitions["unpaired"] != 1 {
		t.Fatal(r.Comparison)
	}
}
