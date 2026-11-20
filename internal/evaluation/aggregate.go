package evaluation

import (
	"encoding/json"
	"math"
	"math/big"
	"sort"
	"strings"

	"agentcontrolplane/internal/domain"
)

func ptr[T any](v T) *T { return &v }

func rate(n, d int, provisional bool) Rate {
	r := Rate{Numerator: n, Denominator: d, Provisional: provisional}
	if d == 0 {
		r.Reason = "empty_denominator"
	} else {
		r.Value = ptr(float64(n) / float64(d))
	}
	return r
}

// Bucket priority is part of AggregateVersion, not a UI presentation choice.
func Bucket(i AssessmentItem, p Protocol) (string, string) {
	p = p.Defaults()
	if i.AttemptID != "" && (!i.State.Terminal() || !i.Stopped) {
		return "pending", "execution_unfinished"
	}
	for _, m := range i.Metrics {
		if m.GradeID != "" && (!m.State.Terminal() || !m.Stopped) {
			return "pending", "grading_unfinished"
		}
	}
	if len(i.Interventions) > 0 && p.Cohort == "autonomous" {
		return "intervened", "human_intervention"
	}
	if i.Cancelled || i.State == domain.Cancelled {
		return "cancelled", "user_cancelled"
	}
	if p.CompletionPolicy == "normal_completion_required" && !i.NormalCompletion {
		return "unscored", "normal_completion_required"
	}
	m := i.Metric("task.pass")
	if s := m.AttemptScore(); !i.BinaryPassNotApplicable && s != nil && s.Status == "valid" && s.Source == "verifier" {
		var v bool
		if json.Unmarshal(s.Value, &v) == nil && string(s.Value) != "null" {
			if v {
				return "passed", ""
			}
			return "failed", ""
		}
	}
	if m.State == domain.Failed {
		source := ErrorSource(m.ErrorCategory)
		if source == "" {
			source = "verifier"
		}
		return "error", source
	}
	if s := m.AttemptScore(); s != nil && s.Status == "error" {
		return "error", "verifier"
	}
	if i.ErrorSource != "" {
		return "error", i.ErrorSource
	}
	if i.BinaryPassNotApplicable {
		return "unscored", "reward_mapping_unregistered"
	}
	if m.MissingReason != "" {
		return "unscored", m.MissingReason
	}
	return "unscored", "score_unavailable"
}

func ErrorSource(category string) string {
	switch category {
	case "agent_error":
		return "agent_runtime"
	case "execution_lost", "resource_error":
		return "platform"
	case "protocol_error", "collection_error":
		return "adapter"
	case "verifier_error":
		return "verifier"
	case "provider_error":
		return "provider"
	}
	return ""
}

func decimal(v string) (*big.Rat, bool) {
	if len(v) > 256 || !domain.DecimalPattern.MatchString(v) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(v)
	return r, ok
}
func exact(r *big.Rat) string {
	n, ok := r.FloatPrec()
	if !ok {
		n = 12
	}
	return r.FloatString(n)
}
func UnknownCost() Cost { return Cost{KnownUSD: "0", Coverage: "unknown", NTotal: 1} }

