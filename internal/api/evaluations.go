package api

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"context"
	"github.com/danielgtaylor/huma/v2"
)

func registerEvaluations(app huma.API, backend Backend) {
	type createInput struct {
		ID   string `path:"id" format:"uuid"`
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128"`
		Body service.GradeInput
	}
	type createdOutput struct {
		Status int
		Body   service.GradeCreated
	}
	huma.Register(app, operationV2("POST", "/attempts/{id}/grade-runs", "create-grade-run", 202), func(ctx context.Context, in *createInput) (*createdOutput, error) {
		out, err := backend.CreateGrade(ctx, in.ID, in.Key, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &createdOutput{out.Status, out.Body}, nil
	})
	type readInput struct {
		ID     string `path:"id" format:"uuid"`
		Cursor string `query:"cursor" maxLength:"128"`
		Limit  int    `query:"limit" default:"50" minimum:"1" maximum:"100"`
	}
	type gradeOutput struct{ Body service.GradeView }
	huma.Register(app, operationV2("GET", "/grade-runs/{id}", "get-grade-run", 200), func(ctx context.Context, in *readInput) (*gradeOutput, error) {
		out, err := backend.Grade(ctx, in.ID, in.Cursor, in.Limit)
		if err != nil {
			return nil, apiError(err)
		}
		return &gradeOutput{out}, nil
	})
	type scoreInput struct {
		ID      string `path:"id" format:"uuid"`
		ScoreID string `path:"score_id" format:"uuid"`
	}
	type scoreOutput struct{ Body domain.Score }
	huma.Register(app, operationV2("GET", "/attempts/{id}/scores/{score_id}", "get-attempt-score", 200), func(ctx context.Context, in *scoreInput) (*scoreOutput, error) {
		score, err := backend.AttemptScore(ctx, in.ID, in.ScoreID)
		if err != nil {
			return nil, apiError(err)
		}
		return &scoreOutput{score}, nil
	})
	type gradesOutput struct{ Body service.GradePage }
	huma.Register(app, operationV2("GET", "/attempts/{id}/grade-runs", "list-grade-runs", 200), func(ctx context.Context, in *readInput) (*gradesOutput, error) {
		out, err := backend.Grades(ctx, in.ID, in.Cursor, in.Limit)
		if err != nil {
			return nil, apiError(err)
		}
		return &gradesOutput{out}, nil
	})
	type evaluatorsOutput struct{ Body []domain.EvaluatorRevision }
	huma.Register(app, operationV2("GET", "/evaluators", "list-evaluators", 200), func(ctx context.Context, in *struct{}) (*evaluatorsOutput, error) {
		out, err := backend.GradeEvaluators(ctx)
		if err != nil {
			return nil, apiError(err)
		}
		return &evaluatorsOutput{out}, nil
	})
}
