package queue

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

type Complete func(context.Context, pgx.Tx) error

// The adapter depends on this interface, avoiding a queue/service import cycle.
type Executor interface {
	ExecuteAttempt(context.Context, string, int64, Complete) error
}

type ExecuteAttemptWorker struct {
	river.WorkerDefaults[ExecuteAttemptArgs]
	Executor Executor
}

func (w *ExecuteAttemptWorker) Work(ctx context.Context, job *river.Job[ExecuteAttemptArgs]) error {
	return w.Executor.ExecuteAttempt(ctx, job.Args.AttemptID, job.ID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job)
		return err
	})
}
