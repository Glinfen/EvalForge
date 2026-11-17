package service

import (
	"context"

	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/store"
)

type ReportFile struct {
	Data              []byte
	ContentType, Name string
}

type ReportPage struct {
	Items      []store.SealedReport `json:"items"`
	NextCursor string               `json:"next_cursor,omitempty"`
}

func (s *Service) ReportHistory(ctx context.Context, id string, in PageInput) (ReportPage, error) {
	id, err := normalizeID(id)
	if err != nil {
		return ReportPage{}, err
	}
	scope := "sealed_reports:" + id
	limit, before, last, err := pageBoundary(in, scope)
	if err != nil {
		return ReportPage{}, err
	}
	st := store.New(s.Pool)
	if _, err := st.Experiment(ctx, id); err != nil {
		return ReportPage{}, translate(err)
	}
	items, err := st.ReportHistory(ctx, id, limit+1, before, last)
	if err != nil {
		return ReportPage{}, translate(err)
	}
	out := ReportPage{Items: items}
	if len(items) > limit {
		out.Items = items[:limit]
		out.NextCursor = pageCursor(items[limit-1].Cutoff, items[limit-1].ID, scope)
	}
	return out, nil
}

func (s *Service) AssessmentExport(ctx context.Context, id, format string) (ReportFile, error) {
	var file ReportFile
	switch format {
	case "json":
		file.ContentType = "application/json"
		file.Name = "assessment-" + id + ".json"
	case "markdown":
		file.ContentType = "text/markdown; charset=utf-8"
		file.Name = "assessment-" + id + ".md"
	default:
		return file, problem(422, "invalid_format", "请选择 Markdown 或 JSON。")
	}
	r, err := s.Assessment(ctx, id)
	if err != nil {
		return file, err
	}
	file.Data, err = evaluation.RenderReport(r, format)
	return file, err
}
