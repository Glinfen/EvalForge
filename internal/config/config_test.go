package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigurationValidation(t *testing.T) {
	c := Config{Environment: "production", DeploymentID: "mvp", DatabaseURL: "postgres://user:test-password@db/acp", APIToken: "test-token", DataRoot: t.TempDir(), RunnerImage: "sha256:" + strings.Repeat("a", 64), WorkerConcurrency: 2, ListenAddr: "127.0.0.1:8080"}
	if err := c.Validate("worker"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*Config)
	}{
		{"token", func(c *Config) { c.APIToken = "" }},
		{"root", func(c *Config) { c.DataRoot = "relative" }},
		{"missing root", func(c *Config) { c.DataRoot = filepath.Join(c.DataRoot, "absent") }},
		{"image", func(c *Config) { c.RunnerImage = "runner:latest" }},
		{"concurrency", func(c *Config) { c.WorkerConcurrency = 0 }},
		{"deployment", func(c *Config) { c.DeploymentID = "../other" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := c
			test.change(&bad)
			err := bad.Validate("worker")
			if err == nil {
				t.Fatal("expected validation failure")
			}
			if strings.Contains(err.Error(), "test-password") || strings.Contains(err.Error(), "test-token") {
				t.Fatal("secret leaked")
			}
		})
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	c.DataRoot = file
	if c.Validate("api") == nil {
		t.Fatal("file accepted as data root")
	}
}
func TestLoadDefaultsAndInvalidEnvironment(t *testing.T) {
	t.Setenv("ACP_DATABASE_URL", "postgres://db/acp")
	t.Setenv("ACP_ENV", "production")
	t.Setenv("ACP_WORKER_CONCURRENCY", "2")
	t.Setenv("ACP_REAL_RUNS_ENABLED", "false")
	c, err := Load("migrate")
	if err != nil {
		t.Fatal(err)
	}
	if c.RealRunsEnabled || c.WorkerConcurrency != 2 {
		t.Fatal("unsafe defaults")
	}
	t.Setenv("ACP_REAL_RUNS_ENABLED", "test-secret-invalid")
	_, err = Load("migrate")
	if err == nil || strings.Contains(err.Error(), "test-secret") {
		t.Fatal("invalid boolean not safely rejected")
	}
}
