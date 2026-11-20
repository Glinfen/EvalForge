package main

import (
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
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
	backend := service.New(c, pool)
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
	harbor, err := runner.NewHarbor(backend.DataRoot, c.DockerDataRoot, c.DeploymentID, backend.GuardExecutionV2)
	if err != nil {
		return err
	}
	backend.Harbor = harbor
	harbor.CollectLive = backend.CollectLiveEvidence
	harbor.OperationCredential = backend.OperationCredential
	harbor.RealRunsEnabled = c.RealRunsEnabled
	harbor.CredentialAllowlist = map[string]bool{}
	for _, name := range credentials {
		harbor.CredentialAllowlist[name] = true
	}
	owner, err := backend.ClaimWorker(ctx)
	if err != nil {
		return err
	}
	// Close the physical session to release its advisory lock, never return a
	// still-locked connection to the pool.
	defer func() { _ = owner.Conn().Close(context.Background()); owner.Release() }()
	restore, cancelRestore := context.WithTimeout(ctx, 60*time.Second)
	err = backend.RestoreAdmission(restore, c.ExecutionCapacity, harbor, c.GradeCapacity)
	cancelRestore()
	if err != nil {
		return err
	}
	stopMetrics, err := observability.Start(ctx, c.MetricsAddr, c.APIToken, observability.Default)
	if err != nil {
		return err
	}
	defer stopMetrics()
	if c.HarborImage != "" {
		closeCatalog, catalogErr := backend.StartCatalogWorker(ctx, ":8082", c.APIToken)
		if catalogErr != nil {
			return catalogErr
		}
		defer closeCatalog()
	}
	monitorCtx, stopMonitor := context.WithCancel(ctx)
	monitorDone := make(chan struct{})
	go func() { defer close(monitorDone); service.MonitorWorker(monitorCtx, owner, stop) }()
	defer func() { stopMonitor(); <-monitorDone }()
	if err = client.Start(context.Background()); err != nil {
		return fmt.Errorf("River worker startup failed")
	}
	reconciled := make(chan struct{})
	go func() { defer close(reconciled); backend.RunReconciler(ctx) }()
	allow := map[string]bool{}
	for _, name := range credentials {
		allow[name] = true
	}
	readinessDone := make(chan struct{})
	go func() {
		defer close(readinessDone)
		meterHealth := os.Getenv("ACP_METER_HEALTH_URL")
		if meterHealth == "" {
			meterHealth = c.MeterURL + "/ready"
		}
		backend.RunReadiness(ctx, service.WorkerReadinessProbe{DataRoot: c.DataRoot, MinFreeDiskBytes: c.MinFreeDiskBytes, CredentialAllowlist: allow, MeterHealth: meterHealth, Deployment: c.DeploymentID})
	}()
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
	case <-time.After(time.Duration(domain.CleanupGraceMS)*time.Millisecond + 5*time.Second):
		return fmt.Errorf("reconciler shutdown timed out")
	}
	select {
	case <-readinessDone:
	case <-time.After(30 * time.Second):
		return fmt.Errorf("readiness shutdown timed out")
	}
	return nil
}
