package api

import (
	"context"
	"reflect"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

func registerReports(app huma.API, backend Backend) {
	type historyInput struct {
		ID     string `path:"id" format:"uuid"`
		Limit  int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		Cursor string `query:"cursor" maxLength:"1024"`
	}
	type historyOutput struct{ Body service.ReportPage }
	huma.Register(app, operationV2("GET", "/experiments/{id}/assessments", "list-sealed-assessments", 200), func(ctx context.Context, in *historyInput) (*historyOutput, error) {
		page, err := backend.ReportHistory(ctx, in.ID, service.PageInput{Limit: in.Limit, Cursor: in.Cursor})
		if err != nil {
			return nil, apiError(err)
		}
		return &historyOutput{page}, nil
	})
	type input struct {
		ID     string `path:"id" format:"uuid"`
		Format string `query:"format" enum:"markdown,json" default:"markdown"`
	}
	type output struct {
		ContentType        string `header:"Content-Type"`
		ContentDisposition string `header:"Content-Disposition"`
		CacheControl       string `header:"Cache-Control"`
		NoSniff            string `header:"X-Content-Type-Options"`
		ETag               string `header:"ETag"`
		Body               []byte
	}
	op := operationV2("GET", "/assessments/{id}/report", "export-assessment-report", 200)
	op.Responses = map[string]*huma.Response{"200": {
		Description: "Deterministic export of a sealed assessment",
		Content: map[string]*huma.MediaType{
			"text/markdown":    {Schema: &huma.Schema{Type: "string"}},
			"application/json": {Schema: app.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[evaluation.FixedReport](), true, "FixedReport")},
		},
	}}
	huma.Register(app, op, func(ctx context.Context, in *input) (*output, error) {
		f, err := backend.AssessmentExport(ctx, in.ID, in.Format)
		if err != nil {
			return nil, apiError(err)
		}
		return &output{f.ContentType, `attachment; filename="` + f.Name + `"`, "private, no-store", "nosniff", `"` + domain.SHA256(f.Data) + `"`, f.Data}, nil
	})
}
