package service

import (
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/store"
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
)

func (s *Service) nativeAggregates(ctx context.Context, st *store.Store, m *evaluation.AssessmentManifest, datasetID string) error {
	source, revision, version, configs, err := st.DatasetMetricSource(ctx, datasetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(configs) == 0 {
		return nil
	}
	m.HarborMetrics = map[string]evaluation.HarborMetricSet{}
	for _, id := range m.ProfileIDs {
		out := evaluation.HarborMetricSet{Source: source, Revision: revision, HarborVersion: version, Config: configs, Metrics: []evaluation.HarborMetricResult{}}
		rewards := []map[string]json.RawMessage{}
		for _, item := range m.Items {
			if item.ProfileID != id {
				continue
			}
			var reward map[string]json.RawMessage
			if item.Performance != nil {
				reward = item.Performance.Rewards
			}
			if len(reward) > 0 {
				out.Valid++
			}
			rewards = append(rewards, reward)
		}
		out.Total = len(rewards)
		status, reason := "missing", "no_observed_rewards"
		if out.Valid > 0 {
			status, reason = "error", "harbor_metric_worker_unavailable"
			if s.HarborBridge != nil && s.HarborImage != "" && version == "0.25.0" {
				err = s.HarborBridge(ctx, map[string]any{"action": "metrics", "metrics": configs, "rewards": rewards}, &out.Metrics)
				if err == nil && len(out.Metrics) == len(configs) {
					m.HarborMetrics[id] = out
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		out.Metrics = nil
		for _, cfg := range configs {
			var c struct {
				Type string `json:"type"`
			}
			if err = json.Unmarshal(cfg, &c); err != nil {
				return err
			}
			out.Metrics = append(out.Metrics, evaluation.HarborMetricResult{Type: c.Type, Status: status, Reason: reason})
		}
		m.HarborMetrics[id] = out
	}
	return nil
}