func ItemCost(i AssessmentItem) Cost {
	if i.LedgerCost != nil {
		return *i.LedgerCost
	}
	out := UnknownCost()
	var value, coverage string
	var known, unknown int64
	if json.Unmarshal(scalar(i.Metric("cost.known_usd")), &value) != nil {
		return out
	}
	if _, ok := decimal(value); !ok {
		return out
	}
	out.KnownUSD = value
	// A corrected amount must not borrow completeness from a different grade.
	amountGrade := i.Metric("cost.known_usd").GradeID
	for _, key := range []string{"cost.known_units", "cost.unknown_units", "cost.coverage_state"} {
		if i.Metric(key).GradeID != amountGrade {
			return out
		}
	}
	if raw := scalar(i.Metric("cost.known_units")); len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &known) != nil || known < 0 {
		return out
	}
	out.KnownUnits = known
	if raw := scalar(i.Metric("cost.unknown_units")); len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &unknown) == nil && unknown >= 0 {
		out.UnknownUnits = ptr(unknown)
	}
	_ = json.Unmarshal(scalar(i.Metric("cost.coverage_state")), &coverage)
	if coverage == "complete" && out.UnknownUnits != nil && *out.UnknownUnits == 0 {
		out.Coverage = "complete"
		out.NComplete = 1
	} else if coverage == "partial" && out.UnknownUnits != nil {
		out.Coverage = "partial"
	} else {
		out.UnknownUnits = nil
	}
	return out
}
func SumCosts(costs []Cost) Cost {
	out := Cost{KnownUSD: "0", UnknownUnits: ptr(int64(0)), Coverage: "complete"}
	sum := new(big.Rat)
	for _, c := range costs {
		out.NTotal += c.NTotal
		out.NComplete += c.NComplete
		out.KnownUnits += c.KnownUnits
		if v, ok := decimal(c.KnownUSD); ok {
			sum.Add(sum, v)
		} else {
			out.UnknownUnits = nil
		}
		if c.UnknownUnits == nil {
			out.UnknownUnits = nil
		} else if out.UnknownUnits != nil {
			*out.UnknownUnits += *c.UnknownUnits
		}
		if c.Coverage != "complete" {
			out.Coverage = "partial"
		}
	}
	out.KnownUSD = exact(sum)
	if out.UnknownUnits == nil {
		out.Coverage = "unknown"
	}
	return out
}

func distribution(values []float64, total int) Distribution {
	d := Distribution{NValid: len(values), NTotal: total, Unknown: total - len(values)}
	if len(values) == 0 {
		return d
	}
	sort.Float64s(values)
	percentile := func(p float64) *float64 {
		at := p * float64(len(values)-1)
		lo := int(at)
		hi := int(math.Ceil(at))
		return ptr(values[lo] + (values[hi]-values[lo])*(at-float64(lo)))
	}
	d.Min = ptr(values[0])
	d.Max = ptr(values[len(values)-1])
	d.P50 = percentile(.5)
	d.P95 = percentile(.95)
	return d
}
func number(v *domain.Score) (float64, bool) {
	if v == nil || v.Status != "valid" || v.ValueType != "number" {
		return 0, false
	}
	var n float64
	if json.Unmarshal(v.Value, &n) != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || string(v.Value) == "null" {
		return 0, false
	}
	return n, true
}

