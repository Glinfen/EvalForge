package api

import (
	"context"

	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

type createInput struct {
	IdempotencyKey string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
	Body           service.SubmitInput
}
type createdOutput struct {
	Status int
	Body   service.Created
}
type taskInput struct {
	ID string `path:"id" format:"uuid"`
}
type retryInput struct {
	ID             string    `path:"id" format:"uuid"`
	IdempotencyKey string    `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
	Body           *struct{} `required:"false"`
}
type cancelInput struct {
	ID   string    `path:"id" format:"uuid"`
	Body *struct{} `required:"false"`
}
type cancelBody struct {
	service.AttemptSummary
	SourceKind string `json:"source_kind"`
}
type cancelOutput struct {
	Status int
	Body   cancelBody
}
type pageInput struct {
	State  string `query:"state" enum:"queued,running,cancelling,cleanup_required,succeeded,failed,timed_out,cancelled"`
	Limit  int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
	Cursor string `query:"cursor" maxLength:"1024"`
}

func registerTasks(api huma.API, backend Backend) {
	huma.Register(api, operation("POST", "/tasks", "submit-task", 202), func(ctx context.Context, in *createInput) (*createdOutput, error) {
		r, err := backend.Submit(ctx, in.IdempotencyKey, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &createdOutput{r.Status, r.Body}, nil
	})
	huma.Register(api, operation("POST", "/tasks/{id}/retry", "retry-task", 202), func(ctx context.Context, in *retryInput) (*createdOutput, error) {
		r, err := backend.Retry(ctx, in.ID, in.IdempotencyKey)
		if err != nil {
			return nil, apiError(err)
		}
		return &createdOutput{r.Status, r.Body}, nil
	})
	huma.Register(api, operation("POST", "/attempts/{id}/cancel", "cancel-attempt", 202), func(ctx context.Context, in *cancelInput) (*cancelOutput, error) {
		r, err := backend.Cancel(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &cancelOutput{r.Status, cancelBody{service.Summary(r.Attempt), r.SourceKind}}, nil
	})
	// Huma derives the body schema for the default status. Cancellation also
	// returns that same typed body with 200 when the Attempt was already terminal.
	cancelOperation := api.OpenAPI().Paths["/api/v1/attempts/{id}/cancel"].Post
	terminalResponse := *cancelOperation.Responses["202"]
	terminalResponse.Description = "Attempt already terminal; original state returned"
	cancelOperation.Responses["200"] = &terminalResponse
	type taskOutput struct{ Body service.TaskView }
	huma.Register(api, operation("GET", "/tasks/{id}", "get-task", 200), func(ctx context.Context, in *taskInput) (*taskOutput, error) {
		r, err := backend.Task(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &taskOutput{r}, nil
	})
	type attemptOutput struct{ Body service.AttemptView }
	huma.Register(api, operation("GET", "/attempts/{id}", "get-attempt", 200), func(ctx context.Context, in *taskInput) (*attemptOutput, error) {
		r, err := backend.Attempt(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &attemptOutput{r}, nil
	})
	type pageOutput struct{ Body service.TaskPage }
	huma.Register(api, operation("GET", "/tasks", "list-tasks", 200), func(ctx context.Context, in *pageInput) (*pageOutput, error) {
		r, err := backend.Tasks(ctx, service.PageInput{State: in.State, Limit: in.Limit, Cursor: in.Cursor})
		if err != nil {
			return nil, apiError(err)
		}
		return &pageOutput{r}, nil
	})
}
