package store

import (
	"context"
	"encoding/json"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"errors"
	"github.com/jackc/pgx/v5"
)

type HistoricalUsage struct {
	Gaps          []string         `json:"evidence_gaps,omitempty"`
	Observed      int              `json:"observed_requests"`
	Physical      []HistoricalLine `json:"physical_evidence,omitempty"`
	AttemptID     string           `json:"attempt_id"`
	Case          string           `json:"case_id"`
	Agent         string           `json:"agent"`
	GradeSHA      string           `json:"initial_grade_sha256"`
	ArtifactSHA   string           `json:"atif_sha256,omitempty"`
	RolloutSHA    string           `json:"rollout_sha256,omitempty"`
	Scope         string           `json:"usage_scope,omitempty"`
	Reason        string           `json:"reason"`
	Disposition   string           `json:"score_disposition,omitempty"`
	ReplaySHA     string           `json:"replay_sha256,omitempty"`
	Tokens        Counters         `json:"native_tokens"`
	PriceRevision string           `json:"price_revision,omitempty"`
	Amount        *string          `json:"known_usd,omitempty"`
}
type HistoricalLine struct {
	ID      string   `json:"native_id"`
	Logical string   `json:"logical_request_id,omitempty"`
	SHA     string   `json:"source_sha256"`
	Tokens  Counters `json:"tokens"`
	USD     *string  `json:"estimated_usd,omitempty"`
}
type UsageSummary struct {
	Metered     bool             `json:"metered"`
	OwnerClosed bool             `json:"owner_closed"`
	Total       *int64           `json:"total_requests"`
	Estimated   int64            `json:"estimated"`
	Billed      int64            `json:"provider_billed"`
	NoCharge    int64            `json:"no_charge"`
	Pending     int64            `json:"pending"`
	Unknown     int64            `json:"unverifiable"`
	Oldest      *time.Time       `json:"oldest_unresolved_at"`
	Cost        evaluation.Cost  `json:"cost"`
	History     *HistoricalUsage `json:"historical_evidence,omitempty"`
}

// Prioritize an invoice over an estimate and a positive receipt over a crash marker.
const usageCurrent = ` FROM usage_requests r LEFT JOIN LATERAL
 (SELECT v.* FROM usage_revisions v WHERE v.request_id=r.id AND v.observed_at<=$3
 ORDER BY CASE v.state WHEN 'conflict' THEN 4 WHEN 'provider_billed' THEN 3 WHEN 'no_charge' THEN 3 WHEN 'estimated' THEN 2 WHEN 'unknown' THEN 1 ELSE 0 END DESC,v.revision DESC LIMIT 1) v ON true
 WHERE r.owner_kind=$1 AND r.owner_id=$2 AND r.started_at<=$3`

// A later scan may omit the historical tariff or lose access to an artifact.
// Keep the richest verified snapshot visible at the requested cutoff.
const historyOrder = ` ORDER BY (evidence ? 'known_usd') DESC,(evidence->>'observed_requests')::int DESC,
 jsonb_array_length(coalesce(evidence->'evidence_gaps','[]'::jsonb)),(evidence ? 'price_revision') DESC,
 imported_at DESC,fingerprint DESC LIMIT 1`

func (s *Store) UsageSummary(ctx context.Context, owner domain.Owner, cut time.Time) (v UsageSummary, err error) {
	return s.meterSummary(ctx, MeterOwner(owner), cut)
}
func (s *Store) meterSummary(ctx context.Context, owner MeterOwner, cut time.Time) (v UsageSummary, err error) {
	v.Cost = evaluation.UnknownCost()
	err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_sessions s WHERE s.owner_kind=$1 AND s.owner_id=$2 AND s.created_at<=$3),
	EXISTS(SELECT 1 FROM metering_owners x WHERE x.owner_kind=$1 AND x.owner_id=$2 AND x.resources_stopped_at<=$3)`, owner.Kind, owner.ID, cut).Scan(&v.Metered, &v.OwnerClosed)
	if err != nil {
		return
	}
	if !v.Metered {
		if owner.Kind != "attempt" {
			return
		}
		var h HistoricalUsage
		err = s.db.QueryRow(ctx, `SELECT evidence-'physical_evidence' FROM usage_history WHERE attempt_id=$1 AND imported_at<=$2`+historyOrder, owner.ID, cut).Scan(&h)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
			return
		}
		if err != nil {
			return
		}
		v.History = &h
		if h.Amount != nil {
			v.Cost.KnownUSD = *h.Amount
			v.Cost.KnownUnits = 1
		}
		return
	}
	var count int64
	err = s.db.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE state='estimated'),count(*) FILTER(WHERE state='provider_billed'),count(*) FILTER(WHERE state='no_charge'),count(*) FILTER(WHERE state='pending' OR state IS NULL),count(*) FILTER(WHERE state IN ('conflict','unknown')),min(started_at) FILTER(WHERE usd IS NULL),trim_scale(coalesce(sum(usd),0))::text`+usageCurrent, owner.Kind, owner.ID, cut).
		Scan(&count, &v.Estimated, &v.Billed, &v.NoCharge, &v.Pending, &v.Unknown, &v.Oldest, &v.Cost.KnownUSD)
	if err != nil {
		return
	}
	v.Total = &count
	v.Cost.KnownUnits = v.Estimated + v.Billed + v.NoCharge
	if v.OwnerClosed {
		n := v.Pending + v.Unknown
		v.Cost.UnknownUnits = &n
		v.Cost.Coverage = "partial"
		if n == 0 {
			v.Cost.Coverage = "complete"
			v.Cost.NComplete = 1
		}
	}
	return
}

