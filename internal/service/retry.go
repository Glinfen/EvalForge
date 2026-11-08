package service

import (
	"context"
	"encoding/json"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
)

func (s *Service) Retry(ctx context.Context, taskID, key string) (CreatedResponse, error) {
	id, err := normalizeID(taskID)
	if err != nil {
		return CreatedResponse{}, err
	}
	return s.idempotent(ctx, "POST /api/v1/tasks/"+id+"/retry", key, struct{}{}, func(tx pgx.Tx) (Created, error) {
		st := store.New(tx)
		if err := st.LockTask(ctx, id); err != nil {
			return Created{}, err
		}
		task, err := st.Task(ctx, id)
		if err != nil {
			return Created{}, err
		}
		if task.ProtocolMajor == 2 {
			return Created{}, problem(404, "not_found", "resource not found")
		}
		attempts, err := st.Attempts(ctx, id)
		if err != nil {
			return Created{}, err
		}
		// Only confirmed-stopped executions can enter terminal business states.
		// cleanup_required remains active and therefore cannot be retried.
		if len(attempts) == 0 || !attempts[0].State.Terminal() {
			return Created{}, store.ErrConflict
		}
		var snap domain.Snapshot
		if err = json.Unmarshal(task.InputSnapshot, &snap); err != nil {
			return Created{}, err
		}
		p, err := st.Profile(ctx, task.ProfileID)
		if err != nil {
			return Created{}, err
		}
		if err = s.allowed(p); err != nil {
			return Created{}, err
		}
		// Never rebuild the snapshot from a newer profile revision.
		return s.enqueue(ctx, tx, task, snap.SourceKind)
	})
}
