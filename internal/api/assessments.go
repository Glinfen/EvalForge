package api

import (
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"context"
	"github.com/danielgtaylor/huma/v2"
	"time"
)

func registerAssessments(api huma.API, backend Backend) {
	type usageInput struct {
		ID     string    `path:"id" format:"uuid"`
		Cutoff time.Time `query:"cutoff" required:"false"`
		Offset int       `query:"offset" default:"0" minimum:"0"`
		Limit  int       `query:"limit" default:"30" minimum:"1" maximum:"100"`
	}
	type usageOutput struct{ Body store.UsagePage }
	huma.Register(api, operationV2("GET", "/attempts/{id}/usage", "get-attempt-usage", 200), func(ctx context.Context, in *usageInput) (*usageOutput, error) {
		v, err := backend.AttemptUsage(ctx, in.ID, in.Cutoff, in.Offset, in.Limit)
		if err != nil {
			return nil, apiError(err)
		}
		return &usageOutput{v}, nil
	})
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
