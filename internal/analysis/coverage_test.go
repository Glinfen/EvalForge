package analysis

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"encoding/json"
	"os"
	"testing"
)

func TestHeldOutMissingCacheAndCost(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/v05/holdout.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Requests []evaluation.RequestObservation
		Expected struct {
			Valid, Total           int
			Numerator, Denominator int64
		} `json:"expected_cache"`
		Cost string `json:"expected_missing_cost_coverage"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	i := evaluation.AssessmentItem{AttemptID: "selected", SampleID: "s", CaseID: "c", ProfileID: "p", State: domain.Succeeded, Stopped: true, NormalCompletion: true, Performance: &evaluation.AttemptPerformance{Requests: fixture.Requests, RequestSource: "meter", RequestPopulationComplete: true}}
	report, err := evaluation.BuildReport("snapshot", false, evaluation.AssessmentManifest{RulesVersion: evaluation.PerformanceVersion, ProfileIDs: []string{"p"}, Items: []evaluation.AssessmentItem{i}})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range SummaryFacts(report) {
		switch f.Label {
		case "known_cost_usd":
			var c evaluation.Cost
			json.Unmarshal([]byte(f.Value), &c)
			if c.Coverage != fixture.Cost || c.KnownUnits != 0 {
				t.Fatal(c)
			}
			seen[f.Label] = true
		case "usage.cache_hit_rate":
			var m evaluation.PerformanceMetric
			json.Unmarshal([]byte(f.Value), &m)
			g := fixture.Expected
			if m.Valid != g.Valid || m.Total != g.Total || m.Numerator != g.Numerator || m.Denominator != g.Denominator {
				t.Fatal(m)
			}
			seen[f.Label] = true
		}
	}
	if len(seen) != 2 {
		t.Fatal("coverage facts missing")
	}
}
