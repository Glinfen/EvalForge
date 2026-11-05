package api

import (
	"context"
	"github.com/danielgtaylor/huma/v2"
	"time"
)

type healthOutput struct {
	Body struct {
		Status string `json:"status"`
	}
}

func registerHealth(app huma.API, ready func(context.Context) error) {
	huma.Get(app, "/healthz", func(context.Context, *struct{}) (*healthOutput, error) {
		out := new(healthOutput)
		out.Body.Status = "ok"
		return out, nil
	})
	huma.Get(app, "/readyz", func(ctx context.Context, _ *struct{}) (*healthOutput, error) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if ready == nil || ready(ctx) != nil {
			return nil, newProblem(503, "dependency_unavailable", "database or schema not ready")
		}
		out := new(healthOutput)
		out.Body.Status = "ready"
		return out, nil
	})
}
