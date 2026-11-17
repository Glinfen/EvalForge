//go:build integration

package testutil

import (
	"context"
	"os"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HistoricalV2Attempt populates a pre-schema-16 fixture using the original
// catalog columns. Migration tests must not depend on the current catalog view.
func HistoricalV2Attempt(t *testing.T, pool *pgxpool.Pool, ctx context.Context) (domain.DatasetV2, domain.ProfileV2, domain.Task, domain.Attempt) {
	t.Helper()
	read := func(name string) []byte {
		t.Helper()
		raw, err := os.ReadFile("../../testdata/vnext/protocol/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	m, err := domain.ParseDataset(read("dataset.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := m.(domain.ManifestV2)
	raw, err := domain.CanonicalJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	d := domain.DatasetV2{ID: uuid.NewString(), Manifest: manifest, ManifestSHA256: domain.SHA256(raw), SourceSHA256: strings.Repeat("a", 64)}
	exec(`INSERT INTO dataset_versions(id,name,version,manifest_sha256,source_sha256,manifest_json,protocol_major)
		VALUES($1,$2,$3,$4,$5,$6,2)`, d.ID, manifest.SuiteID, manifest.Revision, d.ManifestSHA256, d.SourceSHA256, raw)
	config, err := domain.ParseProfile(read("profile.json"), "fake")
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.New(pool).SeedProfileV2(ctx, domain.ProfileV2{Name: "historical-v2", Revision: "1", Config: config.(domain.ProfileConfigV2), SourceKind: "fake", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	task := domain.Task{ID: uuid.NewString(), DatasetVersionID: d.ID, ProfileID: p.ID, CaseID: manifest.Tasks[0].ID, ProtocolMajor: 2}
	task.InputSnapshot, task.InputSHA256, err = domain.BuildSnapshotV2(d, task.CaseID, p)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO tasks(id,dataset_version_id,case_id,profile_id,input_snapshot,input_sha256,protocol_major)
		VALUES($1,$2,$3,$4,$5,$6,2)`, task.ID, d.ID, task.CaseID, p.ID, task.InputSnapshot, task.InputSHA256)
	a := domain.Attempt{ID: uuid.NewString(), TaskID: task.ID, Ordinal: 1, ProtocolMajor: 2, State: domain.Queued, DeploymentID: "mvp"}
	exec(`INSERT INTO attempts(id,task_id,ordinal,state,protocol_major) VALUES($1,$2,1,'queued',2)`, a.ID, task.ID)
	return d, p, task, a
}
