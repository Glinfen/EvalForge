package service

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type BatchInput struct {
	DatasetVersionID string   `json:"dataset_version_id" format:"uuid"`
	ProfileID        string   `json:"profile_id" format:"uuid"`
	CaseIDs          []string `json:"case_ids,omitempty" minItems:"1" maxItems:"50" uniqueItems:"true"`
}
type BatchCreated struct {
	BatchID    string `json:"batch_id"`
	State      string `json:"state" enum:"running,completed,cancelled"`
	SourceKind string `json:"source_kind"`
	Total      int    `json:"total"`
}
type BatchCreatedResponse = AcceptedResponse[BatchCreated]

var caseID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func (s *Service) CreateBatch(ctx context.Context, key string, input BatchInput) (BatchCreatedResponse, error) {
	var err error
	if input.DatasetVersionID, err = normalizeID(input.DatasetVersionID); err != nil {
		return BatchCreatedResponse{}, err
	}
	if input.ProfileID, err = normalizeID(input.ProfileID); err != nil {
		return BatchCreatedResponse{}, err
	}
	d, err := store.New(s.Pool).Dataset(ctx, input.DatasetVersionID)
	if err != nil {
		return BatchCreatedResponse{}, translate(err)
	}
	// Resolve the default before hashing. An omitted set and the same explicit
	// set (in any order) have the same idempotency identity.
	if input.CaseIDs == nil {
		input.CaseIDs = make([]string, 0, len(d.Manifest.Tasks))
		for _, c := range d.Manifest.Tasks {
			input.CaseIDs = append(input.CaseIDs, c.ID)
		}
	} else {
		input.CaseIDs = append([]string{}, input.CaseIDs...)
	}
	if len(input.CaseIDs) == 0 || len(input.CaseIDs) > 50 {
		return BatchCreatedResponse{}, problem(422, "invalid_cases", "select between 1 and 50 registered cases")
	}
	sort.Strings(input.CaseIDs)
	for i, id := range input.CaseIDs {
		if _, err = d.Case(id); err != nil || !caseID.MatchString(id) || i > 0 && input.CaseIDs[i-1] == id {
			return BatchCreatedResponse{}, problem(422, "invalid_cases", "cases must be registered, unique identifiers")
		}
	}
	return idempotent(s, ctx, "POST /api/v1/evaluation-batches", key, input, func(tx pgx.Tx) (BatchCreated, error) {
		st := store.New(tx)
		p, err := st.Profile(ctx, input.ProfileID)
		if err != nil {
			return BatchCreated{}, err
		}
		if err = s.allowed(p); err != nil {
			return BatchCreated{}, err
		}
		b := domain.Batch{ID: uuid.NewString(), DatasetVersionID: d.ID, ProfileID: p.ID, SelectedCaseIDs: input.CaseIDs}
		if err = st.InsertBatch(ctx, b); err != nil {
			return BatchCreated{}, err
		}
		for _, id := range b.SelectedCaseIDs {
			created, err := s.SubmitTx(ctx, tx, SubmitInput{DatasetVersionID: d.ID, ProfileID: p.ID, CaseID: id})
			if err != nil {
				return BatchCreated{}, err
			}
			if err = st.InsertBatchItem(ctx, domain.BatchItem{BatchID: b.ID, CaseID: id, TaskID: created.TaskID, AttemptID: created.AttemptID}); err != nil {
				return BatchCreated{}, err
			}
		}
		return BatchCreated{BatchID: b.ID, State: "running", SourceKind: p.SourceKind, Total: len(b.SelectedCaseIDs)}, nil
	})
}

type BatchCase struct {
	CaseID        string         `json:"case_id"`
	TaskID        string         `json:"task_id"`
	AttemptID     string         `json:"attempt_id"`
	InputSHA256   string         `json:"input_sha256"`
	State         domain.State   `json:"state"`
	Verdict       domain.Verdict `json:"verdict"`
	ErrorCategory *string        `json:"error_category"`
	DurationMS    *int64         `json:"duration_ms"`
	CostUSD       *string        `json:"cost_usd"`
	CostStatus    string         `json:"cost_status"`
}
type BatchView struct {
	domain.Batch
	ManifestSHA256 string       `json:"manifest_sha256"`
	SourceSHA256   string       `json:"source_sha256"`
	ConfigSHA256   string       `json:"config_sha256"`
	SourceKind     string       `json:"source_kind"`
	State          string       `json:"state" enum:"running,completed,cancelled"`
	Summary        BatchSummary `json:"summary"`
	Items          []BatchCase  `json:"items"`
}

func (s *Service) Batch(ctx context.Context, id string) (BatchView, error) {
	id, err := normalizeID(id)
	if err != nil {
		return BatchView{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return BatchView{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	v, err := readBatch(ctx, store.New(tx), id)
	return v, translate(err)
}

// All metadata, member states and their aggregates use the same MVCC snapshot.
// No mutable counters or "latest attempt" queries participate in scoring.
func readBatch(ctx context.Context, st *store.Store, id string) (BatchView, error) {
	b, err := st.Batch(ctx, id)
	if err != nil {
		return BatchView{}, err
	}
	d, err := st.Dataset(ctx, b.DatasetVersionID)
	if err != nil {
		return BatchView{}, err
	}
	p, err := st.Profile(ctx, b.ProfileID)
	if err != nil {
		return BatchView{}, err
	}
	rows, err := st.BatchAttempts(ctx, id)
	if err != nil {
		return BatchView{}, err
	}
	if len(rows) != len(b.SelectedCaseIDs) || len(rows) == 0 || len(rows) > 50 {
		return BatchView{}, errors.New("incomplete batch membership")
	}
	v := BatchView{Batch: b, ManifestSHA256: d.ManifestSHA256, SourceSHA256: d.SourceSHA256, ConfigSHA256: p.ConfigSHA256, SourceKind: p.SourceKind, Items: []BatchCase{}}
	for _, row := range rows {
		a := row.Attempt
		item := BatchCase{CaseID: row.CaseID, TaskID: a.TaskID, AttemptID: a.ID, InputSHA256: row.InputSHA256, State: a.State, Verdict: a.Verdict, ErrorCategory: a.ErrorCategory, CostStatus: "unknown"}
		if a.State.Terminal() && len(a.Result) > 0 {
			var r runner.Result
			if err = json.Unmarshal(a.Result, &r); err != nil {
				return BatchView{}, err
			}
			// Controller-generated failures have no duration measurement. A real
			// runner report can legitimately measure zero milliseconds.
			if r.DurationMS >= 0 && (r.DurationMS > 0 || r.CLIExitCode != nil || len(r.Artifacts) > 0) {
				item.DurationMS = &r.DurationMS
			}
			item.CostUSD, item.CostStatus = r.CostUSD, r.CostStatus
		}
		v.Items = append(v.Items, item)
	}
	v.State, v.Summary, err = summarizeBatch(v.Items)
	return v, err
}
