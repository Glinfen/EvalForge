package api

import (
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"context"
	"github.com/danielgtaylor/huma/v2"
	"time"
)

func registerAnalysis(app huma.API, b Backend) {
	type readinessOutput struct{ Body service.AnalysisReadiness }
	huma.Register(app, operationV2("GET", "/assistant-readiness", "get-assistant-readiness", 200), func(ctx context.Context, in *struct{}) (*readinessOutput, error) {
		v, err := b.AnalysisReadiness(ctx)
		if err != nil {
			return nil, apiError(err)
		}
		return &readinessOutput{v}, nil
	})
	type create struct {
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128"`
		Body service.AnalysisInput
	}
	type accepted struct {
		Status int
		Body   service.AnalysisAccepted
	}
	huma.Register(app, operationV2("POST", "/assistant-runs", "create-assessment-analysis", 202), func(ctx context.Context, in *create) (*accepted, error) {
		v, e := b.CreateAnalysis(ctx, in.Key, in.Body)
		if e != nil {
			return nil, apiError(e)
		}
		return &accepted{v.Status, v.Body}, nil
	})
	type job struct{ Body service.AnalysisRun }
	huma.Register(app, operationV2("GET", "/assistant-runs/{id}", "get-assessment-analysis", 200), func(ctx context.Context, in *taskInput) (*job, error) {
		v, e := b.Analysis(ctx, in.ID)
		if e != nil {
			return nil, apiError(e)
		}
		return &job{v}, nil
	})
	huma.Register(app, operationV2("POST", "/assistant-runs/{id}/cancel", "cancel-assessment-analysis", 200), func(ctx context.Context, in *taskInput) (*job, error) {
		v, e := b.CancelAnalysis(ctx, in.ID)
		if e != nil {
			return nil, apiError(e)
		}
		return &job{v}, nil
	})
	type candidateOutput struct{ Body service.AdapterCandidate }
	huma.Register(app, operationV2("GET", "/adapter-candidates/{id}", "get-adapter-candidate", 200), func(ctx context.Context, in *taskInput) (*candidateOutput, error) {
		v, e := b.AdapterCandidate(ctx, in.ID)
		if e != nil {
			return nil, apiError(e)
		}
		return &candidateOutput{v}, nil
	})
	type publishInput struct {
		ID   string `path:"id" format:"uuid"`
		Body service.CandidatePublish
	}
	huma.Register(app, operationV2("POST", "/adapter-candidates/{id}/publish", "publish-adapter-candidate", 200), func(ctx context.Context, in *publishInput) (*candidateOutput, error) {
		v, e := b.PublishAdapter(ctx, in.ID, in.Body)
		if e != nil {
			return nil, apiError(e)
		}
		return &candidateOutput{v}, nil
	})
	type smokeInput struct {
		ID   string `path:"id" format:"uuid"`
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128"`
		Body service.CandidateSmokeInput
	}
	huma.Register(app, operationV2("POST", "/adapter-candidates/{id}/live-smoke", "start-adapter-live-smoke", 202), func(ctx context.Context, in *smokeInput) (*accepted, error) {
		v, e := b.StartAdapterSmoke(ctx, in.ID, in.Key, in.Body)
		if e != nil {
			return nil, apiError(e)
		}
		return &accepted{v.Status, v.Body}, nil
	})
	type history struct{ Body service.AnalysisHistory }
	huma.Register(app, operationV2("GET", "/assessments/{id}/assistant-runs", "list-assessment-analyses", 200), func(ctx context.Context, in *taskInput) (*history, error) {
		v, e := b.AnalysisHistory(ctx, in.ID)
		if e != nil {
			return nil, apiError(e)
		}
		return &history{v}, nil
	})
	type page struct {
		ID     string    `path:"id" format:"uuid"`
		Cutoff time.Time `query:"cutoff" required:"false"`
		Offset int       `query:"offset" minimum:"0"`
		Limit  int       `query:"limit" minimum:"1" maximum:"100" default:"30"`
	}
	type usage struct{ Body store.UsagePage }
	huma.Register(app, operationV2("GET", "/assistant-runs/{id}/usage", "get-analysis-usage", 200), func(ctx context.Context, in *page) (*usage, error) {
		v, e := b.AnalysisUsage(ctx, in.ID, in.Cutoff, in.Offset, in.Limit)
		if e != nil {
			return nil, apiError(e)
		}
		return &usage{v}, nil
	})
}
