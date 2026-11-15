//go:build integration

package testutil

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

func Database(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	url := os.Getenv("ACP_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("ACP_TEST_DATABASE_URL must name an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := platform.OpenPool(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := "acp_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if _, err := admin.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	return pool, ctx
}

type Env struct {
	Service  *service.Service
	Dataset  domain.Dataset
	Profiles []domain.Profile
	Context  context.Context
	Root     string
}

func New(t *testing.T) *Env {
	t.Helper()
	pool, ctx := Database(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	client, err := queue.NewInsertClient(pool)
	if err != nil {
		t.Fatal(err)
	}
	d, profiles, err := store.New(pool).SeedMVP(ctx, "sha256:"+strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	s := service.New(config.Config{DataRoot: root, V2SubmissionsEnabled: true}, pool)
	s.Queue = client
	s.Runner = &runner.Fake{DataRoot: root}
	return &Env{s, d, profiles, ctx, root}
}
func (e *Env) Input(index int) service.SubmitInput {
	return service.SubmitInput{DatasetVersionID: e.Dataset.ID, CaseID: e.Dataset.Manifest.Tasks[index].ID, ProfileID: e.Profiles[0].ID}
}
func (e *Env) Start(t *testing.T, executor queue.Executor) *river.Client[pgx.Tx] {
	t.Helper()
	if executor == nil {
		executor = e.Service
	}
	client, err := queue.NewWorkerClient(e.Service.Pool, executor, 2, e.Service.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Start(e.Context); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.StopAndCancel(ctx); err != nil {
			t.Error(err)
		}
	})
	return client
}
func Await(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("timed out waiting for condition")
		}
	}
}
