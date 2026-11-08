//go:build integration

package main

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/testutil"
	"bytes"
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSeedCatalogMode(t *testing.T) {
	pool, ctx := testutil.Database(t)
	if err := platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	connection, _ := url.Parse(os.Getenv("ACP_TEST_DATABASE_URL"))
	query := connection.Query()
	query.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	connection.RawQuery = query.Encode()
	t.Setenv("ACP_DATABASE_URL", connection.String())
	t.Setenv("ACP_RUNNER_IMAGE", "")
	raw, err := os.ReadFile("../../testdata/vnext/catalog/prepared-real.json")
	if err != nil {
		t.Fatal(err)
	}
	var c domain.CatalogRegistration
	if err = domain.DecodeStrict(raw, &c); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "private-catalog.json")
	write := func() {
		t.Helper()
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for range 2 {
		if err = run(options{CatalogPath: path}); err != nil {
			t.Fatal(err)
		}
	}
	var v1, profiles, preps int
	if err = pool.QueryRow(ctx, "SELECT count(*) FILTER(WHERE protocol_major=1),count(*) FROM agent_profiles").Scan(&v1, &profiles); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, "SELECT count(*) FROM profile_preparations").Scan(&preps); err != nil {
		t.Fatal(err)
	}
	if v1 != 0 || profiles != 1 || preps != 1 {
		t.Fatal("catalog import touched legacy defaults or duplicated evidence", v1, profiles, preps)
	}
	c.Profiles[0].Config.Model = "changed-model"
	write()
	err = run(options{CatalogPath: path})
	if err == nil {
		t.Fatal("changed config accepted")
	}
	logs.WriteString(err.Error())
	os.WriteFile(path, []byte(`{"schema_version":"2.0","PRIVATE_API_KEY":"SECRET_VALUE"}`), 0600)
	err = run(options{CatalogPath: path})
	if err == nil {
		t.Fatal("undeclared secret accepted")
	}
	logs.WriteString(err.Error())
	for _, private := range []string{"CATALOG_FIXTURE_API_KEY", "PRIVATE_API_KEY", "SECRET_VALUE", path} {
		if strings.Contains(logs.String(), private) {
			t.Fatalf("seed log disclosed %s", private)
		}
	}
}