type UsageLine struct {
	Logical      string         `json:"logical_request_id,omitempty"`
	Retry        *int           `json:"retry_ordinal,omitempty"`
	Settlement   *UsageEvidence `json:"settlement,omitempty"`
	ID           string         `json:"physical_request_id"`
	Path         string         `json:"path"`
	Client       string         `json:"client_request_id"`
	Started      time.Time      `json:"started_at"`
	Revision     int64          `json:"revision"`
	State        string         `json:"state"`
	Amount       *string        `json:"amount"`
	USD          *string        `json:"usd"`
	EstimatedUSD *string        `json:"estimated_usd"`
	Evidence     UsageEvidence  `json:"evidence"`
}
type UsagePage struct {
	HistoricalItems []HistoricalLine `json:"historical_items,omitempty"`
	UsageSummary
	AttemptID   string         `json:"attempt_id,omitempty"`
	AssistantID string         `json:"assistant_run_id,omitempty"`
	Cutoff      time.Time      `json:"cutoff"`
	Provider    string         `json:"provider,omitempty"`
	Model       string         `json:"model,omitempty"`
	Tariff      *domain.Tariff `json:"tariff,omitempty"`
	Items       []UsageLine    `json:"items"`
}

func (s *Store) UsagePage(ctx context.Context, id string, cut time.Time, offset, limit int) (p UsagePage, err error) {
	var exists bool
	err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM attempts WHERE id=$1 AND protocol_major=2)`, id).Scan(&exists)
	if err != nil {
		return
	}
	if !exists {
		return p, pgx.ErrNoRows
	}
	p.AttemptID = id
	return s.ownerUsagePage(ctx, MeterOwner{"attempt", id}, cut, offset, limit, p)
}

func (s *Store) AssistantUsagePage(ctx context.Context, id string, cut time.Time, offset, limit int) (UsagePage, error) {
	return s.ownerUsagePage(ctx, MeterOwner{"assistant", id}, cut, offset, limit, UsagePage{AssistantID: id})
}
func (s *Store) ownerUsagePage(ctx context.Context, owner MeterOwner, cut time.Time, offset, limit int, page UsagePage) (p UsagePage, err error) {
	p = page
	id := owner.ID
	p.Cutoff = cut
	p.Items = []UsageLine{}
	p.UsageSummary, err = s.meterSummary(ctx, owner, cut)
	if err == nil && p.History != nil && p.History.Observed > 0 {
		err = s.db.QueryRow(ctx, `WITH h AS (SELECT evidence FROM usage_history WHERE attempt_id=$1 AND imported_at<=$2`+historyOrder+`)
		SELECT coalesce(jsonb_agg(line ORDER BY ordinal),'[]') FROM (SELECT line,ordinal FROM h,jsonb_array_elements(h.evidence->'physical_evidence') WITH ORDINALITY e(line,ordinal) ORDER BY ordinal OFFSET $3 LIMIT $4) p`, id, cut, offset, limit).Scan(&p.HistoricalItems)
	}
	if err != nil || !p.Metered {
		return
	}
	var route domain.Metering
	err = s.db.QueryRow(ctx, `SELECT provider,model,route FROM usage_sessions WHERE owner_kind=$1 AND owner_id=$2`, owner.Kind, id).Scan(&p.Provider, &p.Model, &route)
	if err != nil {
		return
	}
	p.Tariff = &route.Tariff
	rows, err := s.db.Query(ctx, `SELECT r.id,r.path,r.client_request_id,r.logical_request_id,r.retry_ordinal,r.started_at,coalesce(v.revision,0),coalesce(v.state,'pending'),trim_scale(v.native_amount)::text,trim_scale(v.usd)::text,
	(SELECT trim_scale(e.usd)::text FROM usage_revisions e WHERE e.request_id=r.id AND e.state='estimated' AND e.observed_at<=$3 ORDER BY revision DESC LIMIT 1),
	coalesce((SELECT n.evidence FROM usage_revisions n WHERE n.request_id=r.id AND n.evidence->>'source'='native' AND n.observed_at<=$3 ORDER BY n.revision DESC LIMIT 1),v.evidence,'{"source":"intent","transport":"unknown","reason":"send_outcome_unknown","tokens":{}}'::jsonb),
	CASE WHEN v.evidence->>'source'<>'native' THEN v.evidence END`+usageCurrent+` ORDER BY r.started_at,r.id LIMIT $4 OFFSET $5`, owner.Kind, id, cut, limit, offset)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var v UsageLine
		if err = rows.Scan(&v.ID, &v.Path, &v.Client, &v.Logical, &v.Retry, &v.Started, &v.Revision, &v.State, &v.Amount, &v.USD, &v.EstimatedUSD, &v.Evidence, &v.Settlement); err != nil {
			return
		}
		p.Items = append(p.Items, v)
	}
	return p, rows.Err()
}
func (s *Store) ImportHistory(ctx context.Context, h HistoricalUsage) (bool, error) {
	data, err := json.Marshal(h)
	if err != nil {
		return false, err
	}
	tag, err := s.db.Exec(ctx, `INSERT INTO usage_history(attempt_id,fingerprint,evidence) SELECT $1,$2,$3 WHERE NOT EXISTS(SELECT 1 FROM usage_sessions WHERE owner_kind='attempt' AND owner_id=$1) ON CONFLICT DO NOTHING`, h.AttemptID, domain.SHA256(data), data)
	return tag.RowsAffected() == 1, err
}
