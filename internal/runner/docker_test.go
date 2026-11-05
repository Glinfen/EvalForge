package runner

import (
	"agentcontrolplane/internal/domain"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testDocker(t *testing.T, root string) *Docker {
	t.Helper()
	d, err := NewDocker(DockerOptions{DataRoot: root, DeploymentID: "mvp"}, func(ctx context.Context, e Execution, _ ControlAction, work func(context.Context, domain.Attempt) error) error {
		return work(ctx, e.Attempt)
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func TestDockerArgumentsAndCredentialBoundary(t *testing.T) {
	e := execution(t, "success")
	d := testDocker(t, t.TempDir())
	args, env, err := d.createArgs(e)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, part := range []string{"--network none", "--read-only", "--user 10001:10001", "--cap-drop ALL", "--security-opt no-new-privileges", "--pids-limit 256", "--cpus 1", "--memory 1g", "/input,readonly", "--pull never"} {
		if !strings.Contains(joined, part) {
			t.Fatalf("missing isolation: %s", part)
		}
	}
	if len(env) != 0 || strings.Contains(joined, "docker.sock") {
		t.Fatal("fake execution received credentials or daemon socket")
	}
	d.RealRunsEnabled = true
	d.CredentialEnvs = []string{"TEST_MODEL_API_KEY"}
	e.Snapshot.SourceKind = "real"
	e.Snapshot.Config.CredentialEnv = "TEST_MODEL_API_KEY"
	t.Setenv("TEST_MODEL_API_KEY", "dummy-model-value")
	t.Setenv("ACP_API_TOKEN", "dummy-platform-value")
	t.Setenv("ACP_DATABASE_URL", "dummy-database-value")
	args, env, err = d.createArgs(e)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 1 || env[0] != "TEST_MODEL_API_KEY=dummy-model-value" || strings.Contains(strings.Join(args, " "), "dummy-") {
		t.Fatal("credential argv/environment boundary violated")
	}
	e.Snapshot.Config.CredentialEnv = "ACP_API_TOKEN"
	if _, _, err = d.createArgs(e); err == nil {
		t.Fatal("platform credential allowed")
	}
	d.RealRunsEnabled = false
	e.Snapshot.Config.CredentialEnv = "TEST_MODEL_API_KEY"
	if _, _, err = d.createArgs(e); err == nil {
		t.Fatal("disabled real execution accepted")
	}
	_, err = NewDocker(DockerOptions{DataRoot: d.DataRoot, DeploymentID: "mvp", CredentialEnvs: []string{"ACP_API_TOKEN"}}, d.Guard)
	if err == nil {
		t.Fatal("platform credential allowlist accepted")
	}
}
func TestDockerCollectionRejectsInvalidEvidence(t *testing.T) {
	for _, scenario := range []string{"valid", "identity", "json", "unknown-field", "missing-artifact", "oversize", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			e := execution(t, "success")
			root := t.TempDir()
			fake := &Fake{DataRoot: root}
			result, err := fake.EnsureResult(context.Background(), e)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, e.Attempt.ID, "output", "result.json")
			category := ""
			switch scenario {
			case "identity":
				result.TaskID = e.Attempt.ID
				data, _ := json.Marshal(result)
				err = os.WriteFile(path, data, 0600)
				category = "protocol_error"
			case "json":
				err = os.WriteFile(path, []byte("{"), 0600)
				category = "protocol_error"
			case "unknown-field":
				data, _ := json.Marshal(result)
				data = append(data[:len(data)-1], []byte(`,"foreign":true}`)...)
				err = os.WriteFile(path, data, 0600)
				category = "protocol_error"
			case "missing-artifact":
				err = os.Remove(filepath.Join(root, e.Attempt.ID, "output", "agent.json"))
				category = "artifact_corrupt"
			case "oversize":
				err = os.Truncate(path, 16*1024*1024+1)
				category = "artifact_limit"
			case "missing":
				err = os.Remove(path)
			}
			if err != nil {
				t.Fatal(err)
			}
			r, found, err := testDocker(t, root).collect(e)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "missing" {
				if found {
					t.Fatal("missing report accepted")
				}
				return
			}
			if !found {
				t.Fatal("existing evidence ignored")
			}
			if category != "" && (r.ErrorCategory == nil || *r.ErrorCategory != category) {
				t.Fatalf("wrong category: %+v", r)
			}
			if category == "" && r.State != result.State {
				t.Fatal("valid result changed")
			}
		})
	}
}
