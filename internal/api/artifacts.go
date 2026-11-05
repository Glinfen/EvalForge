package api

import (
	"context"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
)

type artifactInput struct {
	ID   string `path:"id" format:"uuid"`
	Name string `path:"name" enum:"agent.json,agent.stderr.log,diff.patch,verifier.log"`
}
type artifactOutput struct {
	ContentType        string `header:"Content-Type"`
	ContentDisposition string `header:"Content-Disposition"`
	ETag               string `header:"ETag"`
	CacheControl       string `header:"Cache-Control"`
	NoSniff            string `header:"X-Content-Type-Options"`
	Truncated          string `header:"X-Artifact-Truncated"`
	Body               []byte
}

func registerArtifacts(app huma.API, backend Backend) {
	op := operation("GET", "/attempts/{id}/artifacts/{name}", "download-attempt-artifact", 200)
	op.Summary = "Download a registered, redacted artifact"
	op.Description = "Only terminal attempts and the four committed artifact names are accepted. Checksums and size limits are verified before returning bytes. Structured execution results remain available from GET /attempts/{id}."
	op.Responses = map[string]*huma.Response{"200": {Description: "Verified artifact bytes", Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Type: "object"}}, "text/plain": {Schema: &huma.Schema{Type: "string"}}}}}
	huma.Register(app, op, func(ctx context.Context, in *artifactInput) (*artifactOutput, error) {
		f, err := backend.Artifact(ctx, in.ID, in.Name)
		if err != nil {
			return nil, apiError(err)
		}
		return &artifactOutput{ContentType: f.ContentType, ContentDisposition: `attachment; filename="` + f.Name + `"`, ETag: `"` + f.SHA256 + `"`, CacheControl: "private, no-store", NoSniff: "nosniff", Truncated: strconv.FormatBool(f.Truncated), Body: f.Data}, nil
	})
}
