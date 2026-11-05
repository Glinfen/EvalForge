//go:build integration

package store_test

import (
	"agentcontrolplane/datasets"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func integrationPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	url := os.Getenv("ACP_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("ACP_TEST_DATABASE_URL is required (dedicated test database)")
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

func TestMVPStorage(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	if err := platform.CheckSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	s := store.New(pool)
	image := "sha256:" + strings.Repeat("a", 64)
	d, profiles, err := s.SeedMVP(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	d2, p2, err := s.SeedMVP(ctx, image)
	if err != nil || d.ID != d2.ID || profiles[0].ID != p2[0].ID {
		t.Fatalf("seed not idempotent: %v", err)
	}
	read, err := s.Dataset(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Manifest.Tasks) != 6 {
		t.Fatal("expected six cases")
	}
	for _, c := range read.Manifest.Tasks {
		if _, err = read.Case(c.ID); err != nil {
			t.Fatal(err)
		}
	}
	raw, source, err := datasets.MVP()
	if err != nil {
		t.Fatal(err)
	}
	var changed map[string]any
	if err = json.Unmarshal(raw, &changed); err != nil {
		t.Fatal(err)
	}
	changed["tasks"].([]any)[0].(map[string]any)["goal"] = "changed goal"
	modified, _ := json.Marshal(changed)
	if _, err = s.SeedDataset(ctx, modified, source); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("content drift not rejected: %v", err)
	}
	changed["revision"] = "hidden-test-version"
	changed["tasks"].([]any)[0].(map[string]any)["hidden_tests"] = []any{map[string]any{"source": "secret.py"}}
	modified, _ = json.Marshal(changed)
	if _, err = s.SeedDataset(ctx, modified, source); err == nil {
		t.Fatal("hidden tests accepted")
	}
	profile := profiles[0]
	profile.Config.Budget.MaxSteps = 8
	if _, err = s.SeedProfile(ctx, profile); !errors.Is(err, store.ErrConflict) {
		t.Fatal("profile drift accepted")
	}
	task, err := s.CreateTask(ctx, d.ID, d.Manifest.Tasks[0].ID, profiles[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	profile.Revision = "2"
	pnew, err := s.SeedProfile(ctx, profile)
	if err != nil {
		t.Fatal(err)
	}
	if pnew.ID == profiles[0].ID {
		t.Fatal("revision reused ID")
	}
	saved, err := s.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	canon, err := domain.CanonicalJSON(saved.InputSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if domain.SHA256(canon) != task.InputSHA256 {
		t.Fatal("snapshot fingerprint changed")
	}
	var snap domain.Snapshot
	if err = json.Unmarshal(canon, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Config.Budget.MaxSteps != 24 {
		t.Fatal("new profile changed existing task budget")
	}
	if output := os.Getenv("ACP_TEST_RUN_INPUT_PATH"); output != "" {
		input := map[string]any{"protocol_version": "1.0", "task_id": task.ID, "attempt_id": uuid.NewString(), "input_sha256": task.InputSHA256, "snapshot": json.RawMessage(canon)}
		bytes, err := domain.CanonicalJSON(input)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(output, bytes, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `UPDATE tasks SET input_sha256=$2 WHERE id=$1`, task.ID, strings.Repeat("b", 64)); err == nil {
		t.Fatal("task snapshot mutable")
	}
	if _, err = pool.Exec(ctx, `UPDATE agent_profiles SET config_json='{}' WHERE id=$1`, profiles[0].ID); err == nil {
		t.Fatal("profile mutable")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := store.CreateAttempt(ctx, tx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO attempts(id,task_id,ordinal,state) VALUES($1,$2,2,'invalid')`, uuid.NewString(), task.ID); err == nil {
		t.Fatal("invalid state accepted")
	}
	if _, err = pool.Exec(ctx, `INSERT INTO attempts(id,task_id,ordinal) VALUES($1,$2,2)`, uuid.NewString(), task.ID); err == nil {
		t.Fatal("two active attempts accepted")
	}
	if err = s.MarkRunning(ctx, attempt.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, attempt.ID, domain.Succeeded, domain.Passed, nil, json.RawMessage(`{"cost_usd":null}`), json.RawMessage(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, attempt.ID, domain.Failed, domain.Error, nil, nil, nil); !errors.Is(err, store.ErrState) {
		t.Fatal("terminal overwritten")
	}
	if _, err = pool.Exec(ctx, `INSERT INTO attempts(id,task_id,ordinal) VALUES($1,$2,1)`, uuid.NewString(), task.ID); err == nil {
		t.Fatal("duplicate ordinal accepted")
	}
	// Actual PostgreSQL row locks and partial unique index serialize two reruns.
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, err := pool.Begin(ctx)
			if err != nil {
				results <- err
				return
			}
			defer tx.Rollback(ctx)
			_, err = store.CreateAttempt(ctx, tx, task.ID)
			if err == nil {
				err = tx.Commit(ctx)
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, store.ErrConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("concurrent attempts: success=%d conflict=%d", success, conflict)
	}
	var activeID string
	if err = pool.QueryRow(ctx, `SELECT id FROM attempts WHERE task_id=$1 AND ordinal=2`, task.ID).Scan(&activeID); err != nil {
		t.Fatal(err)
	}
	if err = s.RequestCancellation(ctx, activeID); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, activeID, domain.Succeeded, domain.Passed, nil, nil, nil); !errors.Is(err, store.ErrState) {
		t.Fatal("completion beat committed cancellation")
	}
	if err = s.MarkCleanupRequired(ctx, activeID); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, activeID, domain.Cancelled, domain.NotRun, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Queue history is deliberately not a foreign-key dependency.
	if _, err = pool.Exec(ctx, `INSERT INTO attempts(id,task_id,ordinal,river_job_id) VALUES($1,$2,3,99999999)`, uuid.NewString(), task.ID); err != nil {
		t.Fatal(err)
	}
}
