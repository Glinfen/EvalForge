package config

import (
	"agentcontrolplane/internal/domain"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcceptanceConfiguration(t *testing.T) {
	plan := domain.AcceptancePlan{SchemaVersion: "2.0", DeploymentID: "acceptance-fixture", DatasetVersionID: "00000000-0000-0000-0000-000000000001", ManifestSHA256: strings.Repeat("a", 64), Profiles: []domain.AcceptanceProfile{{ID: "00000000-0000-0000-0000-000000000002", ConfigSHA256: strings.Repeat("b", 64)}}, CaseIDs: []string{"fixture"}}
	root := t.TempDir()
	path := filepath.Join(root, "acceptance.json")
	raw, _ := json.Marshal(plan)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"ACP_ENV": "test", "ACP_DATABASE_URL": "postgres://db/test", "ACP_DATA_ROOT": root, "ACP_LISTEN_ADDR": "127.0.0.1:8080", "ACP_DEPLOYMENT_ID": plan.DeploymentID, "ACP_REAL_RUNS_ENABLED": "true", "ACP_ACCEPTANCE_MODE": "true", "ACP_ACCEPTANCE_MANIFEST": path} {
		t.Setenv(k, v)
	}
	c, err := Load("api")
	if err != nil || !c.AcceptanceMode || !domain.SHA256Pattern.MatchString(c.AcceptanceManifestSHA256) {
		t.Fatal(c, err)
	}
	for _, tt := range []struct{ key, value string }{{"ACP_REAL_RUNS_ENABLED", "false"}, {"ACP_DEPLOYMENT_ID", "mvp"}, {"ACP_ACCEPTANCE_MANIFEST", "/private/SECRET/missing"}, {"ACP_MIN_FREE_DISK_BYTES", "0"}} {
		t.Run(tt.key, func(t *testing.T) {
			t.Setenv(tt.key, tt.value)
			_, err := Load("api")
			if err == nil || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("unsafe configuration accepted: %v", err)
			}
		})
	}
	for _, count := range []int{3, 0, 2, 101} {
		plan.RepeatCount = &count
		raw, _ = json.Marshal(plan)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		bound, hash, err := loadAcceptance(path)
		if count == 3 {
			if err != nil || bound.PlannedRepeats() != count || hash == c.AcceptanceManifestSHA256 {
				t.Fatal("repeat count missing from acceptance identity", err)
			}
		} else if err == nil {
			t.Fatalf("accepted invalid repeat count %d", count)
		}
	}
	plan.RepeatCount = nil
	plan.Profiles = append(plan.Profiles, plan.Profiles[0])
	raw, _ = json.Marshal(plan)
	os.WriteFile(path, raw, 0600)
	if _, _, err := loadAcceptance(path); err == nil {
		t.Fatal("duplicate manifest profiles accepted")
	}
	t.Setenv("ACP_ACCEPTANCE_MODE", "false")
	t.Setenv("ACP_REAL_RUNS_ENABLED", "false")
	t.Setenv("ACP_ACCEPTANCE_MANIFEST", "/ignored/missing")
	if c, err := Load("api"); err != nil || c.AcceptanceManifest != nil {
		t.Fatal("normal deployment loaded acceptance manifest", err)
	}
}