func Summarize(items []AssessmentItem, operations []Operation, p Protocol) Summary {
	s := Summary{N: len(items), Buckets: map[string]int{}, ErrorSources: map[string]int{}, Metrics: map[string]MetricAggregate{}, OtherCosts: map[string]Cost{}}
	for _, b := range []string{"passed", "failed", "error", "unscored", "pending", "cancelled", "intervened"} {
		s.Buckets[b] = 0
	}
	selected := []Cost{}
	keys := map[string]bool{}
	var binaryPlanned int
	var provisional bool
	for _, i := range items {
		b, reason := Bucket(i, p)
		s.Buckets[b]++
		if !i.BinaryPassNotApplicable {
			binaryPlanned++
			provisional = provisional || b == "pending"
		}
		if b == "error" {
			s.ErrorSources[reason]++
		}
		selected = append(selected, ItemCost(i))
		for _, m := range i.Metrics {
			if !strings.HasPrefix(m.Metric, "cost.") && m.Metric != "task.pass" {
				keys[m.Metric] = true
			}
		}
	}
	s.P = s.Buckets["passed"]
	s.F = s.Buckets["failed"]
	s.V = s.P + s.F
	if binaryPlanned == 0 && s.N > 0 {
		s.Planned = Rate{Reason: "not_applicable"}
		s.ProvisionalPlanned, s.Valid, s.Coverage = s.Planned, s.Planned, s.Planned
	} else {
		s.Planned = rate(s.P, binaryPlanned, provisional)
		s.ProvisionalPlanned = s.Planned
		if provisional {
			s.Planned.Value = nil
			s.Planned.Reason = "pending"
		}
		s.Valid = rate(s.P, s.V, provisional)
		s.Coverage = rate(s.V, binaryPlanned, provisional)
	}
	s.SelectedCost = SumCosts(selected)
	for key := range keys {
		values := []float64{}
		grouped := map[string][]float64{}
		totals := map[string]int{}
		m := MetricAggregate{Statuses: map[string]int{}, ByOutcome: map[string]Distribution{}}
		truth, valid := 0, 0
		for _, i := range items {
			b, _ := Bucket(i, p)
			totals[b]++
			selection := i.Metric(key)
			if len(selection.Scores) == 0 {
				m.Statuses["missing"]++
			}
			for _, score := range selection.Scores {
				m.Statuses[score.Status]++
				if score.ValueType == "boolean" && score.Status == "valid" {
					var yes bool
					if json.Unmarshal(score.Value, &yes) == nil && string(score.Value) != "null" {
						valid++
						if yes {
							truth++
						}
					}
				}
			}
			if n, ok := number(selection.AttemptScore()); ok {
				values = append(values, n)
				grouped[b] = append(grouped[b], n)
			}
		}
		m.Distribution = distribution(values, len(items))
		m.Micro = rate(truth, valid, provisional)
		for b, n := range totals {
			m.ByOutcome[b] = distribution(grouped[b], n)
		}
		s.Metrics[key] = m
	}
	costs := map[string][]Cost{"agent": {}, "deterministic_verification": {}, "model_judge": {}, "analysis": {}}
	for _, op := range operations {
		costs[op.Kind] = append(costs[op.Kind], op.Cost)
		s.OperationInProgress = s.OperationInProgress || op.InProgress
	}
	s.OperationCost = SumCosts(costs["agent"])
	for k, cs := range costs {
		if k != "agent" {
			s.OtherCosts[k] = SumCosts(cs)
		}
	}
	return s
}

func BuildReport(id string, provisional bool, m AssessmentManifest) (AssessmentReport, error) {
	raw, err := domain.CanonicalJSON(m)
	if err != nil {
		return AssessmentReport{}, err
	}
	r := AssessmentReport{ID: id, Provisional: provisional, ManifestSHA256: domain.SHA256(raw), Manifest: m, Summaries: map[string]Summary{}, Outcomes: map[string]Outcome{}, OperationCosts: map[string]Cost{}}
	operationCosts := map[string][]Cost{"agent": {}, "deterministic_verification": {}, "model_judge": {}, "analysis": {}}
	for _, o := range m.Operations {
		operationCosts[o.Kind] = append(operationCosts[o.Kind], o.Cost)
		r.OperationInProgress = r.OperationInProgress || o.InProgress
	}
	for kind, costs := range operationCosts {
		r.OperationCosts[kind] = SumCosts(costs)
	}
	byProfile := map[string][]AssessmentItem{}
	for _, i := range m.Items {
		byProfile[i.ProfileID] = append(byProfile[i.ProfileID], i)
		bucket, reason := Bucket(i, m.Protocol)
		r.Outcomes[i.SampleID] = Outcome{Bucket: bucket, Reason: reason}
	}
	for _, p := range m.ProfileIDs {
		ops := []Operation{}
		for _, o := range m.Operations {
			if o.ProfileID == p {
				ops = append(ops, o)
			}
		}
		summary := Summarize(byProfile[p], ops, m.Protocol)
		if m.RequestLedger {
			all := make([]Cost, 0, len(ops))
			for _, op := range ops {
				all = append(all, op.Cost)
			}
			summary.OperationCost = SumCosts(all)
		}
		if m.RepeatCount > 1 {
			summary.Repeats = summarizeRepeats(byProfile[p], m.Protocol, m.RepeatCount)
		}
		if m.RulesVersion == PerformanceVersion {
			summary.Performance = performanceMetrics(byProfile[p], summary)
		}
		r.Summaries[p] = summary
	}
	if len(m.ProfileIDs) == 2 {
		c := compare(m, byProfile, r.Summaries)
		r.Comparison = &c
	}
	return r, nil
}

