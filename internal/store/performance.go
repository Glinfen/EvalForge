package store

import (
	"context"
	"errors"
	"time"

	"agentcontrolplane/internal/evaluation"
	"github.com/jackc/pgx/v5"
)

func (s *Store) Performance(ctx context.Context, id string, cut time.Time) (*evaluation.AttemptPerformance, error) {
	p := &evaluation.AttemptPerformance{Stages: map[string]int64{}, RequestSource: "unobserved"}
	var queue, end *int64
	var metered, closed bool
	err := s.db.QueryRow(ctx, `SELECT (extract(epoch FROM (x.launch_requested_at-a.created_at))*1000)::bigint,
	(extract(epoch FROM (x.resources_stopped_at-a.created_at))*1000)::bigint,
	x.resources_stopped_at IS NOT NULL AND x.resources_stopped_at<=$2,
	u.owner_id IS NOT NULL,coalesce(u.route->'tariff'->>'revision','')
	FROM attempts a JOIN execution_sessions x ON x.owner_kind='attempt' AND x.owner_id=a.id
	LEFT JOIN usage_sessions u ON u.owner_kind=x.owner_kind AND u.owner_id=x.owner_id AND u.created_at<=$2 WHERE a.id=$1`, id, cut).Scan(&queue, &end, &closed, &metered, &p.PriceRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if queue != nil && *queue >= 0 {
		p.Stages["latency.queue_ms"] = *queue
	}
	if closed && end != nil && *end >= 0 {
		p.Stages["latency.end_to_end_ms"] = *end
	}
	if !metered {
		var h HistoricalUsage
		err = s.db.QueryRow(ctx, `SELECT evidence FROM usage_history WHERE attempt_id=$1 AND imported_at<=$2`+historyOrder, id, cut).Scan(&h)
		if errors.Is(err, pgx.ErrNoRows) {
			return p, nil
		}
		if err != nil {
			return nil, err
		}
		p.RequestSource = "historical_native"
		p.PriceRevision = h.PriceRevision
		for _, l := range h.Physical {
			p.Requests = append(p.Requests, evaluation.RequestObservation{ID: l.ID, SHA256: l.SHA, Input: l.Tokens.Input, Output: l.Tokens.Output, Cached: l.Tokens.Cached})
		}
		return p, nil
	}
	p.RequestSource = "meter"
	p.RequestPopulationComplete = closed
	rows, err := s.db.Query(ctx, `SELECT r.id,r.retry_ordinal,coalesce(v.revision,0),coalesce(v.fingerprint,''),v.evidence,
	EXISTS(SELECT 1 FROM usage_revisions c WHERE c.request_id=r.id AND c.state='conflict' AND c.observed_at<=$2)
	FROM usage_requests r LEFT JOIN LATERAL(SELECT revision,fingerprint,evidence FROM usage_revisions WHERE request_id=r.id AND evidence->>'source'='native' AND observed_at<=$2 ORDER BY revision DESC LIMIT 1)v ON true
	WHERE r.owner_kind='attempt' AND r.owner_id=$1 AND r.started_at<=$2 ORDER BY r.started_at,r.id`, id, cut)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r evaluation.RequestObservation
		var e *UsageEvidence
		var conflict bool
		if err = rows.Scan(&r.ID, &r.Retry, &r.Revision, &r.SHA256, &e, &conflict); err != nil {
			return nil, err
		}
		if e != nil {
			if !conflict {
				r.Input, r.Cached, r.Output = e.Counters.Input, e.Counters.Cached, e.Counters.Output
				r.Reasoning, r.CacheWrite = e.Counters.Reasoning, e.Counters.CacheWrite
			}
			r.RequestMS, r.FirstDeltaMS, r.Outcome = e.RequestMS, e.FirstDeltaMS, e.Outcome
			if r.Outcome == "" {
				switch {
				case e.HTTP >= 400 || e.Transport == "rejected" || e.Transport == "interrupted":
					r.Outcome = "error"
				case e.Transport == "completed" && e.HTTP >= 200 && e.HTTP < 300 && e.Response != "":
					r.Outcome = "success"
				}
			}
		}
		p.Requests = append(p.Requests, r)
	}
	return p, rows.Err()
}

func (s *Store) VerifierArtifactID(ctx context.Context, kind, id string) (string, error) {
	var a string
	err := s.db.QueryRow(ctx, `SELECT id FROM artifacts WHERE owner_kind=$1 AND owner_id=$2 AND role='verifier_record' AND state='published' ORDER BY id LIMIT 1`, kind, id).Scan(&a)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return a, err
}
