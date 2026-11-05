//go:build integration

package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
)

func TestSeedImageRevisionAndIndependentImport(t *testing.T) {
	pool, ctx := testutil.Database(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	connection, err := url.Parse(os.Getenv("ACP_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := connection.Query()
	query.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	connection.RawQuery = query.Encode()
	t.Setenv("ACP_DATABASE_URL", connection.String())
	oldImage, newImage := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	t.Setenv("ACP_RUNNER_IMAGE", oldImage)
	if err := run(options{Revision: "1"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	dataset, original, err := st.SeedMVP(ctx, oldImage)
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, dataset.ID, dataset.Manifest.Tasks[0].ID, original[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_RUNNER_IMAGE", newImage)
	if err := run(options{Revision: "1"}); err == nil {
		t.Fatal("image change overwrote an immutable default revision")
	}
	if err := run(options{Revision: " "}); err == nil {
		t.Fatal("blank default revision accepted")
	}

	profile := domain.Profile{Name: "reviewed-real", Revision: "2", RunnerImageID: newImage, SourceKind: "real", Enabled: true,
		Config: domain.ProfileConfig{Budget: original[0].Config.Budget, Provider: "test-provider", Model: "test-model", CredentialEnv: "TEST_PROVIDER_API_KEY"}}
	file := filepath.Join(t.TempDir(), "profiles.json")
	write := func(profiles []domain.Profile) {
		t.Helper()
		data, err := json.Marshal(profiles)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		var got int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM agent_profiles").Scan(&got); err != nil || got != want {
			t.Fatalf("profiles=%d want=%d err=%v", got, want, err)
		}
	}
	write([]domain.Profile{profile})
	// The old revision 1 defaults conflict with newImage. Custom import must
	// still succeed without attempting to insert either default profile.
	if err := run(options{ProfilesPath: file}); err != nil {
		t.Fatal(err)
	}
	if err := run(options{ProfilesPath: file}); err != nil {
		t.Fatal("custom replay:", err)
	}
	count(3)
	for _, p := range original {
		saved, err := st.Profile(ctx, p.ID)
		if err != nil || saved.Revision != "1" || saved.RunnerImageID != oldImage {
			t.Fatal("old profile changed", err)
		}
	}
	if err := run(options{Revision: "2"}); err != nil {
		t.Fatal(err)
	}
	if err := run(options{Revision: "2"}); err != nil {
		t.Fatal("default replay:", err)
	}
	count(5)
	_, upgraded, err := st.SeedMVPRevision(ctx, newImage, "2")
	if err != nil {
		t.Fatal(err)
	}
	if upgraded[0].ID == original[0].ID || upgraded[0].RunnerImageID != newImage {
		t.Fatal("new image did not get a new profile identity")
	}
	saved, err := st.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := domain.CanonicalJSON(saved.InputSnapshot)
	if err != nil || string(canonical) != string(task.InputSnapshot) || saved.InputSHA256 != task.InputSHA256 {
		t.Fatal("image upgrade changed historical Task snapshot")
	}

	// A conflicting entry rolls back earlier entries from the same file.
	fresh := profile
	fresh.Name = "must-roll-back"
	conflict := profile
	conflict.Config.Model = "different-model"
	write([]domain.Profile{fresh, conflict})
	if err := run(options{ProfilesPath: file}); err == nil {
		t.Fatal("conflicting import accepted")
	}
	count(5)
	wrongImage := profile
	wrongImage.Name = "wrong-image"
	wrongImage.RunnerImageID = oldImage
	write([]domain.Profile{wrongImage})
	if err := run(options{ProfilesPath: file}); err == nil {
		t.Fatal("configured image binding bypassed")
	}
	count(5)
}

func TestSeedCustomImportDoesNotSeedDefaults(t *testing.T) {
	pool, ctx := testutil.Database(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	connection, err := url.Parse(os.Getenv("ACP_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := connection.Query()
	query.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	connection.RawQuery = query.Encode()
	t.Setenv("ACP_DATABASE_URL", connection.String())
	image := "sha256:" + strings.Repeat("c", 64)
	t.Setenv("ACP_RUNNER_IMAGE", image)
	profiles := []domain.Profile{{Name: "only-custom", Revision: "1", SourceKind: "real", RunnerImageID: image, Enabled: true, Config: domain.ProfileConfig{Provider: "test", Model: "test", CredentialEnv: "TEST_MODEL_API_KEY", Budget: domain.Budget{MaxSteps: 1, AgentSeconds: 1, VerifierSeconds: 1, HardSeconds: 3, MaxCostUSD: "0.01"}}}}
	data, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(options{ProfilesPath: file}); err != nil {
		t.Fatal(err)
	}
	var datasets, defaults int
	if err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM dataset_versions),(SELECT count(*) FROM agent_profiles WHERE source_kind='fake')").Scan(&datasets, &defaults); err != nil {
		t.Fatal(err)
	}
	if datasets != 0 || defaults != 0 {
		t.Fatal("custom-only import unexpectedly seeded defaults")
	}
}