func summarizeRepeats(items []AssessmentItem, protocol Protocol, planned int) *RepeatSummary {
	byCase := map[string][]AssessmentItem{}
	for _, item := range items {
		byCase[item.CaseRevision] = append(byCase[item.CaseRevision], item)
	}
	s := &RepeatSummary{Cases: []CaseRepeats{}, Classifications: map[string]int{"all_pass": 0, "all_fail": 0, "mixed": 0, "incomplete": 0}}
	for _, group := range byCase {
		s.Cases = append(s.Cases, reduceCaseRepeats(group, protocol, planned))
	}
	sort.Slice(s.Cases, func(i, j int) bool {
		if s.Cases[i].CaseID != s.Cases[j].CaseID {
			return s.Cases[i].CaseID < s.Cases[j].CaseID
		}
		return s.Cases[i].CaseRevision < s.Cases[j].CaseRevision
	})
	var passed, valid, total int
	var sum float64
	pending := false
	for _, c := range s.Cases {
		s.Classifications[c.Classification]++
		if c.Classification == "not_applicable" {
			continue
		}
		passed += c.PassCount
		valid += c.ValidRepeats
		total += c.PlannedRepeats
		pending = pending || c.ValidPassRate.Provisional
		if c.ValidPassRate.Value != nil {
			sum += *c.ValidPassRate.Value
			s.ValidCases++
		}
	}
	s.RunPassRate = rate(passed, valid, pending)
	s.Coverage = rate(valid, total, pending)
	if total == 0 && s.Classifications["not_applicable"] > 0 {
		s.RunPassRate = Rate{Reason: "not_applicable"}
		s.Coverage = s.RunPassRate
	}
	if s.ValidCases > 0 {
		s.CaseMeanPassRate = ptr(sum / float64(s.ValidCases))
	}
	return s
}

func reduceCaseRepeats(items []AssessmentItem, protocol Protocol, planned int) CaseRepeats {
	c := CaseRepeats{CaseID: items[0].CaseID, CaseRevision: items[0].CaseRevision, PlannedRepeats: planned}
	var independent []AssessmentItem
	pending := false
	for _, item := range items {
		// An assisted result or a hand-selected retry is still part of the
		// assessment, but cannot replace the original independent draw.
		if len(item.Interventions) > 0 || item.Ordinal != 1 {
			continue
		}
		independent = append(independent, item)
		bucket, _ := Bucket(item, protocol)
		if bucket == "pending" {
			pending = true
			continue
		}
		if item.Metric("task.pass").State != domain.Succeeded {
			continue
		}
		switch bucket {
		case "passed":
			c.PassCount++
		case "failed":
			c.FailCount++
		}
	}
	c.ValidRepeats = c.PassCount + c.FailCount
	c.ValidPassRate = rate(c.PassCount, c.ValidRepeats, pending)
	switch {
	case items[0].BinaryPassNotApplicable:
		c.Classification = "not_applicable"
		c.ValidPassRate = Rate{Reason: "not_applicable"}
	case c.ValidRepeats != planned:
		c.Classification = "incomplete"
	case c.PassCount == planned:
		c.Classification = "all_pass"
	case c.FailCount == planned:
		c.Classification = "all_fail"
	default:
		c.Classification = "mixed"
	}
	c.LatencyMS = repeatRange(independent, "latency.end_to_end_ms")
	c.CostUSD = repeatRange(independent, "cost.known_usd")
	return c
}

func repeatRange(items []AssessmentItem, metric string) RepeatRange {
	var lo, hi *big.Rat
	var r RepeatRange
	for _, item := range items {
		value, reason := comparableValue(item, metric)
		if reason != "" {
			continue
		}
		r.NValid++
		if lo == nil || value.Cmp(lo) < 0 {
			lo = value
		}
		if hi == nil || value.Cmp(hi) > 0 {
			hi = value
		}
	}
	if r.NValid > 0 {
		r.Min, r.Max = ptr(exact(lo)), ptr(exact(hi))
	}
	return r
}

