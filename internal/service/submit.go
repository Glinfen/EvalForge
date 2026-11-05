package service

import (
	"context"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

type SubmitInput struct {
	DatasetVersionID string `json:"dataset_version_id" format:"uuid"`
	CaseID           string `json:"case_id" pattern:"^[a-z0-9][a-z0-9-]{0,63}$"`
	ProfileID        string `json:"profile_id" format:"uuid"`
}

func (s *Service) Submit(ctx context.Context, key string, input SubmitInput) (CreatedResponse, error) {
	var err error
	if input.DatasetVersionID, err = normalizeID(input.DatasetVersionID); err != nil {
		return CreatedResponse{}, err
	}
	if input.ProfileID, err = normalizeID(input.ProfileID); err != nil {
		return CreatedResponse{}, err
	}
	return s.idempotent(ctx, "POST /api/v1/tasks", key, input, func(tx pgx.Tx) (Created, error) { return s.SubmitTx(ctx, tx, input) })
}

// SubmitTx is shared by single-task and atomic batch submission.
func (s *Service) SubmitTx(ctx context.Context, tx pgx.Tx, input SubmitInput) (Created, error) {
	st := store.New(tx)
	d, err := st.Dataset(ctx, input.DatasetVersionID)
	if err != nil {
		return Created{}, err
	}
	if _, err = d.Case(input.CaseID); err != nil {
		return Created{}, problem(422, "invalid_case", "case is not registered in this dataset version")
	}
	p, err := st.Profile(ctx, input.ProfileID)
	if err != nil {
		return Created{}, err
	}
	if err = s.allowed(p); err != nil {
		return Created{}, err
	}
	t, err := st.CreateTask(ctx, d.ID, input.CaseID, p.ID)
	if err != nil {
		return Created{}, err
	}
	return s.enqueue(ctx, tx, t, p.SourceKind)
}

func (s *Service) allowed(p domain.Profile) error {
	if !p.Enabled {
		return problem(422, "profile_disabled", "profile is disabled")
	}
	if p.SourceKind == "real" && !s.RealRunsEnabled {
		return problem(409, "real_runs_disabled", "real execution is disabled")
	}
	return nil
}
func (s *Service) enqueue(ctx context.Context, tx pgx.Tx, t domain.Task, kind string) (Created, error) {
	a, err := store.CreateAttempt(ctx, tx, t.ID, s.deployment())
	if err != nil {
		return Created{}, err
	}
	job, err := s.Queue.InsertTx(ctx, tx, queue.ExecuteAttemptArgs{AttemptID: a.ID}, &river.InsertOpts{Queue: queue.Name(s.deployment())})
	if err != nil {
		return Created{}, err
	}
	if err = store.New(tx).BindJob(ctx, a.ID, job.Job.ID); err != nil {
		return Created{}, err
	}
	return Created{TaskID: t.ID, AttemptID: a.ID, State: domain.Queued, SourceKind: kind}, nil
}
