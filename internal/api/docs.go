package api

import "github.com/danielgtaylor/huma/v2"

func docsConfig() huma.Config {
	cfg := huma.DefaultConfig("EvalForge", "0.4.0")
	cfg.Info.Description = "Use the EvalForge API to schedule coding agent evaluations, compare results and inspect execution traces. Authenticate with a Bearer token using Authorize. Select registered dataset and profile IDs from the catalog, submit with an Idempotency-Key and poll the returned ID. Fake runs use simulated results. Keep tokens out of URLs and examples."
	cfg.DocsRenderer = huma.DocsRendererSwaggerUI
	cfg.DocsRendererConfig = map[string]any{"persistAuthorization": false, "validatorUrl": nil, "displayRequestDuration": true}
	cfg.RejectUnknownQueryParameters = true
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{"bearer": {Type: "http", Scheme: "bearer"}}
	return cfg
}
