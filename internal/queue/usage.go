package queue

import (
	"context"
	"github.com/riverqueue/river"
)

type UsageReconciler interface{ ReconcileUsage(context.Context) error }
type UsageArgs struct{}

func (UsageArgs) Kind() string { return "reconcile_usage_v1" }

type usageWorker struct {
	river.WorkerDefaults[UsageArgs]
	backend UsageReconciler
}

func (w *usageWorker) Work(ctx context.Context, _ *river.Job[UsageArgs]) error {
	return w.backend.ReconcileUsage(ctx)
}
