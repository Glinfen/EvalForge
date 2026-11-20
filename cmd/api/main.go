package main

import (
	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/service"
	"context"
	"github.com/gin-gonic/gin"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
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
	c, err := config.Load("api")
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
	gin.SetMode(gin.ReleaseMode)
	client, err := queue.NewInsertClient(pool)
	if err != nil {
		return err
	}
	backend := service.New(c, pool)
	backend.Queue = client
	app, err := api.NewServer(c.APIToken, backend, func(ctx context.Context) error {
		if err := pool.Ping(ctx); err != nil {
			return err
		}
		return platform.CheckSchema(ctx, pool)
	})
	if err != nil {
		return err
	}
	server := &http.Server{Addr: c.ListenAddr, Handler: app.Handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 160 * time.Second, IdleTimeout: 60 * time.Second}
	webRoot := os.Getenv("ACP_WEB_ROOT")
	if webRoot == "" {
		webRoot = "/opt/acp/web"
	}
	server.Handler = api.WithWeb(server.Handler, webRoot)
	stopMetrics, err := observability.Start(ctx, c.MetricsAddr, c.APIToken, observability.Default)
	if err != nil {
		return err
	}
	defer stopMetrics()
	errors := make(chan error, 1)
	go func() { errors <- server.ListenAndServe() }()
	slog.Info("API listening", "address", c.ListenAddr)
	select {
	case err = <-errors:
		if err != http.ErrServerClosed {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return server.Shutdown(shutdown)
}
