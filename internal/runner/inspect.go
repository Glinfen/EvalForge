package runner

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

type Container struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Image  string            `json:"image"`
	Labels map[string]string `json:"labels"`
	Mounts []struct {
		Type, Source, Destination string
		RW                        bool
	} `json:"mounts"`
	State struct {
		Status     string
		Running    bool
		Paused     bool
		OOMKilled  bool
		ExitCode   int
		StartedAt  time.Time
		FinishedAt time.Time
	} `json:"state"`
}

const inspectFormat = `{"id":{{json .Id}},"name":{{json .Name}},"image":{{json .Image}},"labels":{{json .Config.Labels}},"mounts":{{json .Mounts}},"state":{{json .State}}}`

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (d *Docker) Inspect(ctx context.Context, e Execution) (*Container, error) {
	return d.inspect(ctx, containerName(e), e)
}
func (d *Docker) inspect(ctx context.Context, id string, e Execution) (*Container, error) {
	raw, err := d.CLI.Run(ctx, nil, "container", "inspect", "--format", inspectFormat, id)
	if errors.Is(err, ErrContainerMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c Container
	if json.Unmarshal(raw, &c) != nil || !containerID.MatchString(c.ID) {
		return nil, errors.New("invalid container inspection")
	}
	if c.Name != "/"+containerName(e) || c.Labels["acp.deployment_id"] != d.DeploymentID || c.Labels["acp.attempt_id"] != e.Attempt.ID || c.Labels["acp.input_sha256"] != e.Task.InputSHA256 || c.Labels["acp.runner_image"] != e.Snapshot.RunnerImageID {
		return nil, errors.New("container ownership mismatch")
	}
	expected := map[string]string{"/input": d.host(e, "input"), "/workspace": d.host(e, "workspace"), "/output": d.host(e, "output")}
	for _, mount := range c.Mounts {
		source, ok := expected[mount.Destination]
		if ok {
			if mount.Type != "bind" || mount.Source != source || mount.RW == (mount.Destination == "/input") {
				return nil, errors.New("container mount identity mismatch")
			}
			delete(expected, mount.Destination)
		} else if mount.Type == "bind" || mount.Type == "volume" {
			return nil, errors.New("unexpected container host mount")
		}
	}
	if len(expected) != 0 {
		return nil, errors.New("container execution mounts missing")
	}
	image, err := d.CLI.Run(ctx, nil, "image", "inspect", "--format", "{{.Id}}", e.Snapshot.RunnerImageID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(image)) != c.Image {
		return nil, errors.New("container image mismatch")
	}
	return &c, nil
}
func containerName(e Execution) string { return "acp-attempt-" + e.Attempt.ID }
func stopped(c *Container) bool {
	return c == nil || !c.State.Running && !c.State.Paused && (c.State.Status == "exited" || c.State.Status == "dead" || c.State.Status == "created")
}
