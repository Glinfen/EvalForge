// Dry-run is the default. All imports append evidence without editing an attempt or grade.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type manifest struct {
	Experiment string                  `json:"experiment_id"`
	Reports    map[string]string       `json:"sealed_report_fingerprints"`
	Items      []store.HistoricalUsage `json:"attempts"`
	Inserted   int                     `json:"inserted"`
}
type historicalPrice struct {
	Provider, Model string
	From, Until     time.Time
	Tariff          domain.Tariff
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() error {
	exp := flag.String("experiment", "", "experiment UUID")
	root := flag.String("data-root", os.Getenv("ACP_DATA_ROOT"), "root containing deployment/attempt artifacts")
	apply := flag.Bool("apply", false, "commit verified evidence")
	prices := flag.String("tariff", "", "optional historical model, interval and tariff JSON")
	invoice := flag.String("invoice", "", "per-physical-request provider invoice JSON")
	flag.Parse()
	ctx := context.Background()
	p, err := platform.OpenPool(ctx, os.Getenv("ACP_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer p.Close()
	if *invoice != "" {
		return importInvoice(ctx, p, *invoice, *apply)
	}
	if !domain.ValidID(*exp) || !filepath.IsAbs(*root) {
		return errors.New("experiment UUID and absolute data root required")
	}
	var price *historicalPrice
	if *prices != "" {
		price = &historicalPrice{}
		if err = readFile(*prices, price); err != nil {
			return err
		}
		if !((domain.Metering{URL: "http://localhost", Tariff: price.Tariff}).Valid()) || !price.From.Before(price.Until) || price.Model == "" || price.Provider == "" {
			return errors.New("invalid historical tariff")
		}
	}
	mode := pgx.ReadOnly
	if *apply {
		mode = pgx.ReadWrite
	}
	var out manifest
	err = pgx.BeginTxFunc(ctx, p, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: mode}, func(tx pgx.Tx) error {
		var err error
		out, err = history(ctx, tx, *exp, *root, price)
		if err != nil {
			return err
		}
		if *apply {
			for _, h := range out.Items {
				ok, err := store.New(tx).ImportHistory(ctx, h)
				if err != nil {
					return err
				}
				if ok {
					out.Inserted++
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
func readFile(name string, v any) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 2<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(v); err != nil {
		return err
	}
	if err = d.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing JSON")
	}
	return nil
}
func importInvoice(ctx context.Context, p *pgxpool.Pool, name string, apply bool) error {
	var v struct {
		ID                                            string `json:"physical_request_id"`
		Provider, Account, Response, Currency, Amount string
		Client                                        string `json:"client_request_id"`
	}
	if err := readFile(name, &v); err != nil {
		return err
	}
	if !domain.ValidID(v.ID) || v.Response == "" || len(v.Response) > 160 || !domain.DecimalPattern.MatchString(v.Amount) || len(v.Amount) > 48 {
		return errors.New("invalid invoice identity or decimal")
	}
	var matched bool
	err := p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_requests r JOIN usage_sessions s USING(owner_kind,owner_id)
	WHERE r.id=$1 AND s.provider=$2 AND s.account_ref=$3 AND s.route->'tariff'->>'currency'=$4
	AND (EXISTS(SELECT 1 FROM usage_revisions v WHERE v.request_id=r.id AND (v.evidence->>'response_id'=$5 OR v.evidence->>'provider_request_id'=$5))
	OR $6<>'' AND $6=coalesce(nullif(r.client_request_id,''),r.id::text) AND
	(SELECT count(*) FROM usage_requests rr JOIN usage_sessions ss USING(owner_kind,owner_id) WHERE ss.provider=$2 AND ss.account_ref=$3 AND coalesce(nullif(rr.client_request_id,''),rr.id::text)=$6)=1)
	)`, v.ID, v.Provider, v.Account, v.Currency, v.Response, v.Client).Scan(&matched)
	if err != nil {
		return err
	}
	if !matched {
		return errors.New("invoice does not match scoped provider evidence")
	}
	if apply {
		if err = store.RecordUsage(ctx, p, v.ID, store.UsageEvidence{Source: "invoice", Transport: "confirmed", Response: v.Response, BilledAmount: v.Amount, Currency: v.Currency}); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"physical_request_id": v.ID, "matched": true, "applied": apply})
}

type sample struct {
	store.HistoricalUsage
	provider, model, deployment string
	start, stop                 *time.Time
	metrics                     map[string]json.RawMessage
}

func history(ctx context.Context, tx pgx.Tx, exp, root string, price *historicalPrice) (m manifest, err error) {
	m = manifest{Experiment: exp, Reports: map[string]string{}, Items: []store.HistoricalUsage{}}
	rows, err := tx.Query(ctx, `SELECT id,encode(sha256(report_bytes),'hex') FROM assessments WHERE experiment_id=$1 AND state='sealed' AND report_bytes IS NOT NULL`, exp)
	if err != nil {
		return
	}
	for rows.Next() {
		var id, sha string
		if err = rows.Scan(&id, &sha); err != nil {
			rows.Close()
			return
		}
		m.Reports[id] = sha
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return
	}
	rows, err = tx.Query(ctx, `SELECT a.id,es.case_id,t.input_snapshot->'config'->>'agent_kind',t.input_snapshot->'config'->>'provider',t.input_snapshot->'config'->>'model',a.deployment_id,a.started_at,a.finished_at,
	encode(sha256(convert_to(jsonb_build_array(to_jsonb(g),coalesce((SELECT jsonb_agg(to_jsonb(sc) ORDER BY sc.id) FROM scores sc WHERE sc.grade_run_id=g.id),'[]'::jsonb))::text,'UTF8')),'hex'),
	coalesce((SELECT jsonb_object_agg(sc.metric_key,sc.value) FROM scores sc WHERE sc.grade_run_id=(SELECT gg.id FROM grade_runs gg JOIN scores k ON k.grade_run_id=gg.id AND k.metric_key='cost.known_usd' WHERE gg.attempt_id=a.id AND gg.state='succeeded' ORDER BY gg.created_at,gg.id LIMIT 1) AND sc.target_kind='attempt' AND sc.status='valid' AND sc.metric_key LIKE 'cost.%'),'{}'::jsonb)
	FROM experiment_samples es JOIN tasks t ON t.id=es.task_id JOIN attempts a ON a.task_id=t.id LEFT JOIN grade_runs g ON g.attempt_id=a.id AND g.trigger='initial'
	WHERE es.experiment_id=$1 ORDER BY es.case_id,es.profile_id,es.repeat_index,a.ordinal`, exp)
	if err != nil {
		return
	}
	var samples []sample
	for rows.Next() {
		var v sample
		if err = rows.Scan(&v.AttemptID, &v.Case, &v.Agent, &v.provider, &v.model, &v.deployment, &v.start, &v.stop, &v.GradeSHA, &v.metrics); err != nil {
			rows.Close()
			return
		}
		samples = append(samples, v)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return
	}
	if len(samples) == 0 {
		return m, errors.New("experiment has no attempts")
	}
	for _, v := range samples {
		if err = inspectSample(ctx, tx, root, &v, price); err != nil {
			return
		}
		m.Items = append(m.Items, v.HistoricalUsage)
	}
	return
}

type trajectory struct {
	Final struct {
		Input  *int64 `json:"total_prompt_tokens"`
		Cached *int64 `json:"total_cached_tokens"`
		Output *int64 `json:"total_completion_tokens"`
		Extra  struct {
			Scope  string  `json:"usage_scope"`
			Status string  `json:"cost_status"`
			Price  string  `json:"price_revision"`
			Amount *string `json:"cost_usd_decimal"`
		} `json:"extra"`
	} `json:"final_metrics"`
	Extra struct {
		Complete bool `json:"usage_complete"`
	} `json:"extra"`
	Children []json.RawMessage `json:"subagent_trajectories"`
}

func inspectSample(ctx context.Context, tx pgx.Tx, root string, v *sample, price *historicalPrice) error {
	rows, err := tx.Query(ctx, `SELECT id FROM artifacts WHERE owner_kind='attempt' AND owner_id=$1 AND state='published' AND role IN ('atif','replay_bundle','raw_trace') ORDER BY id`, v.AttemptID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	ownerRoot := filepath.Join(root, v.deployment, "attempt", v.AttemptID)
	v.Reason = "no_verified_request_usage_or_price"
	var rollout *store.Counters
	rollouts := 0
	for _, id := range ids {
		a, dep, err := store.New(tx).ArtifactV2(ctx, id)
		if err != nil || dep != v.deployment {
			return errors.New("artifact owner mismatch")
		}
		f, err := artifacts.OpenPublishedFile(ownerRoot, a)
		if err != nil {
			v.Gaps = append(v.Gaps, a.Role+"/"+id+"/artifact_unverified")
			continue
		}
		switch a.Role {
		case "replay_bundle":
			v.ReplaySHA = a.SHA256
		case "atif":
			var t trajectory
			if parseErr := json.NewDecoder(f).Decode(&t); parseErr != nil {
				v.Gaps = append(v.Gaps, a.Role+"/"+id+"/invalid_trajectory")
				break
			}
			if len(t.Children) == 0 {
				v.ArtifactSHA = a.SHA256
				final := t.Final
				ex := final.Extra
				if domain.OneOf(ex.Scope, "verified_request_delta", "unique_response_delta", "session_inclusive") {
					v.Scope = ex.Scope
					v.Tokens = store.Counters{Input: final.Input, Cached: final.Cached, Output: final.Output}
					if ex.Amount != nil && domain.DecimalPattern.MatchString(*ex.Amount) && (ex.Status == "estimated" && ex.Price != "" || domain.OneOf(ex.Status, "exact", "reported")) {
						v.Amount = ex.Amount
						v.PriceRevision = ex.Price
						v.Reason = "archived_scoped_native_amount"
					}
				}
			}
		case "raw_trace":
			lines, readErr := nativeRequests(f, v.Agent, a.SHA256)
			if readErr != nil {
				f.Close()
				return readErr
			}
			v.Physical = append(v.Physical, lines...)
			if v.Agent != "codex" {
				break
			}
			if _, err = f.Seek(0, io.SeekStart); err != nil {
				f.Close()
				return err
			}
			var c *store.Counters
			var isSession bool
			c, isSession, err = codexTotals(f)
			if isSession {
				rollouts++
				rollout = c
				if c != nil {
					v.RolloutSHA = a.SHA256
				}
			}
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	if v.Tokens.Input == nil && rollouts == 1 && rollout != nil {
		v.Tokens = *rollout
		v.Scope = "observed_codex_session_cumulative"
	}
	v.Physical = uniqueLines(v.Physical)
	v.Observed = len(v.Physical)
	if sum := observedTokens(v.Physical); v.Tokens.Input == nil && sum.Input != nil {
		v.Tokens = sum
		v.Scope = "observed_unique_request_deltas"
	}
	var units int
	var old string
	_ = json.Unmarshal(v.metrics["cost.known_units"], &units)
	_ = json.Unmarshal(v.metrics["cost.known_usd"], &old)
	if v.Amount == nil && units > 0 && domain.DecimalPattern.MatchString(old) {
		v.Amount = &old
		v.Reason = "preserved_grade_known_subtotal"
	}
	if price != nil && v.start != nil && v.stop != nil && !v.start.Before(price.From) && !v.stop.After(price.Until) && v.provider == price.Provider && v.model == price.Model && price.Tariff.Covers(*v.start, *v.stop) {
		for i, line := range v.Physical {
			if complete(line.Tokens) {
				_, u := price.Tariff.Estimate(*line.Tokens.Input, *line.Tokens.Cached, *line.Tokens.Output)
				v.Physical[i].USD = &u
			}
		}
		v.PriceRevision = price.Tariff.Revision + "@" + price.Tariff.FXRevision
		c := v.Tokens
		if v.Amount == nil && complete(c) {
			t := price.Tariff
			_, u := t.Estimate(*c.Input, *c.Cached, *c.Output)
			v.Amount = &u
			v.PriceRevision = t.Revision + "@" + t.FXRevision
			v.Reason = "estimated_observed_native_tokens"
		}
	}
	if v.Amount == nil && v.Tokens.Input != nil {
		v.Reason = "native_usage_without_verified_historical_tariff"
	}
	f, openErr := artifacts.OpenControlled(ownerRoot, "shared/trial-result.json")
	if openErr == nil {
		defer f.Close()
		var t struct {
			Trial struct {
				Agent, Verifier *struct {
					Started string `json:"started_at"`
				}
				Execution *struct {
					Started string `json:"started_at"`
				} `json:"agent_execution"`
			}
		}
		if json.NewDecoder(f).Decode(&t) == nil && t.Trial.Verifier == nil {
			switch {
			case t.Trial.Execution == nil:
				v.Disposition = "agent_not_started"
				v.Reason = "preparation_failed_before_agent"
			case v.ReplaySHA == "":
				v.Disposition = "unrecoverable_original_workspace"
			default:
				v.Disposition = "review_harbor_regrade_inputs"
			}
		}
	}
	return nil
}

// A session total includes all earlier token_count events. Repeated snapshots
// count once. Imported/forked sessions and decreasing counters are ambiguous.
func codexTotals(r io.Reader) (*store.Counters, bool, error) {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 64<<20)
	if !scan.Scan() {
		return nil, false, scan.Err()
	}
	var first struct {
		Type    string
		Payload struct {
			ID     string
			Forked string `json:"forked_from_id"`
		}
	}
	if json.Unmarshal(scan.Bytes(), &first) != nil || first.Type != "session_meta" {
		return nil, false, nil
	}
	if first.Payload.Forked != "" || first.Payload.ID == "" {
		return nil, true, nil
	}
	var last *store.Counters
	for scan.Scan() {
		var event struct {
			Type    string
			Payload struct {
				Type string
				Info struct {
					Total struct {
						Input  *int64 `json:"input_tokens"`
						Cached *int64 `json:"cached_input_tokens"`
						Output *int64 `json:"output_tokens"`
					} `json:"total_token_usage"`
				}
			}
		}
		if json.Unmarshal(scan.Bytes(), &event) != nil {
			return nil, true, nil
		}
		if event.Type == "session_meta" {
			return nil, true, nil
		}
		if event.Type != "event_msg" || event.Payload.Type != "token_count" {
			continue
		}
		n := event.Payload.Info.Total
		if n.Input == nil && n.Cached == nil && n.Output == nil {
			continue
		}
		if n.Input == nil || n.Cached == nil || n.Output == nil || *n.Cached < 0 || *n.Output < 0 || *n.Input < *n.Cached {
			return nil, true, nil
		}
		if last != nil && (*n.Input < *last.Input || *n.Cached < *last.Cached || *n.Output < *last.Output) {
			return nil, true, nil
		}
		last = &store.Counters{Input: n.Input, Cached: n.Cached, Output: n.Output}
	}
	return last, true, scan.Err()
}
