package queue

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

type GradeArgs struct {
	GradeID string `json:"grade_run_id"`
}

func (GradeArgs) Kind() string { return "grade_v2" }

type Grader interface {
	ExecuteGrade(context.Context, string, int64, Complete) error
}
type GradeWorker struct {
	river.WorkerDefaults[GradeArgs]
	Grader Grader
}

func (w *GradeWorker) Work(ctx context.Context, job *river.Job[GradeArgs]) error {
	return w.Grader.ExecuteGrade(ctx, job.Args.GradeID, job.ID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job)
		return err
	})
}
