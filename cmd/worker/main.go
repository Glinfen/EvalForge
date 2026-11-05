package main

import (
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}
func run() error {
	c, err := config.Load("worker")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := platform.OpenPool(ctx, c.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err = platform.CheckSchema(ctx, pool); err != nil {
		return err
	}
	backend := &service.Service{Pool: pool, RealRunsEnabled: c.RealRunsEnabled, DeploymentID: c.DeploymentID}
	var credentials []string
	if c.CredentialAllowlist != "" {
		for _, name := range strings.Split(c.CredentialAllowlist, ",") {
			credentials = append(credentials, strings.TrimSpace(name))
		}
	}
	backend.Runner, err = runner.NewDocker(runner.DockerOptions{DataRoot: c.DataRoot, HostDataRoot: c.DockerDataRoot, DeploymentID: c.DeploymentID, CredentialEnvs: credentials, RealRunsEnabled: c.RealRunsEnabled}, backend.GuardExecution)
	if err != nil {
		return err
	}
	if _, err = (runner.DockerCLI{}).Run(ctx, nil, "image", "inspect", c.RunnerImage); err != nil {
		return fmt.Errorf("ACP_RUNNER_IMAGE: image unavailable or Docker daemon inaccessible")
	}
	client, err := queue.NewWorkerClient(pool, backend, c.WorkerConcurrency, c.DeploymentID)
	if err != nil {
		return fmt.Errorf("River client configuration invalid")
	}
	backend.Queue = client
	if err = client.Start(context.Background()); err != nil {
		return fmt.Errorf("River worker startup failed")
	}
	reconciled := make(chan struct{})
	go func() { defer close(reconciled); backend.RunReconciler(ctx) }()
	slog.Info("Worker ready", "concurrency", c.WorkerConcurrency, "runner", "docker", "deployment_id", c.DeploymentID, "real_runs_enabled", c.RealRunsEnabled)
	<-ctx.Done()
	grace, cancelGrace := context.WithTimeout(context.Background(), 5*time.Second)
	err = client.Stop(grace)
	cancelGrace()
	if err != nil {
		shutdown, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		if client.StopAndCancel(shutdown) != nil {
			return fmt.Errorf("River worker shutdown timed out")
		}
	}
	select {
	case <-reconciled:
	case <-time.After(35 * time.Second):
		return fmt.Errorf("reconciler shutdown timed out")
	}
	return nil
}
