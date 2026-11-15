package api

import (
	"context"
	"io"
	"net/http"
	"strconv"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

func registerTraces(app huma.API, backend Backend) {
	type eventInput struct {
		ID    string `path:"id" format:"uuid"`
		After int64  `query:"after" minimum:"0" default:"0"`
		Limit int    `query:"limit" default:"100" minimum:"1" maximum:"500"`
	}
	type eventOutput struct{ Body domain.TracePage }
	huma.Register(app, operationV2("GET", "/attempts/{id}/events", "list-trace-events", 200), func(ctx context.Context, in *eventInput) (*eventOutput, error) {
		out, err := backend.TraceEvents(ctx, in.ID, in.After, in.Limit)
		if err != nil {
			return nil, apiError(err)
		}
		return &eventOutput{out}, nil
	})
	type revisionInput struct {
		ID      string `path:"id" format:"uuid"`
		Include string `query:"include" format:"uuid" doc:"Include this pinned revision in the bounded history for the attempt."`
	}
	type revisionOutput struct{ Body []domain.ListedTraceRevision }
	huma.Register(app, operationV2("GET", "/attempts/{id}/trace-revisions", "list-trace-revisions", 200), func(ctx context.Context, in *revisionInput) (*revisionOutput, error) {
		out, err := backend.TraceRevisions(ctx, in.ID, in.Include)
		if err != nil {
			return nil, apiError(err)
		}
		return &revisionOutput{out}, nil
	})
	type nodesInput struct {
		ID     string `path:"id" format:"uuid"`
		Cursor string `query:"cursor" maxLength:"1024"`
		Kind   string `query:"kind" enum:"step,tool_call,model_call,guardrail_event"`
		Step   int64  `query:"step" minimum:"0"`
		Errors bool   `query:"errors"`
		Limit  int    `query:"limit" default:"100" minimum:"1" maximum:"500"`
	}
	type nodesOutput struct{ Body domain.TraceNodePage }
	huma.Register(app, operationV2("GET", "/trace-revisions/{id}/nodes", "list-trace-nodes", 200), func(ctx context.Context, in *nodesInput) (*nodesOutput, error) {
		out, err := backend.TraceNodes(ctx, in.ID, service.NodeQuery{Cursor: in.Cursor, Kind: in.Kind, Step: in.Step, Errors: in.Errors, Limit: in.Limit})
		if err != nil {
			return nil, apiError(err)
		}
		return &nodesOutput{out}, nil
	})
	type nodeInput struct {
		ID  string `path:"id" format:"uuid"`
		Key string `path:"node_key" pattern:"^[0-9a-f]{64}$"`
	}
	type nodeOutput struct{ Body domain.TraceNode }
	huma.Register(app, operationV2("GET", "/trace-revisions/{id}/nodes/{node_key}", "get-trace-node", 200), func(ctx context.Context, in *nodeInput) (*nodeOutput, error) {
		node, err := backend.TraceNode(ctx, in.ID, in.Key)
		if err != nil {
			return nil, apiError(err)
		}
		return &nodeOutput{node}, nil
	})
	type downloadOutput struct{ Body func(huma.Context) }
	op := operationV2("GET", "/artifacts/{id}", "download-published-artifact", 200)
	op.Responses = map[string]*huma.Response{"200": {Description: "Verified immutable artifact stream", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}}}
	huma.Register(app, op, func(ctx context.Context, in *taskInput) (*downloadOutput, error) {
		file, err := backend.ArtifactV2(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &downloadOutput{Body: func(response huma.Context) {
			defer file.Close()
			response.SetHeader("Content-Type", file.ContentType)
			response.SetHeader("Content-Length", strconv.FormatInt(file.Size, 10))
			response.SetHeader("Content-Disposition", `attachment; filename="`+file.Name+`"`)
			response.SetHeader("ETag", `"`+file.SHA256+`"`)
			response.SetHeader("Cache-Control", "private, no-store")
			response.SetHeader("X-Content-Type-Options", "nosniff")
			response.SetStatus(http.StatusOK)
			_, _ = io.CopyBuffer(response.BodyWriter(), file, make([]byte, 64*1024))
		}}, nil
	})
}
