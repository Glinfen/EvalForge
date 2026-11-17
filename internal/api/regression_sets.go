package api

import (
	"context"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

func registerRegressionSets(app huma.API, backend Backend, token string) {
	type input struct {
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
		Body service.RegressionInput
	}
	type output struct {
		Status int
		Body   service.RegressionPublished
	}
	huma.Register(app, operationV2("POST", "/regression-sets", "publish-regression-set", 202), func(ctx context.Context, in *input) (*output, error) {
		in.Body.ExpectedBehavior = domain.RedactBadCaseText(in.Body.ExpectedBehavior, token)
		v, err := backend.PublishRegression(ctx, in.Key, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &output{v.Status, v.Body}, nil
	})
}
