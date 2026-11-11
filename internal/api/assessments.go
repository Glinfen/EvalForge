package api

import (
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/service"
	"context"
	"github.com/danielgtaylor/huma/v2"
)

func registerAssessments(api huma.API, backend Backend) {
	type createInput struct {
		IdempotencyKey string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
		Body           service.AssessmentInput
	}
	type createdOutput struct {
		Status int
		Body   service.AssessmentCreated
	}
	huma.Register(api, operationV2("POST", "/assessments", "create-assessment", 202), func(ctx context.Context, in *createInput) (*createdOutput, error) {
		r, err := backend.CreateAssessment(ctx, in.IdempotencyKey, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &createdOutput{r.Status, r.Body}, nil
	})
	type reportOutput struct{ Body evaluation.AssessmentReport }
	huma.Register(api, operationV2("GET", "/assessments/{id}", "get-assessment", 200), func(ctx context.Context, in *taskInput) (*reportOutput, error) {
		r, err := backend.Assessment(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &reportOutput{r}, nil
	})
	huma.Register(api, operationV2("GET", "/experiments/{id}/assessment-preview", "preview-assessment", 200), func(ctx context.Context, in *taskInput) (*reportOutput, error) {
		r, err := backend.ProvisionalAssessment(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &reportOutput{r}, nil
	})
}
