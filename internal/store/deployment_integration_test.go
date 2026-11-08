//go:build integration

package store_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestDeploymentMigrationPreservesExistingEvidence(t *testing.T) {
	pool, ctx := integrationPool(t)
	raw, err := migrations.Files.ReadFile("00001_mvp.sql")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, fstest.MapFS{"00001_mvp.sql": &fstest.MapFile{Data: raw}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	dataset, profiles, err := st.SeedMVP(ctx, "sha256:"+strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	// Construct the pre-upgrade row with the historical schema. Current store
	// queries intentionally require migrations.Version before serving requests.
	snapshot, hash, err := domain.BuildSnapshot(dataset, dataset.Manifest.Tasks[0].ID, profiles[0])
	if err != nil {
		t.Fatal(err)
	}
	task := domain.Task{ID: uuid.NewString()}
	if _, err = pool.Exec(ctx, `INSERT INTO tasks(id,dataset_version_id,case_id,profile_id,input_snapshot,input_sha256) VALUES($1,$2,$3,$4,$5,$6)`, task.ID, dataset.ID, dataset.Manifest.Tasks[0].ID, profiles[0].ID, snapshot, hash); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if _, err = pool.Exec(ctx, "INSERT INTO attempts(id,task_id,ordinal,state,error_category,finished_at) VALUES($1,$2,1,'failed','previous_failure',now())", id, task.ID); err != nil {
		t.Fatal(err)
	}
	if err = platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err = platform.CheckSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	a, err := st.Attempt(ctx, id)
	if err != nil || a.DeploymentID != "mvp" || a.ErrorCategory == nil || *a.ErrorCategory != "previous_failure" {
		t.Fatal("upgrade changed historical evidence")
	}
	if _, err = pool.Exec(ctx, "UPDATE attempts SET deployment_id='other' WHERE id=$1", id); err == nil {
		t.Fatal("deployment ownership can be rewritten")
	}
	active := uuid.NewString()
	if _, err = pool.Exec(ctx, "INSERT INTO attempts(id,task_id,ordinal,state,started_at,launch_requested_at) VALUES($1,$2,2,'running',now(),now())", active, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "UPDATE attempts SET launch_requested_at=NULL WHERE id=$1", active); err == nil {
		t.Fatal("launch intent can be erased")
	}
}
