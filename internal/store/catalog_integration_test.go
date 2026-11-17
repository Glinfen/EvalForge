//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func readCatalog(t *testing.T, name string) domain.CatalogRegistration {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/vnext/catalog/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var c domain.CatalogRegistration
	if err = domain.DecodeStrict(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}
func importCatalog(ctx context.Context, pool *pgxpool.Pool, c domain.CatalogRegistration) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = store.New(tx).ImportCatalog(ctx, c); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func TestNativeInventoryOnlyRegistration(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	fixture := readCatalog(t, "fake")
	fixture.Profiles, fixture.Evaluators = nil, nil
	manifest := &fixture.Datasets[0].Manifest
	manifest.Tasks = []domain.CaseV2{}
	manifest.Harbor = &domain.HarborInventory{Source: "upstream/tasks@1", Members: []domain.HarborMember{
		{ID: "no-image", State: "blocked", Reason: "image_required", VerifierMode: "shared"},
	}}
	if err := importCatalog(ctx, pool, fixture); err != nil {
		t.Fatal(err)
	}
	if err := importCatalog(ctx, pool, fixture); err != nil {
		t.Fatal(err)
	}
	datasets, err := store.New(pool).DatasetsV2(ctx)
	if err != nil || len(datasets) != 1 || len(datasets[0].Manifest.Tasks) != 0 ||
		datasets[0].Manifest.Harbor == nil || datasets[0].Manifest.Harbor.Members[0].Reason != "image_required" {
		t.Fatal("inventory-only version did not round trip", datasets, err)
	}
	manifest.Harbor.Members[0].State = "prepared"
	if err := importCatalog(ctx, pool, fixture); err == nil {
		t.Fatal("member without executable task was accepted")
	}
}

func TestCatalogRegistrationAtomicity(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	fixture := readCatalog(t, "fake")
	// Same administrator file can be submitted concurrently without duplicates.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- importCatalog(ctx, pool, fixture) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	counts := func(wantPrep int) {
		t.Helper()
		for table, want := range map[string]int{"dataset_versions": 1, "agent_profiles": 1, "evaluator_revisions": 1, "profile_preparations": wantPrep} {
			var count int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != want {
				t.Fatalf("%s count %d want %d: %v", table, count, want, err)
			}
		}
	}
	counts(1)
	for _, kind := range []string{"profile", "dataset", "dataset role", "regression lineage", "evaluator", "evaluator identity", "missing binding", "ambiguous evidence"} {
		t.Run(kind, func(t *testing.T) {
			c := readCatalog(t, "fake")
			// This new evaluator is written first; it must be rolled back on any later failure.
			extra := c.Evaluators[0]
			extra.ID = "00000000-0000-4000-8000-000000000099"
			extra.Name = "rolled-back"
			c.Evaluators = append([]domain.EvaluatorRevision{extra}, c.Evaluators...)
			switch kind {
			case "profile":
				c.Profiles[0].Config.Network = !c.Profiles[0].Config.Network
			case "dataset":
				c.Datasets[0].SourceSHA256 = strings.Repeat("d", 64)
			case "dataset role":
				c.Datasets[0].Role = "independent_evaluation"
			case "regression lineage":
				c.Datasets[0].Role = domain.RegressionRole
			case "evaluator":
				c.Evaluators[1].CodeSHA256 = strings.Repeat("d", 64)
			case "evaluator identity":
				c.Evaluators[1].Name = "conflicting-name"
			case "missing binding":
				c.Profiles[0].Preparation.Evidence.DatasetManifestSHA256s = []string{strings.Repeat("0", 64)}
			case "ambiguous evidence":
				c.Profiles[0].Preparation.State = "disabled"
			}
			if err := importCatalog(ctx, pool, c); err == nil {
				t.Fatal("conflict accepted")
			}
			counts(1)
		})
	}
	fixture.Profiles[0].Preparation.State = "disabled"
	fixture.Profiles[0].Preparation.CheckedAt = fixture.Profiles[0].Preparation.CheckedAt.Add(time.Second)
	if err := importCatalog(ctx, pool, fixture); err != nil {
		t.Fatal(err)
	}
	counts(2)
	st := store.New(pool)
	profiles, err := st.ProfilesV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prep, err := st.Preparation(ctx, profiles[0])
	if err != nil || prep.State != "disabled" {
		t.Fatal(prep, err)
	}
	rejectSQL(t, pool, ctx, "UPDATE profile_preparations SET state='verified'")
	rejectSQL(t, pool, ctx, "DELETE FROM profile_preparations")
	rejectSQL(t, pool, ctx, `INSERT INTO profile_preparations(id,profile_id,config_sha256,executor_image,adapter_version,state,evidence,checked_at) SELECT gen_random_uuid(),profile_id,config_sha256,executor_image,'other','prepared',evidence,checked_at+interval '1 hour' FROM profile_preparations LIMIT 1`)
}

