package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fakeReadiness struct{}

func (fakeReadiness) HasCredential(string) bool { return false }
func (fakeReadiness) CheckResources(context.Context, []string) (string, []string) {
	return "ready", nil
}

type fixture struct {
	service                   *service.Service
	ids                       []string
	input                     service.ExperimentInput
	key, experiment, artifact string
}

// A fresh search_path isolates business and River tables even when the test
// database is shared. Only the randomly allocated schema is ever dropped.
func isolated(ctx context.Context, raw string, run func(workload, observer *pgxpool.Pool) error) (err error) {
	if raw == "" {
		return errors.New("set ACP_TEST_DATABASE_URL to a dedicated test database")
	}
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		return errors.New("invalid test database URL")
	}
	adminConfig := cfg.Copy()
	adminConfig.MaxConns, adminConfig.MinConns, adminConfig.MinIdleConns = 1, 0, 0
	admin, err := pgxpool.NewWithConfig(ctx, adminConfig)
	if err != nil {
		return errors.New("test database unavailable")
	}
	defer admin.Close()
	schema := "acp_bench_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, dropErr := admin.Exec(cleanup, "DROP SCHEMA "+ident+" CASCADE")
		err = errors.Join(err, dropErr)
	}()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.ConnConfig.Tracer = timingTracer()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err = platform.Migrate(ctx, pool); err != nil {
		return err
	}
	return run(pool, admin)
}

// Both topologies preload using the full budget. In split mode the original
// pool is closed before the API and producer open their own connections.
func mixedPools(ctx context.Context, preload *pgxpool.Pool, apiConns int) (writer, api *pgxpool.Pool, err error) {
	cfg := preload.Config()
	if apiConns == 0 {
		return preload, preload, nil
	}
	preload.Close()
	open := func(maxConns int32) (*pgxpool.Pool, error) {
		c := cfg.Copy()
		c.MaxConns = maxConns
		c.MinConns = min(c.MinConns, maxConns)
		c.MinIdleConns = min(c.MinIdleConns, maxConns)
		return pgxpool.NewWithConfig(ctx, c)
	}
	writer, err = open(cfg.MaxConns - int32(apiConns))
	if err != nil {
		return nil, nil, err
	}
	api, err = open(int32(apiConns))
	if err != nil {
		writer.Close()
		return nil, nil, err
	}
	return writer, api, nil
}

func fixtureService(pool *pgxpool.Pool, root string) (*service.Service, error) {
	client, err := queue.NewInsertClient(pool)
	if err != nil {
		return nil, err
	}
	return &service.Service{Pool: pool, Queue: client, DataRoot: root}, nil
}

func setup(ctx context.Context, pool *pgxpool.Pool, root, catalogPath string, count int) (fixture, error) {
	var f fixture
	raw, err := os.ReadFile(catalogPath)
	if err != nil {
		return f, err
	}
	var c domain.CatalogRegistration
	if err = domain.DecodeStrict(raw, &c); err != nil {
		return f, err
	}
	if len(c.Profiles) != 1 || c.Profiles[0].SourceKind != "fake" || len(c.Datasets) != 1 {
		return f, errors.New("expected fixed fake fixture")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return f, err
	}
	defer tx.Rollback(ctx)
	if _, err = store.New(tx).ImportCatalog(ctx, c); err != nil {
		return f, err
	}
	if err = tx.Commit(ctx); err != nil {
		return f, err
	}
	f.service, err = fixtureService(pool, root)
	if err != nil {
		return f, err
	}
	if err = f.service.RefreshReadiness(ctx, fakeReadiness{}); err != nil {
		return f, err
	}
	catalog, err := f.service.CatalogV2(ctx)
	if err != nil {
		return f, err
	}
	f.input = service.ExperimentInput{Name: "tracebench", PreflightInput: service.PreflightInput{DatasetVersionID: catalog.Datasets[0].ID, CaseIDs: catalog.Datasets[0].CaseIDs, ProfileIDs: []string{catalog.Profiles[0].ID}}}
	for range count {
		key := uuid.NewString()
		ex, err := f.service.CreateExperiment(ctx, key, f.input)
		if err != nil {
			return f, err
		}
		page, err := f.service.ExperimentSamples(ctx, ex.Body.ExperimentID, service.PageInput{})
		if err != nil {
			return f, err
		}
		if len(page.Items) != 1 || len(page.Items[0].Attempts) != 1 {
			return f, errors.New("unexpected synthetic sample count")
		}
		f.ids = append(f.ids, page.Items[0].Attempts[0].ID)
		f.key, f.experiment = key, ex.Body.ExperimentID
	}
	return f, nil
}

func (f *fixture) publish(ctx context.Context, size int) error {
	owner := domain.Owner{Kind: "attempt", ID: f.ids[0]}
	root := filepath.Join(f.service.DataRoot, "mvp", "attempt", owner.ID)
	if err := os.MkdirAll(filepath.Join(root, "shared"), 0700); err != nil {
		return err
	}
	data := bytes.Repeat([]byte("x"), size)
	if err := os.WriteFile(filepath.Join(root, "shared", "fixture.bin"), data, 0600); err != nil {
		return err
	}
	f.artifact = uuid.NewString()
	a := domain.ArtifactV2{ID: f.artifact, Owner: owner, Role: "raw_trace", Path: "published/" + f.artifact, Size: int64(size), SHA256: domain.SHA256(data), State: "published", RedactionVersion: "synthetic"}
	if err := artifacts.Publish(root, "shared/fixture.bin", a); err != nil {
		return err
	}
	return store.RegisterArtifact(ctx, f.service.Pool, a)
}

func writeJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0600)
}
