//go:build integration && linux

package testutil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
)

func DockerEnv(t *testing.T) (*Env, *runner.Docker) {
	t.Helper()
	if os.Getenv("ACP_DOCKER_TESTS") != "1" {
		t.Skip("server-only Docker tests require ACP_DOCKER_TESTS=1")
	}
	base := os.Getenv("TMPDIR")
	if !strings.HasPrefix(base, "/data/agent-control-plane/task-06-") && !strings.HasPrefix(base, "/data/agent-control-plane/task-08-09-") && !strings.HasPrefix(base, "/data/agent-control-plane/ci-") {
		t.Fatal("Docker tests require the isolated mounted server TMPDIR")
	}
	image := os.Getenv("ACP_TEST_RUNNER_IMAGE")
	if !config.ImageID.MatchString(image) {
		t.Fatal("fixed ACP_TEST_RUNNER_IMAGE required")
	}
	e := New(t)
	e.Service.DeploymentID = "test-" + uuid.NewString()[:8]
	for i, p := range e.Profiles {
		p.Revision = "docker"
		p.RunnerImageID = image
		var err error
		e.Profiles[i], err = store.New(e.Service.Pool).SeedProfile(e.Context, p)
		if err != nil {
			t.Fatal(err)
		}
	}
	d, err := runner.NewDocker(runner.DockerOptions{DataRoot: e.Root, HostDataRoot: e.Root, DeploymentID: e.Service.DeploymentID}, e.Service.GuardExecution)
	if err != nil {
		t.Fatal(err)
	}
	e.Service.Runner = d
	t.Cleanup(func() {
		// Test cleanup owns this random deployment only, including deliberately
		// damaged test containers. It never uses global prune or another deployment.
		d.CLI = runner.DockerCLI{}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		refs, _, err := d.Inventory(ctx, "")
		if err != nil {
			t.Error(err)
			return
		}
		for _, ref := range refs {
			raw, err := d.CLI.Run(ctx, nil, "container", "inspect", "--format", "{{json .Config.Labels}}", ref.ID)
			if err != nil {
				t.Error(err)
				continue
			}
			var labels map[string]string
			if json.Unmarshal(raw, &labels) != nil || labels["acp.deployment_id"] != d.DeploymentID {
				t.Error("test cleanup ownership mismatch")
				continue
			}
			if _, err = d.CLI.Run(ctx, nil, "rm", "-f", ref.ID); err != nil {
				t.Error(err)
			}
		}
	})
	return e, d
}
func Execution(t *testing.T, e *Env, id string) runner.Execution {
	t.Helper()
	st := store.New(e.Service.Pool)
	a, err := st.Attempt(e.Context, id)
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.Task(e.Context, a.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := runner.NewExecution(task, a)
	if err != nil {
		t.Fatal(err)
	}
	return execution
}
func SubmitDocker(t *testing.T, e *Env, scenario string, seconds int) runner.Execution {
	t.Helper()
	p := e.Profiles[0]
	p.Revision = uuid.NewString()
	p.Config.Scenarios = map[string]string{e.Dataset.Manifest.Tasks[0].ID: scenario}
	p.Config.Budget.AgentSeconds = seconds
	p.Config.Budget.VerifierSeconds = 1
	p.Config.Budget.HardSeconds = seconds + 2
	p, err := store.New(e.Service.Pool).SeedProfile(e.Context, p)
	if err != nil {
		t.Fatal(err)
	}
	in := e.Input(0)
	in.ProfileID = p.ID
	r, err := e.Service.Submit(e.Context, uuid.NewString(), in)
	if err != nil {
		t.Fatal(err)
	}
	return Execution(t, e, r.Body.AttemptID)
}
func Terminal(t *testing.T, e *Env, id string) domain.Attempt {
	t.Helper()
	var a domain.Attempt
	Await(t, func() bool {
		var err error
		a, err = store.New(e.Service.Pool).Attempt(e.Context, id)
		return err == nil && a.State.Terminal()
	})
	return a
}
func Started(t *testing.T, e *Env, id string) {
	t.Helper()
	Await(t, func() bool {
		data, err := os.ReadFile(filepath.Join(e.Root, id, "workspace/.patchloop/fake-starts.log"))
		return err == nil && string(data) == "started\n"
	})
}
func OneStart(t *testing.T, e *Env, id string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.Root, id, "workspace/.patchloop/fake-starts.log"))
	if err != nil || string(data) != "started\n" {
		t.Fatalf("expected exactly one fake invocation: %v %q", err, data)
	}
}
