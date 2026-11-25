package queue

import (
	"context"
	"github.com/riverqueue/river"
)

type AnalysisArgs struct {
	ID string `json:"id"`
}

func (AnalysisArgs) Kind() string             { return "assessment_analysis_v1" }
func AssistantQueue(deployment string) string { return Name(deployment) + "-analysis" }

type Analyst interface {
	ExecuteAnalysis(context.Context, string) error
}
type analysisWorker struct {
	river.WorkerDefaults[AnalysisArgs]
	analyst Analyst
}

func (w *analysisWorker) Work(ctx context.Context, j *river.Job[AnalysisArgs]) error {
	return w.analyst.ExecuteAnalysis(ctx, j.Args.ID)
}
