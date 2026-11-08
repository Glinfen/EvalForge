package api

import (
	"agentcontrolplane/internal/service"
	"context"
	"github.com/danielgtaylor/huma/v2"
)

func operationV2(method, path, id string, status int) huma.Operation {
	op := operation(method, path, id, status)
	op.Path = "/api/v2" + path
	return op
}
func registerCatalogV2(api huma.API, backend Backend) {
	type catalogOutput struct{ Body service.CatalogView }
	huma.Register(api, operationV2("GET", "/catalog", "catalog-v2", 200), func(ctx context.Context, _ *struct{}) (*catalogOutput, error) {
		v, err := backend.CatalogV2(ctx)
		if err != nil {
			return nil, apiError(err)
		}
		return &catalogOutput{v}, nil
	})
	type preflightInput struct{ Body service.PreflightInput }
	type preflightOutput struct{ Body service.PreflightView }
	huma.Register(api, operationV2("POST", "/preflight", "preflight-v2", 200), func(ctx context.Context, in *preflightInput) (*preflightOutput, error) {
		v, err := backend.Preflight(ctx, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &preflightOutput{v}, nil
	})
}
