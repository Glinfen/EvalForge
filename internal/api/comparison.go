package api

import (
	"agentcontrolplane/internal/service"
	"context"
	"github.com/danielgtaylor/huma/v2"
)

type comparisonInput struct {
	ID         string `path:"id" format:"uuid"`
	BaselineID string `query:"baseline_id" required:"true" format:"uuid"`
}

func registerComparison(app huma.API, backend Backend) {
	huma.Register(app, operation("GET", "/evaluation-batches/{id}/compare", "compare-evaluation-batches", 200), func(ctx context.Context, in *comparisonInput) (*struct{ Body service.BatchComparison }, error) {
		v, err := backend.CompareBatches(ctx, in.ID, in.BaselineID)
		if err != nil {
			return nil, apiError(err)
		}
		return &struct{ Body service.BatchComparison }{v}, nil
	})
}
