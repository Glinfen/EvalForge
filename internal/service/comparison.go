package service

import (
	"context"
	"errors"
	"math/big"
	"regexp"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
)

type BatchSummary struct {
	Total               int      `json:"total"`
	Pending             int      `json:"pending"`
	Passed              int      `json:"passed"`
	Failed              int      `json:"failed"`
	Error               int      `json:"error"`
	NotRun              int      `json:"not_run"`
	PassRate            *float64 `json:"pass_rate" doc:"Final passed / total planned cases; null while pending"`
	PassRateDenominator int      `json:"pass_rate_denominator"`
	AverageDurationMS   *float64 `json:"average_duration_ms"`
	DurationSamples     int      `json:"duration_samples"`
	KnownCostUSD        string   `json:"known_cost_usd" doc:"Exact sum of reported known costs, not an all-in total"`
	KnownCostSamples    int      `json:"known_cost_samples"`
	UnknownCostSamples  int      `json:"unknown_cost_samples" doc:"Includes pending and unreported planned cases"`
}

// Accept decimal/scientific notation, with bounded input before big.Rat parses
// exponents. Rational strings such as 1/3 are not USD decimal measurements.
var decimalCost = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]{1,3})?$`)

func summarizeBatch(items []BatchCase) (string, BatchSummary, error) {
	s := BatchSummary{Total: len(items), PassRateDenominator: len(items), KnownCostUSD: "0"}
	state, cancelled := "completed", 0
	cost := new(big.Rat)
	duration := float64(0)
	for _, item := range items {
		if !item.State.Terminal() {
			s.Pending++
			s.UnknownCostSamples++
			continue
		}
		if item.State == domain.Cancelled {
			cancelled++
		}
		switch item.Verdict {
		case domain.Passed:
			s.Passed++
		case domain.TestFailed:
			s.Failed++
		case domain.Error:
			s.Error++
		case domain.NotRun:
			s.NotRun++
		default:
			return "", s, errors.New("invalid batch verdict")
		}
		if item.DurationMS != nil && *item.DurationMS >= 0 {
			duration += float64(*item.DurationMS)
			s.DurationSamples++
		}
		if item.CostUSD == nil || item.CostStatus == "unknown" {
			s.UnknownCostSamples++
		} else {
			value := *item.CostUSD
			if len(value) > 256 || !decimalCost.MatchString(value) {
				return "", s, errors.New("invalid decimal cost")
			}
			r, ok := new(big.Rat).SetString(value)
			if !ok || r.Sign() < 0 {
				return "", s, errors.New("invalid decimal cost")
			}
			cost.Add(cost, r)
			s.KnownCostSamples++
		}
	}
	if s.Pending > 0 {
		state = "running"
	} else if len(items) > 0 {
		rate := float64(s.Passed) / float64(len(items))
		s.PassRate = &rate
		if cancelled == len(items) {
			state = "cancelled"
		}
	}
	if s.DurationSamples > 0 {
		mean := duration / float64(s.DurationSamples)
		s.AverageDurationMS = &mean
	}
	precision, exact := cost.FloatPrec()
	if !exact {
		return "", s, errors.New("non-decimal cost")
	}
	s.KnownCostUSD = cost.FloatString(precision)
	return state, s, nil
}

type CaseComparison struct {
	CaseID     string    `json:"case_id"`
	Baseline   BatchCase `json:"baseline"`
	Candidate  BatchCase `json:"candidate"`
	Transition string    `json:"transition" enum:"pending,unchanged,pass_to_fail,fail_to_pass,changed"`
}
type BatchComparison struct {
	BaselineID    string           `json:"baseline_id"`
	CandidateID   string           `json:"candidate_id"`
	SourceKind    string           `json:"source_kind"`
	Complete      bool             `json:"complete"`
	Baseline      BatchSummary     `json:"baseline"`
	Candidate     BatchSummary     `json:"candidate"`
	PassRateDelta *float64         `json:"pass_rate_delta"`
	PassToFail    []string         `json:"pass_to_fail"`
	FailToPass    []string         `json:"fail_to_pass"`
	Cases         []CaseComparison `json:"cases"`
}

func (s *Service) CompareBatches(ctx context.Context, candidateID, baselineID string) (BatchComparison, error) {
	var err error
	if candidateID, err = normalizeID(candidateID); err != nil {
		return BatchComparison{}, err
	}
	if baselineID, err = normalizeID(baselineID); err != nil {
		return BatchComparison{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return BatchComparison{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	candidate, err := readBatch(ctx, st, candidateID)
	if err != nil {
		return BatchComparison{}, translate(err)
	}
	baseline, err := readBatch(ctx, st, baselineID)
	if err != nil {
		return BatchComparison{}, translate(err)
	}
	return compareBatches(candidate, baseline)
}

func compareBatches(candidate, baseline BatchView) (BatchComparison, error) {
	bad := func() (BatchComparison, error) {
		return BatchComparison{}, problem(409, "incompatible_batches", "batches require identical dataset fingerprints, case sets and source_kind")
	}
	if candidate.ManifestSHA256 != baseline.ManifestSHA256 || candidate.SourceSHA256 != baseline.SourceSHA256 || candidate.SourceKind != baseline.SourceKind || len(candidate.Items) != len(baseline.Items) {
		return bad()
	}
	byCase := map[string]BatchCase{}
	for _, item := range baseline.Items {
		byCase[item.CaseID] = item
	}
	out := BatchComparison{BaselineID: baseline.ID, CandidateID: candidate.ID, SourceKind: candidate.SourceKind, Complete: candidate.Summary.Pending == 0 && baseline.Summary.Pending == 0, Baseline: baseline.Summary, Candidate: candidate.Summary, PassToFail: []string{}, FailToPass: []string{}, Cases: []CaseComparison{}}
	for _, c := range candidate.Items {
		b, ok := byCase[c.CaseID]
		if !ok {
			return bad()
		}
		transition := "changed"
		switch {
		case !b.State.Terminal() || !c.State.Terminal():
			transition = "pending"
		case b.Verdict == domain.Passed && c.Verdict == domain.TestFailed:
			transition = "pass_to_fail"
			out.PassToFail = append(out.PassToFail, c.CaseID)
		case b.Verdict == domain.TestFailed && c.Verdict == domain.Passed:
			transition = "fail_to_pass"
			out.FailToPass = append(out.FailToPass, c.CaseID)
		case b.Verdict == c.Verdict && b.State == c.State:
			transition = "unchanged"
		}
		out.Cases = append(out.Cases, CaseComparison{CaseID: c.CaseID, Baseline: b, Candidate: c, Transition: transition})
	}
	if out.Complete && baseline.Summary.PassRate != nil && candidate.Summary.PassRate != nil {
		delta := *candidate.Summary.PassRate - *baseline.Summary.PassRate
		out.PassRateDelta = &delta
	}
	return out, nil
}
