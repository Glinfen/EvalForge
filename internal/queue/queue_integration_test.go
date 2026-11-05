//go:build integration

package queue_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

func terminal(t *testing.T, e *testutil.Env, id string) domain.Attempt {
	t.Helper()
	var a domain.Attempt
	testutil.Await(t, func() bool {
		var err error
		a, err = store.New(e.Service.Pool).Attempt(e.Context, id)
		return err == nil && a.State.Terminal()
	})
	return a
}
func created(t *testing.T, e *testutil.Env, index int, key string) service.Created {
	t.Helper()
	r, err := e.Service.Submit(e.Context, key, e.Input(index))
	if err != nil {
		t.Fatal(err)
	}
	return r.Body
}
func count(t *testing.T, e *testutil.Env, table string) int {
	t.Helper()
	var n int
	if err := e.Service.Pool.QueryRow(e.Context, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTransactionalEnqueueAndBusinessFailure(t *testing.T) {
	e := testutil.New(t)
	tx, err := e.Service.Pool.Begin(e.Context)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Service.SubmitTx(e.Context, tx, e.Input(0)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(e.Context); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"tasks", "attempts", "river_job", "api_idempotency"} {
		if count(t, e, table) != 0 {
			t.Fatalf("rollback left %s", table)
		}
	}
	jobs := []service.Created{created(t, e, 0, "pass"), created(t, e, 1, "test-fail"), created(t, e, 2, "protocol-fail")}
	client := e.Start(t, nil)
	for i, r := range jobs {
		a := terminal(t, e, r.AttemptID)
		if i == 0 && (a.State != domain.Succeeded || a.Verdict != domain.Passed) {
			t.Fatal(a)
		}
		if i == 1 && (a.State != domain.Succeeded || a.Verdict != domain.TestFailed) {
			t.Fatal(a)
		}
		if i == 2 && (a.State != domain.Failed || a.ErrorCategory == nil || *a.ErrorCategory != "protocol_error") {
			t.Fatal(a)
		}
		job, err := client.JobGet(e.Context, *a.RiverJobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.State != rivertype.JobStateCompleted || job.Attempt != 1 || job.MaxAttempts != 3 {
			t.Fatalf("business result triggered queue retry: %+v", job)
		}
		var args map[string]any
		if err = json.Unmarshal(job.EncodedArgs, &args); err != nil {
			t.Fatal(err)
		}
		if len(args) != 1 || args["attempt_id"] != a.ID {
			t.Fatal("job carries more than attempt identity")
		}
		if _, err = client.JobDelete(e.Context, job.ID); err != nil {
			t.Fatal(err)
		}
		view, err := e.Service.Attempt(e.Context, a.ID)
		if err != nil || view.Result == nil {
			t.Fatalf("result depended on queue history: %v", err)
		}
	}
	if count(t, e, "river_job") != 0 || count(t, e, "attempts") != 3 {
		t.Fatal("queue cleanup deleted business evidence")
	}
}

type executeFunc func(context.Context, string, int64, queue.Complete) error

func (f executeFunc) ExecuteAttempt(ctx context.Context, id string, jobID int64, done queue.Complete) error {
	return f(ctx, id, jobID, done)
}

type delayedRetry struct{}

func (delayedRetry) NextRetry(*rivertype.JobRow) time.Time { return time.Now().Add(time.Hour) }

func TestResultReusedAfterFinalizationRollback(t *testing.T) {
	e := testutil.New(t)
	r := created(t, e, 0, "submit")
	var failed atomic.Bool
	executor := executeFunc(func(ctx context.Context, id string, jobID int64, complete queue.Complete) error {
		return e.Service.ExecuteAttempt(ctx, id, jobID, func(ctx context.Context, tx pgx.Tx) error {
			if !failed.Swap(true) {
				return errors.New("injected queue commit failure")
			}
			return complete(ctx, tx)
		})
	})
	cfg := queue.Config(e.Service.Pool)
	cfg.RetryPolicy = delayedRetry{}
	cfg.Queues = map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 1}}
	cfg.Workers = river.NewWorkers()
	river.AddWorker(cfg.Workers, &queue.ExecuteAttemptWorker{Executor: executor})
	client, err := river.NewClient(riverpgxv5.New(e.Service.Pool), cfg)
	if err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobFailed)
	defer unsubscribe()
	if err = client.Start(e.Context); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.StopAndCancel(ctx); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-events:
	case <-time.After(10 * time.Second):
		t.Fatal("expected failed transaction")
	}
	a, err := store.New(e.Service.Pool).Attempt(e.Context, r.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != domain.Running || len(a.Result) > 0 {
		t.Fatal("business terminal update escaped rollback")
	}
	resultPath := filepath.Join(e.Root, a.ID, "output", "result.json")
	before, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(resultPath)
	if _, err = client.JobRetry(e.Context, *a.RiverJobID); err != nil {
		t.Fatal(err)
	}
	a = terminal(t, e, a.ID)
	after, _ := os.ReadFile(resultPath)
	later, _ := os.Stat(resultPath)
	if string(before) != string(after) || !info.ModTime().Equal(later.ModTime()) || a.Ordinal != 1 || count(t, e, "attempts") != 1 {
		t.Fatal("redelivery reran or replaced execution")
	}
	job, err := client.JobGet(e.Context, *a.RiverJobID)
	if err != nil || job.Attempt != 2 {
		t.Fatalf("expected second real River delivery: %v %+v", err, job)
	}
	task, err := store.New(e.Service.Pool).Task(e.Context, a.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := runner.NewExecution(task, a)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	if err = e.Service.Finalize(e.Context, execution, runner.Failure(execution, "late_failure"), func(context.Context, pgx.Tx) error { called = true; return nil }); err != nil || called {
		t.Fatal("late completion overwrote terminal")
	}
	unchanged, _ := store.New(e.Service.Pool).Attempt(e.Context, a.ID)
	if string(unchanged.Result) != string(a.Result) {
		t.Fatal("terminal evidence changed")
	}
}

func TestConcurrentRetryAndReplay(t *testing.T) {
	e := testutil.New(t)
	r := created(t, e, 0, "submit")
	client := e.Start(t, nil)
	terminal(t, e, r.AttemptID)
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Stop(stop); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	responses := make(chan service.CreatedResponse, 8)
	errs := make(chan error, 8)
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			response, err := e.Service.Retry(e.Context, r.TaskID, "same-retry-key")
			responses <- response
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(responses)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var id string
	for response := range responses {
		if id == "" {
			id = response.Body.AttemptID
		}
		if response.Body.AttemptID != id || response.Status != 202 {
			t.Fatal("retry idempotency changed response")
		}
	}
	if count(t, e, "attempts") != 2 || count(t, e, "river_job") != 2 {
		t.Fatal("concurrent retry duplicated attempt/job")
	}
	if _, err := e.Service.Retry(e.Context, r.TaskID, "different-retry-key"); err == nil {
		t.Fatal("active rerun accepted")
	}
	task, err := e.Service.Task(e.Context, r.TaskID)
	if err != nil || len(task.Attempts) != 2 || task.LatestAttempt.Ordinal != 2 {
		t.Fatalf("invalid attempt history: %v %+v", err, task)
	}
	if _, err = e.Service.Cancel(e.Context, id); err != nil {
		t.Fatal(err)
	}
	// Distinct keys must also serialize behind the Task row, with one winner.
	var winners atomic.Int32
	distinctErrors := make(chan error, 8)
	start = make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := e.Service.Retry(e.Context, r.TaskID, fmt.Sprintf("distinct-%d", i))
			if err == nil {
				winners.Add(1)
				return
			}
			var problem *service.Error
			if !errors.As(err, &problem) || problem.Status != 409 {
				distinctErrors <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(distinctErrors)
	for err := range distinctErrors {
		t.Fatal(err)
	}
	if winners.Load() != 1 || count(t, e, "attempts") != 3 || count(t, e, "river_job") != 3 {
		t.Fatal("distinct retry keys created multiple active attempts")
	}
}

func waitProfile(t *testing.T, e *testutil.Env, seconds int) service.SubmitInput {
	t.Helper()
	p := e.Profiles[0]
	p.Revision = "wait"
	p.Config.Scenarios = map[string]string{e.Dataset.Manifest.Tasks[0].ID: "wait"}
	p.Config.Budget.AgentSeconds = seconds
	p.Config.Budget.VerifierSeconds = 1
	p.Config.Budget.HardSeconds = seconds + 2
	p, err := store.New(e.Service.Pool).SeedProfile(e.Context, p)
	if err != nil {
		t.Fatal(err)
	}
	input := e.Input(0)
	input.ProfileID = p.ID
	return input
}
func TestQueuedAndRunningCancellation(t *testing.T) {
	e := testutil.New(t)
	r := created(t, e, 0, "queued")
	first, err := e.Service.Cancel(e.Context, r.AttemptID)
	if err != nil || first.Status != 202 || first.Attempt.State != domain.Cancelled {
		t.Fatalf("queued cancel: %v %+v", err, first)
	}
	again, err := e.Service.Cancel(e.Context, r.AttemptID)
	if err != nil || again.Status != 200 {
		t.Fatal("terminal cancellation not idempotent")
	}
	queuedJob, err := e.Service.Queue.JobGet(e.Context, *first.Attempt.RiverJobID)
	if err != nil || queuedJob.State != rivertype.JobStateCancelled {
		t.Fatal("queued cancellation did not cancel River")
	}
	waiting, err := e.Service.Submit(e.Context, "waiting", waitProfile(t, e, 30))
	if err != nil {
		t.Fatal(err)
	}
	e.Start(t, nil)
	testutil.Await(t, func() bool {
		a, err := store.New(e.Service.Pool).Attempt(e.Context, waiting.Body.AttemptID)
		return err == nil && a.State == domain.Running
	})
	response, err := e.Service.Cancel(e.Context, waiting.Body.AttemptID)
	if err != nil || response.Status != 202 || response.Attempt.State != domain.Cancelling {
		t.Fatalf("running cancel: %v %+v", err, response)
	}
	finished := terminal(t, e, waiting.Body.AttemptID)
	if finished.State != domain.Cancelled || finished.CancelRequestedAt == nil {
		t.Fatal("running cancel did not await stopped runner")
	}
}

type gatedRunner struct {
	runner.Runner
	ready   chan struct{}
	release chan struct{}
}

func (g *gatedRunner) EnsureResult(ctx context.Context, e runner.Execution) (runner.Result, error) {
	r, err := g.Runner.EnsureResult(ctx, e)
	close(g.ready)
	<-g.release
	return r, err
}
func TestCancellationWinsOverUncommittedResult(t *testing.T) {
	e := testutil.New(t)
	gate := &gatedRunner{Runner: e.Service.Runner, ready: make(chan struct{}), release: make(chan struct{})}
	e.Service.Runner = gate
	var release sync.Once
	defer release.Do(func() { close(gate.release) })
	r := created(t, e, 0, "submit")
	e.Start(t, nil)
	select {
	case <-gate.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("runner never produced result")
	}
	if _, err := e.Service.Cancel(e.Context, r.AttemptID); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(gate.release) })
	a := terminal(t, e, r.AttemptID)
	if a.State != domain.Cancelled {
		t.Fatal("late success overwrote committed cancellation")
	}
	response, err := e.Service.Cancel(e.Context, r.AttemptID)
	if err != nil || response.Status != 200 {
		t.Fatal("terminal result changed")
	}
}

