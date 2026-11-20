package queue

import (
	"context"
	"github.com/riverqueue/river"
)

type PreparationArgs struct {
	ID string `json:"id"`
}

func (PreparationArgs) Kind() string { return "harbor_preparation_v1" }

type ResourcePreparer interface {
	ExecutePreparation(context.Context, string, bool) error
}
type preparationWorker struct {
	river.WorkerDefaults[PreparationArgs]
	preparer ResourcePreparer
}

func (w *preparationWorker) Work(ctx context.Context, job *river.Job[PreparationArgs]) error {
	return w.preparer.ExecutePreparation(ctx, job.Args.ID, job.Attempt >= job.MaxAttempts)
}
