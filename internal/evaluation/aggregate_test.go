package evaluation

import (
	"encoding/json"
	"fmt"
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
			if s.Repeats != nil {
				t.Fatal("single-run assessment acquired repeat statistics")
			}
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

func TestUnmappedNativeRewardsHaveNoBinaryRates(t *testing.T) {
	unmapped := AssessmentItem{SampleID: "unmapped", CaseID: "native", CaseRevision: "native-rev",
		ProfileID: "base", AttemptID: "native-attempt", Ordinal: 1, State: domain.Succeeded, Stopped: true,
		BinaryPassNotApplicable: true,
		Performance:             &AttemptPerformance{Rewards: map[string]json.RawMessage{"quality": json.RawMessage("0.75")}},
	}
	candidate := unmapped
	candidate.ProfileID, candidate.SampleID = "candidate", "unmapped-other"
	report, err := BuildReport("fixed", false, AssessmentManifest{RulesVersion: PerformanceVersion,
		ProfileIDs: []string{"base", "candidate"}, Items: []AssessmentItem{unmapped, candidate}, RepeatCount: 3})
	if err != nil {
		t.Fatal(err)
	}
	base := report.Summaries["base"]
	for _, r := range []Rate{base.Planned, base.ProvisionalPlanned, base.Valid, base.Coverage, base.Repeats.Coverage, base.Repeats.RunPassRate} {
		if r.Value != nil || r.Reason != "not_applicable" {
			t.Fatalf("unmapped reward produced a binary rate: %+v", r)
		}
	}
	if report.Comparison.PlannedDeltaPP != nil || base.Repeats.Cases[0].Classification != "not_applicable" ||
		string(report.Manifest.Items[0].Performance.Rewards["quality"]) != "0.75" {
		t.Fatal("comparison or repeat summary lost applicability or original reward")
	}
	mapped := AssessmentItem{AttemptID: "binary-attempt", State: domain.Succeeded, Stopped: true,
		Metrics: []MetricSelection{{Metric: "task.pass", GradeID: "binary-grade", State: domain.Succeeded, Stopped: true,
			Scores: []domain.Score{{Source: "verifier", TargetKind: "attempt", Status: "valid", Value: json.RawMessage("true")}},
		}},
	}
	mixed := Summarize([]AssessmentItem{unmapped, mapped}, nil, Protocol{})
	if mixed.N != 2 || mixed.Planned.Denominator != 1 || mixed.Planned.Value == nil || *mixed.Planned.Value != 1 || mixed.Coverage.Denominator != 1 {
		t.Fatalf("unmapped sample entered the binary denominator: %+v", mixed)
	}
}

func TestLedgerIncludesRerunsAndModelGradesInOperationCost(t *testing.T) {
	complete := func(usd string) Cost {
		return Cost{KnownUSD: usd, Coverage: "complete", KnownUnits: 1, UnknownUnits: ptr(int64(0)), NTotal: 1, NComplete: 1}
	}
	selected := complete("1.2")
	m := AssessmentManifest{RequestLedger: true, ProfileIDs: []string{"base"},
		Items: []AssessmentItem{{ProfileID: "base", SampleID: "sample", AttemptID: "selected", LedgerCost: &selected}},
		Operations: []Operation{
			{ProfileID: "base", Kind: "agent", Cost: selected},
			{ProfileID: "base", Kind: "agent", Cost: complete("0.8")},
			{ProfileID: "base", Kind: "model_judge", Cost: complete("0.25")},
			{ProfileID: "base", Kind: "analysis", Cost: UnknownCost()},
		}}
	r, err := BuildReport("fixed", false, m)
	if err != nil {
		t.Fatal(err)
	}
	s := r.Summaries["base"]
	if s.SelectedCost.KnownUSD != "1.2" || s.OperationCost.KnownUSD != "2.25" || s.OperationCost.UnknownUnits != nil || r.OperationCosts["agent"].KnownUSD != "2" {
		t.Fatalf("cost scopes %+v", s)
	}
}

func TestAssessmentIndependentRepeats(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/vnext/evaluation/repeats.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Count int `json:"repeat_count"`
		Cases []struct {
			ID, Classification string
			Passed, Failed     int
			Runs               []string
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	examples := goldens(t)
	outcomes := map[string]AssessmentItem{}
	for _, example := range examples {
		for _, item := range example.Manifest.Items {
			outcomes[item.CaseID] = item
		}
	}
	retry := outcomes["pass"]
	retry.Ordinal, retry.AttemptID = 2, "replacement-attempt"
	outcomes["retry"] = retry
	m := examples[0].Manifest
	m.Items = nil
	m.RepeatCount = fixture.Count
	m.Protocol.Cohort = "assisted"
	for _, c := range fixture.Cases {
		for index, outcome := range c.Runs {
			item, ok := outcomes[outcome]
			if !ok {
				t.Fatalf("unknown fixture outcome %q", outcome)
			}
			item.CaseID, item.CaseRevision, item.RepeatIndex = c.ID, c.ID, index+1
			item.SampleID = fmt.Sprintf("%s-%d", c.ID, item.RepeatIndex)
			m.Items = append(m.Items, item)
		}
	}
	r, err := BuildReport("fixed", false, m)
	if err != nil {
		t.Fatal(err)
	}
	s := r.Summaries["base"].Repeats
	if s == nil || len(s.Cases) != len(fixture.Cases) {
		t.Fatalf("missing repeat cases: %+v", s)
	}
	for i, want := range fixture.Cases {
		got := s.Cases[i]
		if got.CaseID != want.ID || got.PlannedRepeats != 3 || got.Classification != want.Classification || got.PassCount != want.Passed || got.FailCount != want.Failed || got.ValidRepeats != want.Passed+want.Failed {
			t.Fatalf("%s: %+v", want.ID, got)
		}
		if want.ID == "G05" && (got.ValidPassRate.Value == nil || *got.ValidPassRate.Value != 1) {
			t.Fatal("G05 valid pass rate", got)
		}
	}
	if !reflect.DeepEqual(s.Classifications, map[string]int{"all_pass": 1, "all_fail": 1, "mixed": 1, "incomplete": 3}) ||
		s.Coverage.Numerator != 12 || s.Coverage.Denominator != 18 || !s.Coverage.Provisional ||
		s.RunPassRate.Value == nil || *s.RunPassRate.Value != 8.0/12 || s.ValidCases != 5 ||
		s.CaseMeanPassRate == nil || math.Abs(*s.CaseMeanPassRate-11.0/15) > 1e-12 {
		t.Fatalf("repeat weights and coverage: %+v", s)
	}
}

func TestRepeatMetricRangesUseMeasuredRuns(t *testing.T) {
	examples := goldens(t)
	costs, latencies := examples[2].Manifest.Items, examples[3].Manifest.Items
	for i := range costs {
		costs[i].CaseID, costs[i].CaseRevision, costs[i].RepeatIndex = "one-case", "one-revision", i+1
		for _, m := range latencies[i].Metrics {
			if m.Metric == "latency.agent_ms" {
				m.Metric = "latency.end_to_end_ms"
				costs[i].Metrics = append(costs[i].Metrics, m)
			}
		}
	}
	s := summarizeRepeats(costs, Protocol{}, 3)
	c := s.Cases[0]
	if c.CostUSD.NValid != 2 || *c.CostUSD.Min != "0.1" || *c.CostUSD.Max != "0.2" || c.LatencyMS.NValid != 1 || *c.LatencyMS.Min != "10" || *c.LatencyMS.Max != "10" {
		t.Fatal(c)
	}
	if s.CaseMeanPassRate != nil || s.RunPassRate.Value != nil {
		t.Fatal("unscored cohort received a valid pass rate", s)
	}
}

func TestComparisonPairsIndependentRepeatIndices(t *testing.T) {
	m := goldens(t)[0].Manifest
	pass, fail := m.Items[0], m.Items[1]
	m.Items = nil
	m.RepeatCount = 10
	m.ProfileIDs = []string{"base", "candidate"}
	for n := 1; n <= m.RepeatCount; n++ {
		a, b := pass, fail
		a.RepeatIndex, b.RepeatIndex = n, m.RepeatCount+1-n
		b.ProfileID, b.CaseID, b.CaseRevision = "candidate", a.CaseID, a.CaseRevision
		a.SampleID, b.SampleID = fmt.Sprintf("base-%d", a.RepeatIndex), fmt.Sprintf("candidate-%d", b.RepeatIndex)
		m.Items = append(m.Items, a, b)
	}
	r, err := BuildReport("fixed", false, m)
	if err != nil || r.Comparison == nil || r.Comparison.PairedValid != 10 || r.Comparison.Transitions["pass_to_fail"] != 10 {
		t.Fatal(r.Comparison, err)
	}
	for i, pair := range r.Comparison.Pairs {
		if pair.RepeatIndex != i+1 || pair.BaselineSampleID != fmt.Sprintf("base-%d", i+1) || pair.CandidateSampleID != fmt.Sprintf("candidate-%d", i+1) {
			t.Fatal("mispaired independent run", pair)
		}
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
