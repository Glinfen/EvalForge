package analysis

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
)

func TestHistoricalSWE30SharedCoverage(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/v05/swe30.json")
	if err != nil {
		t.Fatal(err)
	}
	var gold struct {
		Cases []struct {
			Case             string `json:"case_id"`
			Codex, Patchloop *int
		}
	}
	if json.Unmarshal(raw, &gold) != nil || len(gold.Cases) != 30 {
		t.Fatal("invalid golden input")
	}
	m := evaluation.AssessmentManifest{ProfileIDs: []string{"codex", "patchloop"}, RulesVersion: evaluation.PerformanceVersion}
	for _, row := range gold.Cases {
		for _, p := range m.ProfileIDs {
			reward := row.Codex
			if p == "patchloop" {
				reward = row.Patchloop
			}
			i := evaluation.AssessmentItem{CaseID: row.Case, CaseRevision: row.Case, ProfileID: p, SampleID: p + "-" + row.Case, AttemptID: p + "-" + row.Case, RepeatIndex: 1, Stopped: true, NormalCompletion: true, State: domain.Succeeded, Conditions: map[string]string{"agent": p}}
			if reward != nil {
				val, _ := json.Marshal(*reward == 1)
				i.Metrics = []evaluation.MetricSelection{{Metric: "task.pass", Scores: []domain.Score{{TargetKind: "attempt", Value: val, ValueType: "boolean", Source: "verifier", Status: "valid"}}}}
			} else {
				i.ErrorSource = "platform"
			}
			m.Items = append(m.Items, i)
		}
	}
	r, err := evaluation.BuildReport("archived", false, m)
	if err != nil {
		t.Fatal(err)
	}
	if r.Summaries["codex"].P != 14 || r.Summaries["codex"].V != 30 || r.Summaries["patchloop"].P != 13 || r.Summaries["patchloop"].V != 28 {
		t.Fatal("full denominators")
	}
	found := false
	for _, f := range SummaryFacts(r) {
		if f.Label == "paired_pass" {
			var v struct {
				Compatible bool
				Pairs      int `json:"valid_pairs"`
				Baseline   int `json:"baseline_pass"`
				Candidate  int `json:"candidate_pass"`
			}
			if json.Unmarshal([]byte(f.Value), &v) != nil || v.Compatible || v.Pairs != 28 || v.Baseline != 13 || v.Candidate != 13 {
				t.Fatal(f.Value)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("missing intersection")
	}
	selected, err := Select(r, []string{"patchloop-kubernetes-sigs__kueue-11559"})
	if err != nil || selected.Summaries["patchloop"].N != 1 || selected.Summaries["patchloop"].V != 0 {
		t.Fatal("restricted sample denominator", err)
	}
	if _, err = Select(r, []string{"foreign"}); err == nil {
		t.Fatal("foreign sample accepted")
	}
}

func TestReportRejectsUnboundClaims(t *testing.T) {
	f := Fact{Kind: "node", Attempt: "attempt-a", Trace: "rev", Node: "node", Value: "observed"}.Bind("sealed\nmanifest")
	b, _ := json.Marshal(f)
	b = append(b, '\n')
	h := domain.SHA256(b)
	d := Draft{BundleSHA: h, Findings: []Finding{{Status: "observed", Text: "阶段结果为 {{" + f.ID + "}}", Next: "查看执行回执", Citations: []string{f.ID}}}}
	verify := func(name string, v Draft, data []byte, id string, ok bool) {
		t.Helper()
		_, err := Verify(v, bytes.NewReader(data), h, id, "manifest", "cut")
		if (err == nil) != ok {
			t.Fatalf("%s: %v", name, err)
		}
	}
	verify("sealed match", d, b, "sealed", true)
	verify("foreign assessment", d, b, "different", false)
	verify("altered evidence", d, append(bytes.Clone(b), ' '), "sealed", false)
	for _, txt := range []string{"通过率为 99%", "通过九成", "外部数字 {{f_000000000000000000000000}}", "Bearer sk-not-public-key-1234"} {
		v := d
		v.Findings = append([]Finding(nil), d.Findings...)
		v.Findings[0].Text = txt
		verify(txt, v, b, "sealed", false)
	}
	v := d
	v.Cases = []CaseAnalysis{{Attempt: "different", Summary: "需要再核对", Citations: []string{f.ID}, Checks: map[string]RubricCheck{"reward_hacking": {"not_applicable", "证据不足"}, "task_specification": {"not_applicable", "证据不足"}}}}
	verify("foreign trial", v, b, "sealed", false)
}
