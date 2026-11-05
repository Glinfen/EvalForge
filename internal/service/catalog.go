package service

import (
	"context"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
)

type CaseSummary struct {
	ID            string `json:"id"`
	Goal          string `json:"goal"`
	TaskType      string `json:"task_type"`
	Difficulty    string `json:"difficulty"`
	FixtureSHA256 string `json:"fixture_sha256"`
}
type DatasetView struct {
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	Version        string        `json:"version"`
	ManifestSHA256 string        `json:"manifest_sha256"`
	SourceSHA256   string        `json:"source_sha256"`
	Cases          []CaseSummary `json:"cases"`
}

func datasetView(d domain.Dataset) DatasetView {
	v := DatasetView{ID: d.ID, Name: d.Name, Version: d.Version, ManifestSHA256: d.ManifestSHA256, SourceSHA256: d.SourceSHA256, Cases: []CaseSummary{}}
	for _, c := range d.Manifest.Tasks {
		v.Cases = append(v.Cases, CaseSummary{c.ID, c.Goal, c.TaskType, c.Difficulty, c.FixtureSHA256})
	}
	return v
}
func (s *Service) Datasets(ctx context.Context) ([]DatasetView, error) {
	data, err := store.New(s.Pool).Datasets(ctx)
	if err != nil {
		return nil, translate(err)
	}
	out := []DatasetView{}
	for _, d := range data {
		out = append(out, datasetView(d))
	}
	return out, nil
}
func (s *Service) Dataset(ctx context.Context, id string) (DatasetView, error) {
	id, err := normalizeID(id)
	if err != nil {
		return DatasetView{}, err
	}
	d, err := store.New(s.Pool).Dataset(ctx, id)
	return datasetView(d), translate(err)
}

type ProfileView struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`
	Revision      string        `json:"revision"`
	SourceKind    string        `json:"source_kind"`
	Enabled       bool          `json:"enabled"`
	ConfigSHA256  string        `json:"config_sha256"`
	RunnerImageID string        `json:"runner_image_id"`
	Budget        domain.Budget `json:"budget"`
	Provider      string        `json:"provider,omitempty"`
	Model         string        `json:"model,omitempty"`
}

func (s *Service) Profiles(ctx context.Context) ([]ProfileView, error) {
	profiles, err := store.New(s.Pool).Profiles(ctx)
	if err != nil {
		return nil, translate(err)
	}
	out := []ProfileView{}
	for _, p := range profiles {
		out = append(out, ProfileView{p.ID, p.Name, p.Revision, p.SourceKind, p.Enabled, p.ConfigSHA256, p.RunnerImageID, p.Config.Budget, p.Config.Provider, p.Config.Model})
	}
	return out, nil
}
