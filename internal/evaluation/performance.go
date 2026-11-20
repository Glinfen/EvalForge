package evaluation

import (
	"encoding/json"
	"math/big"
	"slices"
	"sort"
	"text/template"
)

const PerformanceVersion = "acp-aggregate-3"

type HarborMetricResult struct {
	Type   string             `json:"type"`
	Status string             `json:"status"`
	Reason string             `json:"reason,omitempty"`
	Value  map[string]float64 `json:"value,omitempty"`
}
type HarborMetricSet struct {
	Source        string               `json:"source"`
	Revision      string               `json:"revision"`
	HarborVersion string               `json:"harbor_version"`
	Config        []json.RawMessage    `json:"config"`
	Metrics       []HarborMetricResult `json:"metrics"`
	Valid         int                  `json:"valid"`
	Total         int                  `json:"total"`
}

type RequestObservation struct {
	ID           string `json:"id"`
	Revision     int64  `json:"revision,omitempty"`
	SHA256       string `json:"evidence_sha256,omitempty"`
	Input        *int64 `json:"input,omitempty"`
	Cached       *int64 `json:"cached,omitempty"`
	Output       *int64 `json:"output,omitempty"`
	CacheWrite   *int64 `json:"cache_write,omitempty"`
	Reasoning    *int64 `json:"reasoning,omitempty"`
	RequestMS    *int64 `json:"request_ms,omitempty"`
	FirstDeltaMS *int64 `json:"first_output_delta_ms,omitempty"`
	Retry        *int   `json:"retry_ordinal,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
}

type AttemptPerformance struct {
	Requests                  []RequestObservation       `json:"requests,omitempty"`
	RequestSource             string                     `json:"request_source"`
	RequestPopulationComplete bool                       `json:"request_population_complete"`
	PriceRevision             string                     `json:"price_revision,omitempty"`
	Stages                    map[string]int64           `json:"stages_ms"`
	StageEvidence             string                     `json:"stage_evidence,omitempty"`
	Rewards                   map[string]json.RawMessage `json:"rewards,omitempty"`
	RewardEvidence            string                     `json:"reward_evidence,omitempty"`
}

type PerformanceMetric struct {
	Kind            string         `json:"kind"`
	Unit            string         `json:"unit"`
	Value           *float64       `json:"value"`
	Decimal         *string        `json:"decimal,omitempty"`
	Numerator       int64          `json:"numerator"`
	Denominator     int64          `json:"denominator"`
	Valid           int            `json:"valid"`
	Total           int            `json:"total"`
	OpenPopulations int            `json:"attempts_with_unknown_population"`
	Distribution    *Distribution  `json:"distribution,omitempty"`
	Statuses        map[string]int `json:"statuses"`
	Reasons         map[string]int `json:"reasons"`
	Attempts        []string       `json:"attempt_ids"`
}

type metricBuilder struct {
	PerformanceMetric
	values []float64
}

func performanceMetrics(items []AssessmentItem, summary Summary) map[string]PerformanceMetric {
	builders := map[string]*metricBuilder{}
	add := func(key, kind, unit string) *metricBuilder {
		b := &metricBuilder{PerformanceMetric: PerformanceMetric{Kind: kind, Unit: unit, Statuses: map[string]int{}, Reasons: map[string]int{}, Attempts: []string{}}}
		builders[key] = b
		return b
	}
	stages := []string{"latency.queue_ms", "latency.end_to_end_ms", "harbor.environment_setup_ms", "harbor.agent_setup_ms", "harbor.agent_execution_ms", "harbor.verifier_ms", "latency.setup_ms", "latency.agent_ms", "latency.verifier_ms"}
	for _, k := range stages {
		add(k, "distribution", "ms")
	}
	keys := []string{"usage.input_tokens", "usage.output_tokens", "usage.cached_input_tokens", "usage.cache_write_tokens", "usage.reasoning_tokens", "usage.cache_hit_rate", "request.error_rate", "request.retry_rate", "latency.model_request_ms", "latency.first_output_delta_ms", "latency.ttft_ms"}
	for j, k := range keys {
		switch {
		case j < 5:
			add(k, "sum", "tokens")
		case j < 8:
			add(k, "rate", "ratio")
		default:
			add(k, "distribution", "ms")
		}
	}
	infra := add("execution.infrastructure_error_rate", "rate", "ratio")
	for _, k := range []string{"execution.timeout", "execution.cancelled", "execution.verifier_error", "tool.call_count", "tool.observed_call_count", "tool.blocked_count"} {
		add(k, "sum", "count")
	}
	for _, k := range []string{"tool.execution_success", "tool.argument_schema_valid"} {
		add(k, "rate", "ratio")
	}
	for _, i := range items {
		a := i.Performance
		if a == nil {
			a = &AttemptPerformance{}
		}
		for _, key := range stages {
			b := builders[key]
			if v, ok := a.Stages[key]; ok && v >= 0 {
				b.take(i.AttemptID, v, 1)
				continue
			}
			s := i.Metric(key)
			if v, ok := number(s.AttemptScore()); ok {
				b.take(i.AttemptID, int64(v), 1)
			} else {
				b.gap("missing", "duration_boundary_missing")
			}
		}
		for _, key := range keys {
			if !a.RequestPopulationComplete {
				builders[key].OpenPopulations++
			}
		}
		for _, r := range a.Requests {
			for j, n := range []*int64{r.Input, r.Output, r.Cached, r.CacheWrite, r.Reasoning} {
				b := builders[keys[j]]
				if n == nil {
					b.gap("missing", "counter_not_reported")
				} else {
					b.take(i.AttemptID, *n, 1)
				}
			}
			b := builders["usage.cache_hit_rate"]
			if r.Input != nil && r.Cached != nil && *r.Cached <= *r.Input {
				b.take(i.AttemptID, *r.Cached, *r.Input)
			} else {
				b.gap("missing", "cache_pair_unavailable")
			}
			b = builders["request.error_rate"]
			switch r.Outcome {
			case "success":
				b.take(i.AttemptID, 0, 1)
			case "error":
				b.take(i.AttemptID, 1, 1)
			default:
				b.gap("missing", "request_outcome_unknown")
			}
			b = builders["request.retry_rate"]
			if r.Retry == nil {
				b.gap("missing", "retry_identity_unavailable")
			} else {
				b.take(i.AttemptID, flag(*r.Retry > 0), 1)
			}
			for j, n := range []*int64{r.RequestMS, r.FirstDeltaMS} {
				b = builders[keys[8+j]]
				if n == nil {
					b.gap("missing", "gateway_boundary_unavailable")
				} else {
					b.take(i.AttemptID, *n, 1)
				}
			}
			builders["latency.ttft_ms"].gap("not_supported", "token_boundary_not_exported")
		}
		if i.AttemptID == "" || !i.State.Terminal() {
			infra.gap("not_applicable", "execution_not_terminal")
		} else {
			infra.take(i.AttemptID, flag(i.ErrorSource == "platform" || i.Metric("task.pass").ErrorCategory == "resource_error"), 1)
		}
		for key, outcome := range map[string]bool{"execution.timeout": i.State == "timed_out", "execution.cancelled": i.Cancelled || i.State == "cancelled", "execution.verifier_error": i.Metric("task.pass").ErrorCategory == "verifier_error"} {
			if !i.State.Terminal() {
				builders[key].gap("missing", "execution_not_terminal")
			} else {
				builders[key].take(i.AttemptID, flag(outcome), 1)
			}
		}
		for _, key := range []string{"tool.call_count", "tool.observed_call_count", "tool.blocked_count", "tool.execution_success", "tool.argument_schema_valid"} {
			s := i.Metric(key)
			b := builders[key]
			if len(s.Scores) == 0 {
				if n, ok := number(i.Metric("tool.call_count").AttemptScore()); ok && n == 0 && b.Kind == "rate" {
					continue
				}
				if b.Kind == "rate" {
					b.OpenPopulations++
					b.Reasons["tool_population_unknown"]++
				} else {
					b.gap("missing", s.MissingReason)
				}
			}
			for _, v := range s.Scores {
				if v.Status != "valid" {
					b.gap(v.Status, v.ReasonCode)
					continue
				}
				if b.Kind == "rate" {
					b.take(i.AttemptID, flag(string(v.Value) == "true"), 1)
				} else if n, ok := number(&v); ok {
					b.take(i.AttemptID, int64(n), 1)
				}
			}
		}
	}
	out := map[string]PerformanceMetric{}
	for k, b := range builders {
		switch b.Kind {
		case "rate":
			if b.Denominator > 0 {
				b.Value = ptr(float64(b.Numerator) / float64(b.Denominator))
			} else {
				b.Reasons["empty_denominator"]++
			}
		case "distribution":
			d := distribution(b.values, b.Total)
			b.Distribution = &d
		case "sum":
			if b.Valid > 0 || b.Total == 0 && b.OpenPopulations == 0 && len(items) > 0 {
				b.Value = ptr(float64(b.Numerator))
			}
		}
		if b.OpenPopulations > 0 {
			b.Reasons["population_incomplete"] = b.OpenPopulations
		}
		sort.Strings(b.Attempts)
		out[k] = b.PerformanceMetric
	}
	for k, d := range map[string]int{"cost.per_planned_usd": summary.N, "cost.per_solved_usd": summary.P} {
		b := add(k, "money", "USD")
		b.Denominator = int64(d)
		b.Total = summary.N
		b.Valid = summary.SelectedCost.NComplete
		for _, i := range items {
			if i.AttemptID != "" {
				b.Attempts = append(b.Attempts, i.AttemptID)
			}
		}
		if k == "cost.per_solved_usd" && summary.Valid.Reason == "not_applicable" {
			b.Valid = 0
			b.Statuses["not_applicable"] = summary.N
			b.Reasons["reward_mapping_unregistered"] = summary.N
			out[k] = b.PerformanceMetric
			continue
		}
		if d == 0 {
			b.Reasons["empty_denominator"]++
		}
		if summary.SelectedCost.Coverage != "complete" {
			b.Reasons["incomplete_cost_coverage"]++
		} else if d > 0 {
			v, ok := decimal(summary.SelectedCost.KnownUSD)
			if ok {
				b.Decimal = ptr(exact(v.Quo(v, big.NewRat(int64(d), 1))))
			}
		}
		out[k] = b.PerformanceMetric
	}
	return out
}

func flag(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func (b *metricBuilder) take(id string, n, d int64) {
	b.Valid++
	b.Total++
	b.Statuses["valid"]++
	b.Numerator += n
	b.Denominator += d
	if b.Kind == "distribution" {
		b.values = append(b.values, float64(n))
	}
	if id != "" && !slices.Contains(b.Attempts, id) {
		b.Attempts = append(b.Attempts, id)
	}
}
func (b *metricBuilder) gap(status, reason string) {
	b.Total++
	b.Statuses[status]++
	if reason != "" {
		b.Reasons[reason]++
	}
}

var performanceTemplate = template.Must(template.New("performance").Funcs(template.FuncMap{"jsonBlock": reportJSON}).Parse(`
## 性能指标与观测覆盖
{{range $id,$s := .Summaries}}
### {{$id}}

| 指标 | 值 | 有效 / 观测 | 缺失原因 |
| --- | --- | --- | --- |
{{range $key,$m := $s.Performance -}}
| {{$key}} | {{if $m.Distribution}}P50 {{with $m.Distribution.P50}}{{.}}{{else}}—{{end}} / P95 {{with $m.Distribution.P95}}{{.}}{{else}}—{{end}}{{else if $m.Decimal}}{{$m.Decimal}}{{else if $m.Value}}{{$m.Value}}{{else}}—{{end}} {{if eq $m.Kind "rate"}}({{$m.Numerator}}/{{$m.Denominator}}){{end}} | {{$m.Valid}} / {{$m.Total}} | {{range $reason,$n := $m.Reasons}}{{$reason}} × {{$n}} {{end}} |
{{end}}{{end}}{{range $id,$v := .Manifest.HarborMetrics}}
### Harbor 原生指标 · {{$id}}

{{$v.Source}} · {{$v.Revision}} · Harbor {{$v.HarborVersion}} · 有效奖励 {{$v.Valid}} / {{$v.Total}}
{{range $v.Metrics}}
- {{.Type}} · {{.Status}} {{if .Reason}}{{.Reason}}{{else}}{{jsonBlock .Value}}{{end}}
{{end}}{{end}}`))
