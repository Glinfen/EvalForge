// openapi exports registered routes without a database or credentials.
package main

import (
	"agentcontrolplane/internal/api"
	"context"
	"encoding/json"
	"flag"
	"github.com/gin-gonic/gin"
	"os"
)

func main() {
	output := flag.String("out", "web/openapi.json", "schema output")
	flag.Parse()
	gin.SetMode(gin.ReleaseMode)
	app, err := api.NewServer("schema-export-only", nil, func(context.Context) error { return nil })
	if err != nil {
		panic(err)
	}
	data, err := json.MarshalIndent(app.API.OpenAPI(), "", "  ")
	if err != nil {
		panic(err)
	}
	if err = os.WriteFile(*output, append(data, '\n'), 0644); err != nil {
		panic(err)
	}
}
