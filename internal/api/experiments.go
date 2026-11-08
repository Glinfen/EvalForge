package api

import (
	"agentcontrolplane/internal/service"
	"context"
	"github.com/danielgtaylor/huma/v2"
)

func registerExperiments(api huma.API, backend Backend) {
	type createExperimentInput struct {
		IdempotencyKey string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
		Body           service.ExperimentInput
	}
	type experimentCreatedOutput struct {
		Status int
		Body   service.ExperimentCreated
	}
	huma.Register(api, operationV2("POST", "/experiments", "create-experiment", 202), func(ctx context.Context, in *createExperimentInput) (*experimentCreatedOutput, error) {
		r, err := backend.CreateExperiment(ctx, in.IdempotencyKey, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &experimentCreatedOutput{r.Status, r.Body}, nil
	})
	type experimentPageInput struct {
		State  string `query:"state" enum:"running,completed,cancelled"`
		Limit  int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		Cursor string `query:"cursor" maxLength:"1024"`
	}
	type experimentPageOutput struct{ Body service.ExperimentPage }
	huma.Register(api, operationV2("GET", "/experiments", "list-experiments", 200), func(ctx context.Context, in *experimentPageInput) (*experimentPageOutput, error) {
		v, err := backend.Experiments(ctx, service.PageInput{State: in.State, Limit: in.Limit, Cursor: in.Cursor})
		if err != nil {
			return nil, apiError(err)
		}
		return &experimentPageOutput{v}, nil
	})
	type experimentOutput struct{ Body service.ExperimentView }
	huma.Register(api, operationV2("GET", "/experiments/{id}", "get-experiment", 200), func(ctx context.Context, in *taskInput) (*experimentOutput, error) {
		v, err := backend.Experiment(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &experimentOutput{v}, nil
	})
	type samplesInput struct {
		ID     string `path:"id" format:"uuid"`
		Limit  int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		Cursor string `query:"cursor" maxLength:"1024"`
	}
	type samplesOutput struct{ Body service.SamplePage }
	huma.Register(api, operationV2("GET", "/experiments/{id}/samples", "list-experiment-samples", 200), func(ctx context.Context, in *samplesInput) (*samplesOutput, error) {
		v, err := backend.ExperimentSamples(ctx, in.ID, service.PageInput{Limit: in.Limit, Cursor: in.Cursor})
		if err != nil {
			return nil, apiError(err)
		}
		return &samplesOutput{v}, nil
	})
	type attemptOutput struct{ Body service.AttemptV2View }
	huma.Register(api, operationV2("GET", "/attempts/{id}", "get-attempt-v2", 200), func(ctx context.Context, in *taskInput) (*attemptOutput, error) {
		v, err := backend.AttemptV2(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &attemptOutput{v}, nil
	})
	type retryOutput struct {
		Status int
		Body   service.SampleCreated
	}
	huma.Register(api, operationV2("POST", "/samples/{id}/attempts", "retry-sample", 202), func(ctx context.Context, in *retryInput) (*retryOutput, error) {
		r, err := backend.RetrySample(ctx, in.ID, in.IdempotencyKey)
		if err != nil {
			return nil, apiError(err)
		}
		return &retryOutput{r.Status, r.Body}, nil
	})
	type cancelOutputV2 struct {
		Status int
		Body   service.AttemptV2View
	}
	huma.Register(api, operationV2("POST", "/attempts/{id}/cancel", "cancel-attempt-v2", 202), func(ctx context.Context, in *cancelInput) (*cancelOutputV2, error) {
		r, err := backend.CancelV2(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &cancelOutputV2{r.Status, r.Body}, nil
	})
	op := api.OpenAPI().Paths["/api/v2/attempts/{id}/cancel"].Post
	response := *op.Responses["202"]
	response.Description = "Already terminal; original state returned"
	op.Responses["200"] = &response
}
