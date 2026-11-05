package main

import (
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/platform"
	"context"
	"log/slog"
	"os"
	"time"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	c, err := config.Load("migrate")
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := platform.OpenPool(ctx, c.DatabaseURL)
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
	defer pool.Close()
	if err = platform.Migrate(ctx, pool); err != nil {
		slog.Error("migration failed; services must not start")
		os.Exit(1)
	}
	slog.Info("migrations applied")
}