type pairKey struct {
	caseRevision string
	repeatIndex  int
}

func compare(m AssessmentManifest, groups map[string][]AssessmentItem, summaries map[string]Summary) Comparison {
	bID, cID := m.ProfileIDs[0], m.ProfileIDs[1]
	c := Comparison{BaselineProfileID: bID, CandidateProfileID: cID, Compatible: true, Reasons: []string{}, Variables: m.Protocol.ComparisonVariables, Transitions: map[string]int{"pass_to_fail": 0, "fail_to_pass": 0, "pass_to_pass": 0, "fail_to_fail": 0, "unpaired": 0}, Pairs: []Pair{}, Deltas: map[string]PairedDelta{}}
	left, right := map[pairKey]AssessmentItem{}, map[pairKey]AssessmentItem{}
	keys := map[pairKey]bool{}
	reasons := map[string]bool{}
	for _, i := range groups[bID] {
		key := pairKey{i.CaseRevision, i.RepeatIndex}
		left[key] = i
		keys[key] = true
	}
	for _, i := range groups[cID] {
		key := pairKey{i.CaseRevision, i.RepeatIndex}
		right[key] = i
		keys[key] = true
	}
	ordered := make([]pairKey, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].caseRevision != ordered[j].caseRevision {
			return ordered[i].caseRevision < ordered[j].caseRevision
		}
		return ordered[i].repeatIndex < ordered[j].repeatIndex
	})
	variables := map[string]bool{}
	for _, v := range m.Protocol.ComparisonVariables {
		variables[v] = true
	}
	for _, key := range ordered {
		b, bok := left[key]
		a, aok := right[key]
		i := b
		if !bok {
			i = a
		}
		p := Pair{CaseID: i.CaseID, CaseRevision: i.CaseRevision, RepeatIndex: i.RepeatIndex, BaselineSampleID: b.SampleID, CandidateSampleID: a.SampleID, Transition: "unpaired"}
		if !bok || !aok {
			p.Reason = "planned_member_missing"
			reasons["case_revision_or_membership"] = true
		} else {
			for condition, v := range b.Conditions {
				if a.Conditions[condition] != v && !variables[condition] {
					reasons[condition] = true
				}
			}
			for condition, v := range a.Conditions {
				if b.Conditions[condition] != v && !variables[condition] {
					reasons[condition] = true
				}
			}
			if b.Ordinal != a.Ordinal || (b.ReplacementReason != "") != (a.ReplacementReason != "") {
				reasons["attempt_selection"] = true
			}
			for _, bm := range b.Metrics {
				am := a.Metric(bm.Metric)
				if (bm.Reason != "") != (am.Reason != "") {
					reasons["grade_selection:"+bm.Metric] = true
				}
				if bm.GradeID != "" && am.GradeID != "" && (bm.Ordinal != am.Ordinal || (bm.GradeID == bm.DefaultGradeID) != (am.GradeID == am.DefaultGradeID)) {
					reasons["grade_selection:"+bm.Metric] = true
				}
				if bm.EvaluatorSHA256 != "" && am.EvaluatorSHA256 != "" && bm.EvaluatorSHA256 != am.EvaluatorSHA256 {
					reasons["evaluator:"+bm.Metric] = true
				}
				bs, as := bm.AttemptScore(), am.AttemptScore()
				if bs != nil && as != nil && (bs.MetricVersion != as.MetricVersion || bs.Source != as.Source || bs.ProducerRevision != as.ProducerRevision) {
					reasons["metric_version_or_source:"+bm.Metric] = true
				}
			}
			bb, _ := Bucket(b, m.Protocol)
			ab, _ := Bucket(a, m.Protocol)
			if domain.OneOf(bb, "passed", "failed") && domain.OneOf(ab, "passed", "failed") {
				c.PairedValid++
				p.Transition = map[string]string{"passed": "pass", "failed": "fail"}[bb] + "_to_" + map[string]string{"passed": "pass", "failed": "fail"}[ab]
			} else {
				p.Reason = "baseline_" + bb + "/candidate_" + ab
			}
		}
		c.Transitions[p.Transition]++
		c.Pairs = append(c.Pairs, p)
	}
	for reason := range reasons {
		c.Reasons = append(c.Reasons, reason)
	}
	sort.Strings(c.Reasons)
	c.Compatible = len(c.Reasons) == 0
	if !c.Compatible {
		// Incompatible configurations remain side-by-side. Do not present their
		// observed score differences as improvements/regressions.
		c.PairedValid = 0
		for k := range c.Transitions {
			c.Transitions[k] = 0
		}
		c.Transitions["unpaired"] = len(c.Pairs)
		for j := range c.Pairs {
			c.Pairs[j].Transition = "unpaired"
			if c.Pairs[j].Reason == "" {
				c.Pairs[j].Reason = "incompatible_configuration"
			}
		}
	}
	if c.Compatible {
		b, a := summaries[bID], summaries[cID]
		if b.Planned.Value != nil && a.Planned.Value != nil {
			c.PlannedDeltaPP = ptr((*a.Planned.Value - *b.Planned.Value) * 100)
		}
		if b.Valid.Value != nil && a.Valid.Value != nil && !b.Valid.Provisional && !a.Valid.Provisional {
			c.ValidDeltaPP = ptr((*a.Valid.Value - *b.Valid.Value) * 100)
		}
	}
	metrics := []string{"cost.known_usd", "latency.queue_ms", "latency.setup_ms", "latency.agent_ms", "latency.verifier_ms", "latency.end_to_end_ms"}
	for _, metric := range metrics {
		c.Deltas[metric] = pairedDelta(ordered, left, right, metric, c.Compatible)
	}
	return c
}

