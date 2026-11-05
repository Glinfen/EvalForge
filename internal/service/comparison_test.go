package service

import (
	"errors"
	"math"
	"testing"

	"agentcontrolplane/internal/domain"
)

func valuePtr[T any](v T) *T { return &v }

func TestBatchSummaryUsesPlannedDenominatorAndExactCosts(t *testing.T) {
	items := []BatchCase{
		{CaseID: "pass", State: domain.Succeeded, Verdict: domain.Passed, DurationMS: valuePtr(int64(100)), CostUSD: valuePtr("0.1"), CostStatus: "estimated"},
		{CaseID: "fail", State: domain.Succeeded, Verdict: domain.TestFailed, DurationMS: valuePtr(int64(200)), CostUSD: valuePtr("0.2"), CostStatus: "legacy"},
		{CaseID: "error", State: domain.Failed, Verdict: domain.Error, CostStatus: "unknown"},
		{CaseID: "not-run", State: domain.Failed, Verdict: domain.NotRun, DurationMS: valuePtr(int64(30)), CostUSD: valuePtr("1E-8"), CostStatus: "estimated"},
		{CaseID: "cancel", State: domain.Cancelled, Verdict: domain.NotRun, CostStatus: "unknown"},
		{CaseID: "pending", State: domain.Running, Verdict: domain.NotRun, CostStatus: "unknown"},
	}
	state, s, err := summarizeBatch(items)
	if err != nil || state != "running" || s.Total != 6 || s.Pending != 1 || s.Passed != 1 || s.Failed != 1 || s.Error != 1 || s.NotRun != 2 || s.PassRate != nil || s.PassRateDenominator != 6 {
		t.Fatalf("invalid unfinished summary: %s %+v %v", state, s, err)
	}
	if s.KnownCostUSD != "0.30000001" || s.KnownCostSamples != 3 || s.UnknownCostSamples != 3 || s.DurationSamples != 3 || s.AverageDurationMS == nil || *s.AverageDurationMS != 110 {
		t.Fatalf("invalid measurements: %+v", s)
	}
	items[5] = BatchCase{State: domain.Succeeded, Verdict: domain.Passed, DurationMS: valuePtr(int64(0)), CostUSD: valuePtr("0"), CostStatus: "estimated"}
	state, s, err = summarizeBatch(items)
	if err != nil || state != "completed" || s.PassRate == nil || math.Abs(*s.PassRate-2.0/6) > 1e-10 || s.DurationSamples != 4 || *s.AverageDurationMS != 82.5 || s.KnownCostSamples != 4 || s.UnknownCostSamples != 2 {
		t.Fatalf("invalid completed summary: %+v %v", s, err)
	}
	state, s, err = summarizeBatch([]BatchCase{items[4], items[4]})
	if err != nil || state != "cancelled" || s.NotRun != 2 || s.PassRate == nil || *s.PassRate != 0 || s.AverageDurationMS != nil || s.UnknownCostSamples != 2 {
		t.Fatalf("invalid cancelled summary: %+v", s)
	}
}

func TestBatchComparisonAlignmentAndCompatibility(t *testing.T) {
	baseline := BatchView{Batch: domain.Batch{ID: "base"}, ManifestSHA256: "manifest", SourceSHA256: "source", SourceKind: "fake", Items: []BatchCase{
		{CaseID: "a", State: domain.Succeeded, Verdict: domain.Passed},
		{CaseID: "b", State: domain.Succeeded, Verdict: domain.TestFailed},
		{CaseID: "c", State: domain.Failed, Verdict: domain.Error},
	}}
	candidate := baseline
	candidate.ID = "candidate"
	candidate.Items = []BatchCase{{CaseID: "b", State: domain.Succeeded, Verdict: domain.Passed}, {CaseID: "c", State: domain.Running, Verdict: domain.NotRun}, {CaseID: "a", State: domain.Succeeded, Verdict: domain.TestFailed}}
	baseline.State, baseline.Summary, _ = summarizeBatch(baseline.Items)
	candidate.State, candidate.Summary, _ = summarizeBatch(candidate.Items)
	out, err := compareBatches(candidate, baseline)
	if err != nil || out.Complete || out.PassRateDelta != nil || len(out.PassToFail) != 1 || out.PassToFail[0] != "a" || len(out.FailToPass) != 1 || out.FailToPass[0] != "b" || out.Cases[1].Transition != "pending" {
		t.Fatalf("invalid alignment: %+v %v", out, err)
	}
	for _, kind := range []string{"manifest", "source", "kind", "case-set", "case-count"} {
		t.Run(kind, func(t *testing.T) {
			bad := candidate
			switch kind {
			case "manifest":
				bad.ManifestSHA256 = "other"
			case "source":
				bad.SourceSHA256 = "other"
			case "kind":
				bad.SourceKind = "real"
			case "case-set":
				bad.Items = append([]BatchCase{}, candidate.Items...)
				bad.Items[0].CaseID = "other"
			case "case-count":
				bad.Items = candidate.Items[:1]
			}
			_, err := compareBatches(bad, baseline)
			var app *Error
			if !errors.As(err, &app) || app.Status != 409 || app.Code != "incompatible_batches" {
				t.Fatal(err)
			}
		})
	}
}
