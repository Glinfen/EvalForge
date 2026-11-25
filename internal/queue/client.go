package queue

import (
	"agentcontrolplane/internal/domain"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

const (
	JobTimeout  = time.Duration(domain.MaxHardMS+domain.CleanupGraceMS)*time.Millisecond + time.Minute
	RescueAfter = JobTimeout + 2*time.Minute
	MaxAttempts = 3
)

func Config(pool *pgxpool.Pool) *river.Config {
	return &river.Config{
		JobTimeout: JobTimeout, RescueStuckJobsAfter: RescueAfter, MaxAttempts: MaxAttempts,
		CompletedJobRetentionPeriod: 7 * 24 * time.Hour, CancelledJobRetentionPeriod: 7 * 24 * time.Hour,
		DiscardedJobRetentionPeriod: 7 * 24 * time.Hour, Logger: slog.Default(),
		// A single explicit search_path is also used by isolated integration tests.
		Schema: pool.Config().ConnConfig.RuntimeParams["search_path"],
	}
}

func NewInsertClient(pool *pgxpool.Pool) (*river.Client[pgx.Tx], error) {
	return river.NewClient(riverpgxv5.New(pool), Config(pool))
}

func Name(deployment string) string {
	if deployment == "" || deployment == "mvp" {
		return river.QueueDefault
	}
	return "acp-" + deployment
}

func NewWorkerClient(pool *pgxpool.Pool, executor Executor, concurrency int, deployment ...string) (*river.Client[pgx.Tx], error) {
	c := Config(pool)
	name := river.QueueDefault
	if len(deployment) > 0 {
		name = Name(deployment[0])
	}
	c.Queues = map[string]river.QueueConfig{name: {MaxWorkers: concurrency}}
	c.Workers = river.NewWorkers()
	if a, ok := executor.(Analyst); ok {
		c.Queues[name+"-analysis"] = river.QueueConfig{MaxWorkers: 1}
		river.AddWorker(c.Workers, &analysisWorker{analyst: a})
	}
	river.AddWorker(c.Workers, &ExecuteAttemptWorker{Executor: executor})
	if p, ok := executor.(ResourcePreparer); ok {
		river.AddWorker(c.Workers, &preparationWorker{preparer: p})
	}
	if v2, ok := executor.(ExecutorV2); ok {
		river.AddWorker(c.Workers, &ExecuteAttemptV2Worker{Executor: v2})
	}
	if grader, ok := executor.(Grader); ok {
		river.AddWorker(c.Workers, &GradeWorker{Grader: grader})
	}
	if backend, ok := executor.(UsageReconciler); ok {
		river.AddWorker(c.Workers, &usageWorker{backend: backend})
		c.PeriodicJobs = []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) {
			return UsageArgs{}, &river.InsertOpts{Queue: name}
		}, &river.PeriodicJobOpts{RunOnStart: true})}
	}
	return river.NewClient(riverpgxv5.New(pool), c)
}
