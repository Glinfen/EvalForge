package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"context"
	"encoding/base64"
	"encoding/json"
	"time"
)

type ExperimentView struct {
	ID                       string                   `json:"id"`
	Name                     string                   `json:"name"`
	Purpose                  string                   `json:"purpose"`
	AcceptanceManifestSHA256 string                   `json:"acceptance_manifest_sha256,omitempty"`
	DatasetVersionID         string                   `json:"dataset_version_id"`
	ProfileIDs               []string                 `json:"profile_ids"`
	SourceKind               string                   `json:"source_kind"`
	Plan                     ExperimentPlan           `json:"plan"`
	EvaluationProtocol       EvaluationPlan           `json:"evaluation_protocol"`
	CreatedAt                time.Time                `json:"created_at"`
	State                    string                   `json:"state" enum:"running,completed,cancelled"`
	Progress                 store.ExperimentProgress `json:"progress"`
	Provisional              bool                     `json:"provisional" doc:"Execution progress using latest attempts; not a sealed quality assessment"`
}

func readExperiment(ctx context.Context, st *store.Store, e domain.Experiment) (ExperimentView, error) {
	v := ExperimentView{ID: e.ID, Name: e.Name, Purpose: e.Purpose, AcceptanceManifestSHA256: e.AcceptanceManifestSHA256, DatasetVersionID: e.DatasetVersionID, ProfileIDs: e.ProfileIDs, SourceKind: e.SourceKind, CreatedAt: e.CreatedAt, Provisional: true}
	if err := json.Unmarshal(e.Plan, &v.Plan); err != nil {
		return v, err
	}
	if v.Plan.RepeatCount == 0 {
		v.Plan.RepeatCount = 1
	}
	if err := json.Unmarshal(e.EvaluationProtocol, &v.EvaluationProtocol); err != nil {
		return v, err
	}
	var err error
	v.Progress, err = st.ExperimentProgress(ctx, e.ID)
	v.State = v.Progress.State()
	return v, err
}
func (s *Service) Experiment(ctx context.Context, id string) (ExperimentView, error) {
	id, err := normalizeID(id)
	if err != nil {
		return ExperimentView{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return ExperimentView{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	e, err := st.Experiment(ctx, id)
	if err != nil {
		return ExperimentView{}, translate(err)
	}
	v, err := readExperiment(ctx, st, e)
	return v, translate(err)
}

type ExperimentPage struct {
	Items      []ExperimentView `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

func pageBoundary(input PageInput, scope string) (int, *time.Time, string, error) {
	limit := input.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return 0, nil, "", problem(422, "invalid_input", "limit must be between 1 and 100")
	}
	id := "00000000-0000-0000-0000-000000000000"
	if input.Cursor == "" {
		return limit, nil, id, nil
	}
	c, err := decodeCursor(input.Cursor, scope)
	if err != nil {
		return 0, nil, "", err
	}
	return limit, &c.Time, c.ID, nil
}
func pageCursor(t time.Time, id, scope string) string {
	raw, _ := json.Marshal(cursor{Time: t.UTC(), ID: id, State: scope})
	return base64.RawURLEncoding.EncodeToString(raw)
}
func (s *Service) Experiments(ctx context.Context, in PageInput) (ExperimentPage, error) {
	if !domain.OneOf(in.State, "", "running", "completed", "cancelled") {
		return ExperimentPage{}, problem(422, "invalid_input", "invalid experiment state")
	}
	scope := "experiments:" + in.State
	limit, before, id, err := pageBoundary(in, scope)
	if err != nil {
		return ExperimentPage{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return ExperimentPage{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	rows, err := st.ExperimentPage(ctx, in.State, limit+1, before, id)
	if err != nil {
		return ExperimentPage{}, translate(err)
	}
	out := ExperimentPage{Items: []ExperimentView{}}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = pageCursor(last.CreatedAt, last.ID, scope)
	}
	for _, e := range rows {
		v, err := readExperiment(ctx, st, e)
		if err != nil {
			return out, translate(err)
		}
		out.Items = append(out.Items, v)
	}
	return out, nil
}

type AttemptV2View struct {
	ID                string              `json:"id"`
	CaseID            string              `json:"case_id"`
	ProfileID         string              `json:"profile_id"`
	SampleID          string              `json:"sample_id"`
	ExperimentID      string              `json:"experiment_id"`
	Ordinal           int                 `json:"ordinal"`
	State             domain.State        `json:"state"`
	ErrorCategory     *string             `json:"error_category"`
	CancelRequestedAt *time.Time          `json:"cancel_requested_at"`
	StartedAt         *time.Time          `json:"started_at"`
	FinishedAt        *time.Time          `json:"finished_at"`
	SourceKind        string              `json:"source_kind"`
	Purpose           string              `json:"purpose"`
	InputSHA256       string              `json:"input_sha256"`
	ConfigSHA256      string              `json:"config_sha256"`
	InitialGradeID    string              `json:"initial_grade_id"`
	EvaluationState   string              `json:"evaluation_state"`
	ScoreStatus       string              `json:"score_status" doc:"Missing until metric evidence exists; execution success is not a passing score"`
	CollectionState   string              `json:"collection_state"`
	TraceCompleteness string              `json:"trace_completeness"`
	ResourcesStopped  *bool               `json:"resources_stopped"`
	ResultSHA256      string              `json:"result_sha256,omitempty"`
	Artifacts         []domain.ArtifactV2 `json:"artifacts"`
}

func readAttemptV2(ctx context.Context, st *store.Store, a domain.Attempt) (AttemptV2View, error) {
	if a.ProtocolMajor != 2 {
		return AttemptV2View{}, problem(404, "not_found", "resource not found")
	}
	e, err := st.SampleExperiment(ctx, a.TaskID)
	if err != nil {
		return AttemptV2View{}, err
	}
	run, err := st.ExecutionRunV2(ctx, a)
	if err != nil {
		return AttemptV2View{}, err
	}
	v := AttemptV2View{ID: a.ID, SampleID: a.TaskID, ExperimentID: e.ID, Ordinal: a.Ordinal, State: a.State, ErrorCategory: a.ErrorCategory, CancelRequestedAt: a.CancelRequestedAt, StartedAt: a.StartedAt, FinishedAt: a.FinishedAt, SourceKind: e.SourceKind, Purpose: e.Purpose, InputSHA256: run.InputSHA256, ConfigSHA256: run.Snapshot.ConfigSHA256, InitialGradeID: run.InitialGradeID, EvaluationState: "queued", ScoreStatus: "missing", CollectionState: "pending", TraceCompleteness: "unavailable"}
	v.CaseID, v.ProfileID = run.Snapshot.Case.ID, run.Snapshot.ProfileID
	if len(a.Result) > 0 {
		r, err := runner.ParseResultV2(a.Result, run)
		if err != nil {
			return v, err
		}
		v.EvaluationState = string(r.InitialEvaluation.State)
		for _, score := range r.InitialEvaluation.Scores {
			if score.MetricKey == "task.pass" && score.TargetKind == "attempt" && score.TargetKey == a.ID {
				v.ScoreStatus = score.Status
				break
			}
		}
		v.CollectionState = r.Collection.State
		v.TraceCompleteness = r.Collection.TraceCompleteness
		v.ResourcesStopped = &r.Collection.ResourcesStopped
		v.ResultSHA256 = r.ResultSHA256
		v.Artifacts = r.ArtifactManifest
	}
	if v.Artifacts == nil {
		v.Artifacts = []domain.ArtifactV2{}
	}
	err = collectionView(ctx, st, a.ID, &v)
	return v, err
}
func (s *Service) AttemptV2(ctx context.Context, id string) (AttemptV2View, error) {
	id, err := normalizeID(id)
	if err != nil {
		return AttemptV2View{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return AttemptV2View{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	a, err := st.Attempt(ctx, id)
	if err != nil {
		return AttemptV2View{}, translate(err)
	}
	v, err := readAttemptV2(ctx, st, a)
	return v, translate(err)
}

type SampleView struct {
	ID             string          `json:"sample_id"`
	ExperimentID   string          `json:"experiment_id"`
	CaseID         string          `json:"case_id"`
	ProfileID      string          `json:"profile_id"`
	RepeatIndex    int             `json:"repeat_index"`
	SnapshotSHA256 string          `json:"snapshot_sha256"`
	Attempts       []AttemptV2View `json:"attempts"`
}
type SamplePage struct {
	Items      []SampleView `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

func (s *Service) ExperimentSamples(ctx context.Context, experimentID string, in PageInput) (SamplePage, error) {
	experimentID, err := normalizeID(experimentID)
	if err != nil {
		return SamplePage{}, err
	}
	scope := "samples:" + experimentID
	if in.State != "" {
		return SamplePage{}, problem(422, "invalid_input", "sample state filter is not supported")
	}
	limit, before, id, err := pageBoundary(in, scope)
	if err != nil {
		return SamplePage{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return SamplePage{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	if _, err = st.Experiment(ctx, experimentID); err != nil {
		return SamplePage{}, translate(err)
	}
	rows, err := st.SamplePage(ctx, experimentID, limit+1, before, id)
	if err != nil {
		return SamplePage{}, translate(err)
	}
	out := SamplePage{Items: []SampleView{}}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextCursor = pageCursor(last.CreatedAt, last.ID, scope)
	}
	for _, row := range rows {
		v := SampleView{ID: row.ID, ExperimentID: experimentID, CaseID: row.CaseID, ProfileID: row.ProfileID, RepeatIndex: row.RepeatIndex, SnapshotSHA256: row.InputSHA256, Attempts: []AttemptV2View{}}
		attempts, err := st.Attempts(ctx, row.ID)
		if err != nil {
			return out, translate(err)
		}
		for _, a := range attempts {
			attempt, err := readAttemptV2(ctx, st, a)
			if err != nil {
				return out, translate(err)
			}
			v.Attempts = append(v.Attempts, attempt)
		}
		out.Items = append(out.Items, v)
	}
	return out, nil
}
