package api

import (
	"agentcontrolplane/internal/service"
	"context"
	"github.com/danielgtaylor/huma/v2"
)

func registerPreparations(app huma.API, b Backend) {
	type membersIn struct{ Body service.HarborDatasetRef }
	type membersOut struct{ Body service.HarborMembers }
	huma.Register(app, operationV2("POST", "/harbor/members", "list-harbor-members", 200), func(ctx context.Context, in *membersIn) (*membersOut, error) {
		r, err := b.HarborMembers(ctx, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &membersOut{r}, nil
	})
	type search struct {
		Kind   string `query:"kind" enum:"agent,benchmark"`
		Search string `query:"search" maxLength:"256"`
		Offset int    `query:"offset" minimum:"0"`
		Limit  int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
	}
	type catalog struct{ Body service.HarborCatalogPage }
	huma.Register(app, operationV2("GET", "/harbor/catalog", "harbor-catalog", 200), func(ctx context.Context, in *search) (*catalog, error) {
		r, err := b.HarborCatalog(ctx, in.Kind, in.Search, in.Offset, in.Limit)
		if err != nil {
			return nil, apiError(err)
		}
		return &catalog{r}, nil
	})
	type selection struct{ Body service.HarborSelection }
	type preview struct{ Body service.HarborPreview }
	huma.Register(app, operationV2("POST", "/preparations/preview", "preview-preparation", 200), func(ctx context.Context, in *selection) (*preview, error) {
		r, err := b.PreviewHarbor(ctx, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &preview{r}, nil
	})
	type confirm struct {
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128"`
		Body service.PreparationConfirm
	}
	type accepted struct {
		Status int
		Body   service.PreparationAccepted
	}
	huma.Register(app, operationV2("POST", "/preparations", "confirm-preparation", 202), func(ctx context.Context, in *confirm) (*accepted, error) {
		r, err := b.ConfirmPreparation(ctx, in.Key, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &accepted{r.Status, r.Body}, nil
	})
	type job struct{ Body service.PreparationView }
	huma.Register(app, operationV2("GET", "/preparations/{id}", "get-preparation", 200), func(ctx context.Context, in *taskInput) (*job, error) {
		r, err := b.Preparation(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &job{r}, nil
	})
	huma.Register(app, operationV2("POST", "/preparations/{id}/cancel", "cancel-preparation", 200), func(ctx context.Context, in *taskInput) (*job, error) {
		r, err := b.CancelPreparation(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &job{r}, nil
	})
}
