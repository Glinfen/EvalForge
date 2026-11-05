package api

import (
	"context"

	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

func registerCatalog(api huma.API, backend Backend) {
	type datasetsOutput struct{ Body []service.DatasetView }
	huma.Register(api, operation("GET", "/datasets", "list-datasets", 200), func(ctx context.Context, _ *struct{}) (*datasetsOutput, error) {
		data, err := backend.Datasets(ctx)
		if err != nil {
			return nil, apiError(err)
		}
		return &datasetsOutput{data}, nil
	})
	type datasetOutput struct{ Body service.DatasetView }
	huma.Register(api, operation("GET", "/datasets/{id}", "get-dataset", 200), func(ctx context.Context, in *taskInput) (*datasetOutput, error) {
		data, err := backend.Dataset(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &datasetOutput{data}, nil
	})
	type profilesOutput struct{ Body []service.ProfileView }
	huma.Register(api, operation("GET", "/profiles", "list-profiles", 200), func(ctx context.Context, _ *struct{}) (*profilesOutput, error) {
		data, err := backend.Profiles(ctx)
		if err != nil {
			return nil, apiError(err)
		}
		return &profilesOutput{data}, nil
	})
}