func comparableValue(i AssessmentItem, metric string) (*big.Rat, string) {
	if i.AttemptID == "" {
		return nil, "member_missing"
	}
	if !i.State.Terminal() || !i.Stopped {
		return nil, "execution_unfinished"
	}
	m := i.Metric(metric)
	if !m.State.Terminal() || !m.Stopped {
		return nil, "grading_unfinished"
	}
	if metric == "cost.known_usd" {
		c := ItemCost(i)
		if c.Coverage != "complete" {
			return nil, "cost_incomplete"
		}
		v, _ := decimal(c.KnownUSD)
		return v, ""
	}
	v := m.AttemptScore()
	if _, ok := number(v); !ok {
		return nil, "metric_unavailable"
	}
	r, ok := new(big.Rat).SetString(string(v.Value))
	if !ok {
		return nil, "metric_unavailable"
	}
	return r, ""
}
func pairedDelta(keys []pairKey, left, right map[pairKey]AssessmentItem, metric string, compatible bool) PairedDelta {
	d := PairedDelta{NTotal: len(keys), Unpaired: map[string]int{}}
	b, a := new(big.Rat), new(big.Rat)
	for _, key := range keys {
		bv, br := comparableValue(left[key], metric)
		av, ar := comparableValue(right[key], metric)
		if !compatible {
			d.Unpaired["incompatible_configuration"]++
			continue
		}
		if br != "" || ar != "" {
			d.Unpaired["baseline_"+br+"/candidate_"+ar]++
			continue
		}
		d.NValid++
		b.Add(b, bv)
		a.Add(a, av)
	}
	d.Coverage = rate(d.NValid, d.NTotal, false)
	if d.NValid == 0 {
		d.Reason = "no_comparable_pairs"
		return d
	}
	n := big.NewRat(int64(d.NValid), 1)
	d.BaselineMean = ptr(exact(new(big.Rat).Quo(b, n)))
	d.CandidateMean = ptr(exact(new(big.Rat).Quo(a, n)))
	diff := new(big.Rat).Sub(a, b)
	d.MeanDelta = ptr(exact(new(big.Rat).Quo(diff, n)))
	if b.Sign() == 0 {
		d.Reason = "zero_baseline"
	} else {
		d.RelativeChange = ptr(exact(new(big.Rat).Quo(diff, b)))
	}
	return d
}
