package api

import (
	"context"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

func registerBadCases(app huma.API, backend Backend, token string) {
	type createInput struct {
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
		Body service.BadCaseInput
	}
	type writeOutput struct {
		Status int
		Body   service.BadCaseCreated
	}
	huma.Register(app, operationV2("POST", "/bad-cases", "create-bad-case", 202), func(ctx context.Context, in *createInput) (*writeOutput, error) {
		in.Body.Notes = domain.RedactBadCaseText(in.Body.Notes, token)
		v, err := backend.CreateBadCase(ctx, in.Key, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &writeOutput{v.Status, v.Body}, nil
	})
	type patchInput struct {
		ID   string `path:"id" format:"uuid"`
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
		Body service.BadCasePatch
	}
	huma.Register(app, operationV2("PATCH", "/bad-cases/{id}", "revise-bad-case", 202), func(ctx context.Context, in *patchInput) (*writeOutput, error) {
		if in.Body.Notes != nil {
			notes := domain.RedactBadCaseText(*in.Body.Notes, token)
			in.Body.Notes = &notes
		}
		v, err := backend.ReviseBadCase(ctx, in.ID, in.Key, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &writeOutput{v.Status, v.Body}, nil
	})
	type detailInput struct {
		ID       string `path:"id" format:"uuid"`
		Revision string `query:"revision_id" format:"uuid"`
	}
	type detailOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         service.BadCaseView
	}
	huma.Register(app, operationV2("GET", "/bad-cases/{id}", "get-bad-case", 200), func(ctx context.Context, in *detailInput) (*detailOutput, error) {
		v, err := backend.BadCase(ctx, in.ID, in.Revision)
		if err != nil {
			return nil, apiError(err)
		}
		v.Revision.Annotation.Notes = domain.RedactBadCaseText(v.Revision.Annotation.Notes, token)
		return &detailOutput{"private, no-store", v}, nil
	})
	type exportOutput struct {
		ContentDisposition string `header:"Content-Disposition"`
		CacheControl       string `header:"Cache-Control"`
		ContentTypeOptions string `header:"X-Content-Type-Options"`
		Body               service.BadCaseExport
	}
	huma.Register(app, operationV2("GET", "/bad-cases/{id}/export", "export-bad-case", 200), func(ctx context.Context, in *detailInput) (*exportOutput, error) {
		v, err := backend.ExportBadCase(ctx, in.ID, in.Revision)
		if err != nil {
			return nil, apiError(err)
		}
		v.Revision.Annotation.Notes = domain.RedactBadCaseText(v.Revision.Annotation.Notes, token)
		return &exportOutput{`attachment; filename="bad-case-` + in.ID + `.json"`, "private, no-store", "nosniff", v}, nil
	})
	type listInput struct {
		Status     string `query:"status" enum:"open,triaged,resolved"`
		Category   string `query:"category" enum:"environment_integration,agent_behavior,tool,verifier,observation_missing,unknown"`
		Experiment string `query:"experiment_id" format:"uuid"`
		Sample     string `query:"sample_id" format:"uuid"`
		SourceKind string `query:"source_kind" enum:"fake,real"`
		Limit      int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		Cursor     string `query:"cursor" maxLength:"1024"`
	}
	type listOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         service.BadCasePage
	}
	huma.Register(app, operationV2("GET", "/bad-cases", "list-bad-cases", 200), func(ctx context.Context, in *listInput) (*listOutput, error) {
		v, err := backend.BadCases(ctx, service.BadCaseQuery{Status: in.Status, Category: in.Category, ExperimentID: in.Experiment, SampleID: in.Sample, SourceKind: in.SourceKind, Limit: in.Limit, Cursor: in.Cursor})
		if err != nil {
			return nil, apiError(err)
		}
		for i := range v.Items {
			v.Items[i].Notes = domain.RedactBadCaseText(v.Items[i].Notes, token)
		}
		return &listOutput{"private, no-store", v}, nil
	})
	type historyInput struct {
		ID     string `path:"id" format:"uuid"`
		Limit  int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		Cursor string `query:"cursor" maxLength:"1024"`
	}
	type historyOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         service.BadCaseRevisionPage
	}
	huma.Register(app, operationV2("GET", "/bad-cases/{id}/revisions", "list-bad-case-revisions", 200), func(ctx context.Context, in *historyInput) (*historyOutput, error) {
		v, err := backend.BadCaseRevisions(ctx, in.ID, service.PageInput{Limit: in.Limit, Cursor: in.Cursor})
		if err != nil {
			return nil, apiError(err)
		}
		for i := range v.Items {
			v.Items[i].Annotation.Notes = domain.RedactBadCaseText(v.Items[i].Annotation.Notes, token)
		}
		return &historyOutput{"private, no-store", v}, nil
	})
}
