package api

import "github.com/danielgtaylor/huma/v2"

func docsConfig() huma.Config {
	cfg := huma.DefaultConfig("Agent Control Plane", "0.4.0")
	cfg.Info.Description = "Single-host task and evaluation API. Use Authorize with a Bearer token, select registered dataset/profile IDs from the catalog, then submit with an Idempotency-Key. Poll the returned Attempt or Batch ID. Fake results are simulations, not model evaluations. Tokens are never placed in URLs or examples."
	cfg.DocsRenderer = huma.DocsRendererSwaggerUI
	cfg.DocsRendererConfig = map[string]any{"persistAuthorization": false, "validatorUrl": nil, "displayRequestDuration": true}
	cfg.RejectUnknownQueryParameters = true
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{"bearer": {Type: "http", Scheme: "bearer"}}
	return cfg
}
