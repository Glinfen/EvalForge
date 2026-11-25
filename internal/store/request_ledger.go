package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The executor gets only this scoped bearer. The database stores its digest.
type MeterOwner struct{ Kind, ID string }

func UsageToken(key, deployment string, owner domain.Owner, input string) string {
	return MeterToken(key, deployment, MeterOwner(owner), input)
}
func MeterToken(key, deployment string, owner MeterOwner, input string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(strings.Join([]string{"acp.usage/1", deployment, owner.Kind, owner.ID, input}, "\x00")))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Store) EnrollUsage(ctx context.Context, owner domain.Owner, c domain.ProfileConfigV2, token string) error {
	if c.Metering == nil || !c.Metering.Valid() || token == "" {
		return errors.New("metering_required")
	}
	route, err := json.Marshal(c.Metering)
	if err != nil {
		return err
	}
	wire := "responses"
	if c.AgentKind == "patchloop" {
		wire = "chat"
	}
	if c.CandidateCLI != nil {
		m, err := c.CandidateCLI.Manifest()
		if err != nil {
			return err
		}
		wire = m.Wire
	}
	if c.HarborAgent != nil {
		wire = c.HarborAgent.Wire
	}
	_, err = s.db.Exec(ctx, `INSERT INTO usage_sessions(owner_kind,owner_id,token_hash,provider,account_ref,model,effort,wire,route) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, owner.Kind, owner.ID, domain.SHA256([]byte(token)), c.Provider, c.CredentialRef, c.Model, c.ModelParameters.ReasoningEffort, wire, route)
	return err
}

type UsageSession struct {
	Scripted                                           bool
	Owner                                              MeterOwner
	Deployment, Provider, Account, Model, Effort, Wire string
	Route                                              domain.Metering
	Deadline                                           time.Time
}

func (s *Store) UsageSession(ctx context.Context, deployment, token string) (v UsageSession, err error) {
	err = s.db.QueryRow(ctx, `SELECT x.owner_kind,x.owner_id,x.deployment_id,s.provider,s.account_ref,s.model,s.effort,s.wire,s.route,x.deadline,EXISTS(SELECT 1 FROM attempts a JOIN experiment_samples es ON es.task_id=a.task_id JOIN experiments e ON e.id=es.experiment_id WHERE s.owner_kind='attempt' AND a.id=s.owner_id AND e.purpose='candidate_verification') FROM usage_sessions s JOIN metering_owners x USING(owner_kind,owner_id)
	WHERE s.token_hash=$1 AND x.deployment_id=$2 AND x.stop_requested_at IS NULL AND x.resources_stopped_at IS NULL AND x.deadline>clock_timestamp()`, domain.SHA256([]byte(token)), deployment).
		Scan(&v.Owner.Kind, &v.Owner.ID, &v.Deployment, &v.Provider, &v.Account, &v.Model, &v.Effort, &v.Wire, &v.Route, &v.Deadline, &v.Scripted)
	return
}

type RequestMeta struct {
	Client, Logical string
	Retry           *int
}

func (s *Store) BeginRequest(ctx context.Context, v UsageSession, path string, meta RequestMeta) (string, time.Time, error) {
	id := uuid.NewString()
	var at time.Time
	active := `SELECT owner_kind,owner_id FROM execution_sessions WHERE owner_kind=$1 AND owner_id=$2 AND deployment_id=$3 AND stop_requested_at IS NULL AND resources_stopped_at IS NULL AND deadline>clock_timestamp() FOR SHARE`
	if v.Owner.Kind == "assistant" {
		active = `UPDATE assistant_runs SET requests_started=requests_started+1 WHERE id=$2 AND deployment_id=$3 AND state='running' AND stop_requested_at IS NULL AND resources_stopped_at IS NULL AND deadline>clock_timestamp() AND requests_started<request_limit RETURNING $1::text AS owner_kind,id AS owner_id`
	}
	err := s.db.QueryRow(ctx, `WITH active AS (`+active+`),
	r AS (INSERT INTO usage_requests(id,owner_kind,owner_id,path,client_request_id,logical_request_id,retry_ordinal) SELECT $4,owner_kind,owner_id,$5,$6,$7,$8 FROM active RETURNING id,started_at),
	q AS (INSERT INTO usage_due(request_id) SELECT id FROM r) SELECT started_at FROM r`, v.Owner.Kind, v.Owner.ID, v.Deployment, id, path, meta.Client, meta.Logical, meta.Retry).Scan(&at)
	return id, at, err
}

type Counters struct {
	Input      *int64 `json:"input,omitempty"`
	Cached     *int64 `json:"cached,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	CacheWrite *int64 `json:"cache_write,omitempty"`
	Reasoning  *int64 `json:"reasoning,omitempty"`
}
type UsageEvidence struct {
	ReportedModel   string           `json:"reported_model,omitempty"`
	Source          string           `json:"source"`
	Transport       string           `json:"transport"`
	Reason          string           `json:"reason,omitempty"`
	ProviderRequest string           `json:"provider_request_id,omitempty"`
	Response        string           `json:"response_id,omitempty"`
	HTTP            int              `json:"http_status,omitempty"`
	FirstOutput     *time.Time       `json:"first_output_at,omitempty"`
	Finished        *time.Time       `json:"finished_at,omitempty"`
	TariffWindowEnd *time.Time       `json:"tariff_window_end,omitempty"`
	RequestMS       *int64           `json:"request_ms,omitempty"`
	FirstDeltaMS    *int64           `json:"first_output_delta_ms,omitempty"`
	Outcome         string           `json:"outcome,omitempty"`
	Counters        Counters         `json:"tokens"`
	NativeCounters  map[string]int64 `json:"native_counters,omitempty"`
	// Filled only by trusted, per-request invoice imports.
	BilledAmount string `json:"billed_amount,omitempty"`
	Currency     string `json:"currency,omitempty"`
}

func (c Counters) complete() bool {
	return c.Input != nil && c.Cached != nil && c.Output != nil && *c.Input >= 0 && *c.Cached >= 0 && *c.Output >= 0 && *c.Cached <= *c.Input
}

func RecordUsage(ctx context.Context, pool *pgxpool.Pool, id string, e UsageEvidence) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var t domain.Metering
		var start time.Time
		var deployment, provider, account string
		err := tx.QueryRow(ctx, `SELECT s.route,r.started_at,x.deployment_id,s.provider,s.account_ref FROM usage_requests r JOIN usage_sessions s USING(owner_kind,owner_id) JOIN metering_owners x USING(owner_kind,owner_id) WHERE r.id=$1 FOR UPDATE OF r`, id).Scan(&t, &start, &deployment, &provider, &account)
		if err != nil {
			return err
		}
		tariff := t.Tariff
		windowEnd := e.TariffWindowEnd
		if windowEnd == nil {
			windowEnd = e.Finished
		} // Receipts spooled by earlier gateways.
		state := "pending"
		var native, usd *string
		if e.Source == "scripted_endpoint" {
			var bound bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_requests r JOIN adapter_candidates c ON r.owner_kind='attempt' AND c.attempt_id=r.owner_id WHERE r.id=$1)`, id).Scan(&bound)
			if err != nil {
				return err
			}
			if !bound || e.Transport != "completed" || e.Response != "acp-fixture-"+id {
				return errors.New("unbound scripted receipt")
			}
			zero := "0"
			native = &zero
			usd = &zero
			state = "no_charge"
		} else if e.Source == "native" && e.Reason == "conflicting_terminal_usage" {
			state = "conflict"
		} else if e.Source == "invoice" {
			if e.Response == "" || e.Currency != tariff.Currency || !domain.DecimalPattern.MatchString(e.BilledAmount) || len(e.BilledAmount) > 48 {
				return errors.New("invalid per-request invoice")
			}
			native = &e.BilledAmount
			state = "provider_billed"
			if strings.Trim(*native, "0.") == "" {
				state = "no_charge"
			}
		} else if e.Source == "native" && e.Transport == "completed" && e.Counters.complete() && e.Finished != nil && windowEnd != nil && tariff.Covers(start, *windowEnd) {
			n, u := tariff.Estimate(*e.Counters.Input, *e.Counters.Cached, *e.Counters.Output)
			native = &n
			usd = &u
			state = "estimated"
		} else if e.Source != "native" {
			return errors.New("unsupported usage evidence source")
		} else if e.Reason == "" {
			switch {
			case !e.Counters.complete():
				e.Reason = "incomplete_native_usage"
			case e.Finished == nil:
				e.Reason = "missing_completion_boundary"
			default:
				e.Reason = "tariff_window_unverified"
			}
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if e.Response != "" {
			var claimed string
			_, err = tx.Exec(ctx, `INSERT INTO usage_receipts VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, deployment, provider, account, e.Response, id)
			if err != nil {
				return err
			}
			err = tx.QueryRow(ctx, `SELECT request_id FROM usage_receipts WHERE deployment_id=$1 AND provider=$2 AND account_ref=$3 AND receipt_id=$4`, deployment, provider, account, e.Response).Scan(&claimed)
			if err != nil {
				return err
			}
			if claimed != id {
				state = "conflict"
				native = nil
				usd = nil
				conflict := []byte(`{"source":"reconciliation","reason":"receipt_claimed_by_multiple_requests","transport":"unknown","tokens":{}}`)
				if err = insertRevision(ctx, tx, claimed, "conflict", conflict, nil, nil); err != nil {
					return err
				}
			}
		}
		if native != nil {
			if usd == nil {
				err = tx.QueryRow(ctx, `SELECT trim_scale(round($1::numeric(100,36)/$2::numeric,24))::text`, *native, tariff.FX).Scan(&usd)
				if err != nil {
					return err
				}
			}
			var mismatch bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_revisions WHERE request_id=$1 AND (state=$2 OR state IN ('no_charge','provider_billed') AND $2 IN ('no_charge','provider_billed')) AND (native_amount<>$3::numeric OR state='estimated' AND evidence->'tokens'<>$4::jsonb->'tokens'))`, id, state, *native, raw).Scan(&mismatch)
			if err != nil {
				return err
			}
			if mismatch {
				state = "conflict"
				native = nil
				usd = nil
			}
		}
		if err = insertRevision(ctx, tx, id, state, raw, native, usd); err != nil {
			return err
		}
		if state != "pending" {
			_, err = tx.Exec(ctx, `DELETE FROM usage_due WHERE request_id=$1`, id)
		}
		return err
	})
}

func insertRevision(ctx context.Context, tx pgx.Tx, id, state string, raw []byte, native, usd *string) error {
	_, err := tx.Exec(ctx, `INSERT INTO usage_revisions(request_id,fingerprint,state,evidence,native_amount,usd) VALUES($1,$2,$3,$4,$5::numeric,$6::numeric) ON CONFLICT(request_id,fingerprint) DO NOTHING`, id, domain.SHA256(append([]byte(state+"\n"), raw...)), state, raw, native, usd)
	return err
}

// Only ledger rows are replayed. SKIP LOCKED lets independent workers share recovery.
func (s *Store) ReconcileUsage(ctx context.Context, deployment string) error {
	_, err := s.db.Exec(ctx, `WITH due AS (
	SELECT q.request_id,coalesce(x.resources_stopped_at,x.deadline) + interval '2 minutes' <= now() AS expired
	FROM usage_due q JOIN usage_requests r ON r.id=q.request_id JOIN metering_owners x USING(owner_kind,owner_id)
	WHERE q.next_check<=now() AND x.deployment_id=$1 ORDER BY q.next_check,q.request_id LIMIT 100 FOR UPDATE OF q SKIP LOCKED),
	a AS (INSERT INTO usage_revisions(request_id,fingerprint,state,evidence) SELECT request_id,'closed-without-receipt','unknown','{"source":"reconciliation","transport":"unknown","reason":"owner_closed_without_final_receipt","tokens":{}}'::jsonb FROM due WHERE expired ON CONFLICT DO NOTHING),
	b AS (UPDATE usage_due q SET next_check=now()+interval '2 minutes' FROM due WHERE q.request_id=due.request_id AND NOT expired)
	DELETE FROM usage_due q USING due WHERE q.request_id=due.request_id AND expired`, deployment)
	return err
}
