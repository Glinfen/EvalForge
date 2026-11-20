package evaluation

import (
	"agentcontrolplane/internal/domain"
	"math"
	"testing"
)

func TestPhysicalPerformanceDenominators(t *testing.T) {
	num := func(n int64) *int64 { return &n }
	first, retry := 0, 1
	items := []AssessmentItem{{AttemptID: "first", State: domain.Succeeded, Performance: &AttemptPerformance{RequestPopulationComplete: true, Stages: map[string]int64{"latency.end_to_end_ms": 10}, Requests: []RequestObservation{
		{ID: "a", Input: num(100), Cached: num(90), FirstDeltaMS: num(20), RequestMS: num(60), Outcome: "success", Retry: &first},
		{ID: "b", Input: num(900), Cached: num(0), FirstDeltaMS: num(80), RequestMS: num(100), Outcome: "error", Retry: &retry},
		{ID: "c", Input: num(50)},
	}}}, {AttemptID: "historic", State: domain.Failed, Performance: &AttemptPerformance{Stages: map[string]int64{"latency.end_to_end_ms": 90}}}}
	m := performanceMetrics(items, Summary{N: 2, P: 1, SelectedCost: Cost{KnownUSD: "2.1", Coverage: "complete"}})
	cache := m["usage.cache_hit_rate"]
	if cache.Value == nil || *cache.Value != 0.09 || cache.Numerator != 90 || cache.Denominator != 1000 || cache.Valid != 2 || cache.Total != 3 || cache.OpenPopulations != 1 {
		t.Fatal(cache)
	}
	for _, k := range []string{"request.retry_rate", "request.error_rate"} {
		x := m[k]
		if x.Value == nil || *x.Value != 0.5 || x.Valid != 2 || x.Total != 3 {
			t.Fatal(k, x)
		}
	}
	delta := m["latency.first_output_delta_ms"].Distribution
	if delta.P50 == nil || *delta.P50 != 50 || math.Abs(*delta.P95-77) > 0.0001 {
		t.Fatal(delta)
	}
	ttft := m["latency.ttft_ms"]
	if ttft.Valid != 0 || ttft.Statuses["not_supported"] != 3 || ttft.Distribution.P50 != nil {
		t.Fatal(ttft)
	}
	if *m["latency.end_to_end_ms"].Distribution.P50 != 50 {
		t.Fatal(m)
	}
	q := performanceMetrics([]AssessmentItem{{Performance: &AttemptPerformance{RequestPopulationComplete: true, Requests: []RequestObservation{{Input: num(0), Cached: num(0)}}}}}, Summary{})
	if q["usage.cache_hit_rate"].Value != nil || q["cost.per_solved_usd"].Decimal != nil {
		t.Fatal(q)
	}
}
