package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

var ErrContainerMissing = errors.New("container missing")
var ErrLaunchDenied = errors.New("execution no longer permits launch")

// Commander exists to inject control failures in tests; production always uses
// DockerCLI with fixed argv. Output/errors never include command arguments/env.
type Commander interface {
	Run(context.Context, []string, ...string) ([]byte, error)
}
type DockerCLI struct{ Timeout time.Duration }
type boundedBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.overflow = true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}
func (c DockerCLI) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	// Never inherit platform/database/API credentials or an unrelated Docker host.
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=/tmp", "DOCKER_HOST=unix:///var/run/docker.sock"}, env...)
	cmd.WaitDelay = time.Second
	stdout := &boundedBuffer{limit: 2 * 1024 * 1024}
	stderr := &boundedBuffer{limit: 64 * 1024}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return nil, errors.New("docker control output exceeds limit")
	}
	if err != nil {
		if strings.Contains(stderr.String(), "No such object:") || strings.Contains(stderr.String(), "No such container:") {
			return nil, ErrContainerMissing
		}
		return nil, errors.New("docker control command failed")
	}
	return stdout.Bytes(), nil
}

type CleanupError struct{}

func (*CleanupError) Error() string { return "container stop could not be confirmed" }