type catalogProbe struct {
	credentialCalls int
	resources       string
	images          []string
}

func (p *catalogProbe) HasCredential(string) bool { p.credentialCalls++; return false }
func (p *catalogProbe) CheckResources(_ context.Context, images []string) (string, []string) {
	p.images = append(p.images, images...)
	return p.resources, []string{}
}

func TestCatalogWorkerPreflightHTTP(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := importCatalog(ctx, pool, readCatalog(t, "fake")); err != nil {
		t.Fatal(err)
	}
	s := &service.Service{Pool: pool, DeploymentID: "catalog-integration"}
	probe := &catalogProbe{resources: "ready"}
	st := store.New(pool)
	profiles, err := st.ProfilesV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	datasets, err := st.DatasetsV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := service.PreflightInput{DatasetVersionID: datasets[0].ID, ProfileIDs: []string{profiles[0].ID}, CaseIDs: []string{datasets[0].Manifest.Tasks[0].ID}}
	check := func(ready bool, code string) {
		t.Helper()
		out, err := s.Preflight(ctx, in)
		if err != nil || out.Ready != ready {
			t.Fatalf("%+v %v", out, err)
		}
		if code != "" {
			found := false
			for _, issue := range out.Errors {
				found = found || issue.Code == code
			}
			if !found {
				t.Fatal(code, out)
			}
		}
	}
	check(false, "worker_unavailable")
	if err := s.RefreshReadiness(ctx, probe); err != nil {
		t.Fatal(err)
	}
	check(true, "")
	if probe.credentialCalls != 0 || len(probe.images) == 0 {
		t.Fatal("fake loaded credentials or skipped resource checks")
	}
	// A late unhealthy observation cannot replace the current snapshot.
	current, err := st.Readiness(ctx, s.DeploymentID, profiles[0])
	if err != nil {
		t.Fatal(err)
	}
	late := *current
	late.CheckedAt = late.CheckedAt.Add(-time.Minute)
	late.CredentialState = "unconfigured"
	if err = st.PutReadiness(ctx, late); err != nil {
		t.Fatal(err)
	}
	check(true, "")
	wrong := *current
	wrong.AdapterVersion = "other"
	if err = st.PutReadiness(ctx, wrong); err == nil {
		t.Fatal("wrong adapter accepted")
	}
	s.DeploymentID = "other-deployment"
	check(false, "worker_unavailable")
	s.DeploymentID = current.DeploymentID
	// No provider calls are needed: HTTP reads only persisted evidence.
	server, err := api.NewServer("catalog-test-token", s, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(in)
	for _, tc := range []struct{ method, path, body string }{{"GET", "/api/v2/catalog", ""}, {"POST", "/api/v2/preflight", string(raw)}} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer catalog-test-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.Handler.ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"ready":true`) {
			t.Fatal(w.Code, w.Body.String())
		}
		for _, private := range []string{"credential_ref", "executor_image", "task_path", "/data/"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("private data in API", private)
			}
		}
	}
	// A new append invalidates old resource evidence even though config is immutable.
	c := readCatalog(t, "fake")
	c.Profiles[0].Preparation.CheckedAt = c.Profiles[0].Preparation.CheckedAt.Add(time.Second)
	if err = importCatalog(ctx, pool, c); err != nil {
		t.Fatal(err)
	}
	check(false, "worker_unavailable")
	if err = s.RefreshReadiness(ctx, probe); err != nil {
		t.Fatal(err)
	}
	check(true, "")
	probe.resources = "not_ready"
	if err = s.RefreshReadiness(ctx, probe); err != nil {
		t.Fatal(err)
	}
	check(false, "resources_unavailable")
	real := readCatalog(t, "prepared-real")
	if err = importCatalog(ctx, pool, real); err != nil {
		t.Fatal(err)
	}
	if err = s.RefreshReadiness(ctx, probe); err != nil {
		t.Fatal(err)
	}
	if probe.credentialCalls != 1 {
		t.Fatal("real credential allowlist not checked")
	}
	var realID string
	profiles, _ = st.ProfilesV2(ctx)
	for _, p := range profiles {
		if p.SourceKind == "real" {
			realID = p.ID
		}
	}
	in.ProfileIDs = []string{realID}
	check(false, "credentials_missing")
	check(false, "template_unverified")
}
