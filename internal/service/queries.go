package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
)

type AttemptSummary struct {
	ID                string         `json:"id"`
	TaskID            string         `json:"task_id"`
	Ordinal           int            `json:"ordinal"`
	State             domain.State   `json:"state"`
	Verdict           domain.Verdict `json:"verdict"`
	ErrorCategory     *string        `json:"error_category"`
	CancelRequestedAt *time.Time     `json:"cancel_requested_at"`
	StartedAt         *time.Time     `json:"started_at"`
	FinishedAt        *time.Time     `json:"finished_at"`
}

func Summary(a domain.Attempt) AttemptSummary {
	return AttemptSummary{a.ID, a.TaskID, a.Ordinal, a.State, a.Verdict, a.ErrorCategory, a.CancelRequestedAt, a.StartedAt, a.FinishedAt}
}

type InputSummary struct {
	Goal           string        `json:"goal"`
	FixtureSHA256  string        `json:"fixture_sha256"`
	ManifestSHA256 string        `json:"manifest_sha256"`
	ConfigSHA256   string        `json:"config_sha256"`
	RunnerImageID  string        `json:"runner_image_id"`
	Budget         domain.Budget `json:"budget"`
	Provider       string        `json:"provider,omitempty"`
	Model          string        `json:"model,omitempty"`
}
type TaskView struct {
	ID               string           `json:"id"`
	DatasetVersionID string           `json:"dataset_version_id"`
	CaseID           string           `json:"case_id"`
	ProfileID        string           `json:"profile_id"`
	InputSHA256      string           `json:"input_sha256"`
	SourceKind       string           `json:"source_kind"`
	CreatedAt        time.Time        `json:"created_at"`
	Input            InputSummary     `json:"input"`
	LatestAttempt    *AttemptSummary  `json:"latest_attempt"`
	Attempts         []AttemptSummary `json:"attempts,omitempty"`
}

func taskView(t domain.Task) (TaskView, error) {
	if t.ProtocolMajor == 2 {
		return TaskView{}, problem(404, "not_found", "resource not found")
	}
	var snap domain.Snapshot
	if err := json.Unmarshal(t.InputSnapshot, &snap); err != nil {
		return TaskView{}, err
	}
	return TaskView{ID: t.ID, DatasetVersionID: t.DatasetVersionID, CaseID: t.CaseID, ProfileID: t.ProfileID, InputSHA256: t.InputSHA256, CreatedAt: t.CreatedAt, SourceKind: snap.SourceKind,
		Input: InputSummary{snap.Case.Goal, snap.Case.FixtureSHA256, snap.ManifestSHA256, snap.ConfigSHA256, snap.RunnerImageID, snap.Config.Budget, snap.Config.Provider, snap.Config.Model}}, nil
}
func (s *Service) Task(ctx context.Context, id string) (TaskView, error) {
	id, err := normalizeID(id)
	if err != nil {
		return TaskView{}, err
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return TaskView{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	t, err := st.Task(ctx, id)
	if err != nil {
		return TaskView{}, translate(err)
	}
	view, err := taskView(t)
	if err != nil {
		return view, translate(err)
	}
	attempts, err := st.Attempts(ctx, id)
	if err != nil {
		return view, translate(err)
	}
	view.Attempts = []AttemptSummary{}
	for _, a := range attempts {
		view.Attempts = append(view.Attempts, Summary(a))
	}
	if len(view.Attempts) > 0 {
		view.LatestAttempt = &view.Attempts[0]
	}
	return view, nil
}

type AttemptView struct {
	AttemptSummary
	SourceKind  string            `json:"source_kind"`
	InputSHA256 string            `json:"input_sha256"`
	Result      *runner.Result    `json:"result"`
	Artifacts   []runner.Artifact `json:"artifacts"`
}

func (s *Service) Attempt(ctx context.Context, id string) (AttemptView, error) {
	id, err := normalizeID(id)
	if err != nil {
		return AttemptView{}, err
	}
	st := store.New(s.Pool)
	a, err := st.Attempt(ctx, id)
	if err != nil {
		return AttemptView{}, translate(err)
	}
	if a.ProtocolMajor == 2 {
		return AttemptView{}, problem(404, "not_found", "resource not found")
	}
	t, err := st.Task(ctx, a.TaskID)
	if err != nil {
		return AttemptView{}, translate(err)
	}
	var snap domain.Snapshot
	if err = json.Unmarshal(t.InputSnapshot, &snap); err != nil {
		return AttemptView{}, translate(err)
	}
	v := AttemptView{AttemptSummary: Summary(a), SourceKind: snap.SourceKind, InputSHA256: t.InputSHA256, Artifacts: []runner.Artifact{}}
	if len(a.Result) > 0 {
		if err = json.Unmarshal(a.Result, &v.Result); err != nil {
			return v, translate(err)
		}
	}
	if len(a.ArtifactManifest) > 0 {
		if err = json.Unmarshal(a.ArtifactManifest, &v.Artifacts); err != nil {
			return v, translate(err)
		}
	}
	return v, nil
}

type PageInput struct {
	State  string
	Limit  int
	Cursor string
}
type TaskPage struct {
	Items      []TaskView `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
}
type cursor struct {
	Time  time.Time `json:"created_at"`
	ID    string    `json:"id"`
	State string    `json:"state"`
}

func validState(s string) bool {
	switch domain.State(s) {
	case "", domain.Queued, domain.Running, domain.Cancelling, domain.CleanupRequired, domain.Succeeded, domain.Failed, domain.TimedOut, domain.Cancelled:
		return true
	}
	return false
}
func decodeCursor(value, state string) (cursor, error) {
	var c cursor
	bad := func() (cursor, error) {
		return cursor{}, problem(400, "invalid_cursor", "invalid or incompatible cursor")
	}
	if len(value) > 1024 {
		return bad()
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return bad()
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return bad()
	}
	if d.Decode(new(any)) != io.EOF {
		return bad()
	}
	id, err := normalizeID(c.ID)
	if err != nil || id != c.ID || c.Time.IsZero() || c.State != state {
		return bad()
	}
	return c, nil
}
func (s *Service) Tasks(ctx context.Context, input PageInput) (TaskPage, error) {
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 100 || !validState(input.State) {
		return TaskPage{}, problem(422, "invalid_input", "invalid limit or state")
	}
	var before *time.Time
	id := "00000000-0000-0000-0000-000000000000"
	if input.Cursor != "" {
		c, err := decodeCursor(input.Cursor, input.State)
		if err != nil {
			return TaskPage{}, err
		}
		before = &c.Time
		id = c.ID
	}
	rows, err := store.New(s.Pool).TaskPage(ctx, input.State, input.Limit+1, before, id)
	if err != nil {
		return TaskPage{}, translate(err)
	}
	page := TaskPage{Items: []TaskView{}}
	if len(rows) > input.Limit {
		rows = rows[:input.Limit]
		last := rows[len(rows)-1].Task
		data, _ := json.Marshal(cursor{last.CreatedAt.UTC(), last.ID, input.State})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(data)
	}
	for _, row := range rows {
		view, err := taskView(row.Task)
		if err != nil {
			return page, translate(err)
		}
		summary := Summary(row.Latest)
		view.LatestAttempt = &summary
		page.Items = append(page.Items, view)
	}
	return page, nil
}