type failedStopRunner struct{ runner.Runner }

func (f failedStopRunner) Stop(context.Context, runner.Execution) (bool, error) {
	return false, errors.New("injected cleanup failure")
}
func TestUnconfirmedCleanupStaysActive(t *testing.T) {
	e := testutil.New(t)
	e.Service.Runner = failedStopRunner{e.Service.Runner}
	r, err := e.Service.Submit(e.Context, "wait", waitProfile(t, e, 30))
	if err != nil {
		t.Fatal(err)
	}
	e.Start(t, nil)
	testutil.Await(t, func() bool {
		a, err := store.New(e.Service.Pool).Attempt(e.Context, r.Body.AttemptID)
		return err == nil && a.State == domain.Running
	})
	if _, err = e.Service.Cancel(e.Context, r.Body.AttemptID); err != nil {
		t.Fatal(err)
	}
	testutil.Await(t, func() bool {
		a, err := store.New(e.Service.Pool).Attempt(e.Context, r.Body.AttemptID)
		return err == nil && a.State == domain.CleanupRequired
	})
	again, err := e.Service.Cancel(e.Context, r.Body.AttemptID)
	if err != nil || again.Status != 202 || again.Attempt.State != domain.CleanupRequired {
		t.Fatalf("repeat cancel hid cleanup failure: %v %+v", err, again)
	}
	if _, err = e.Service.Retry(e.Context, r.Body.TaskID, "blocked"); err == nil {
		t.Fatal("retry accepted while resources are not confirmed stopped")
	}
}

func TestWorkerShutdownIsNotUserCancellation(t *testing.T) {
	e := testutil.New(t)
	input := waitProfile(t, e, 1)
	r, err := e.Service.Submit(e.Context, "wait", input)
	if err != nil {
		t.Fatal(err)
	}
	client := e.Start(t, nil)
	path := filepath.Join(e.Root, r.Body.AttemptID, "output", "started.json")
	testutil.Await(t, func() bool { _, err := os.Stat(path); return err == nil })
	before, _ := os.ReadFile(path)
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = client.StopAndCancel(stop); err != nil {
		t.Fatal(err)
	}
	a, err := store.New(e.Service.Pool).Attempt(e.Context, r.Body.AttemptID)
	if err != nil || a.CancelRequestedAt != nil || a.State == domain.Cancelled {
		t.Fatalf("shutdown became cancellation: %v %+v", err, a)
	}
	if _, err = e.Service.Queue.JobRetry(e.Context, *a.RiverJobID); err != nil {
		t.Fatal(err)
	}
	e.Start(t, nil)
	a = terminal(t, e, a.ID)
	after, _ := os.ReadFile(path)
	if a.State != domain.TimedOut || string(before) != string(after) {
		t.Fatal("restart repeated fake execution")
	}
}
