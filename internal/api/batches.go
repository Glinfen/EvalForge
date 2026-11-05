package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"strconv"
	"strings"

	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
)

type batchCreateInput struct {
	IdempotencyKey string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"128" pattern:"^[!-~]+$"`
	Body           service.BatchInput
}
type batchCreatedOutput struct {
	Status int
	Body   service.BatchCreated
}
type csvOutput struct {
	ContentType        string `header:"Content-Type"`
	ContentDisposition string `header:"Content-Disposition"`
	Body               []byte
}

func registerBatches(app huma.API, backend Backend) {
	huma.Register(app, operation("POST", "/evaluation-batches", "create-evaluation-batch", 202), func(ctx context.Context, in *batchCreateInput) (*batchCreatedOutput, error) {
		r, err := backend.CreateBatch(ctx, in.IdempotencyKey, in.Body)
		if err != nil {
			return nil, apiError(err)
		}
		return &batchCreatedOutput{Status: r.Status, Body: r.Body}, nil
	})
	huma.Register(app, operation("GET", "/evaluation-batches/{id}", "get-evaluation-batch", 200), func(ctx context.Context, in *taskInput) (*struct{ Body service.BatchView }, error) {
		v, err := backend.Batch(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		return &struct{ Body service.BatchView }{v}, nil
	})
	op := operation("GET", "/evaluation-batches/{id}/results.csv", "export-evaluation-batch", 200)
	op.Responses = map[string]*huma.Response{"200": {Description: "Per-case results from the batch's original attempts", Content: map[string]*huma.MediaType{"text/csv": {Schema: &huma.Schema{Type: "string"}}}}}
	huma.Register(app, op, func(ctx context.Context, in *taskInput) (*csvOutput, error) {
		v, err := backend.Batch(ctx, in.ID)
		if err != nil {
			return nil, apiError(err)
		}
		data, err := batchCSV(v)
		if err != nil {
			return nil, apiError(err)
		}
		return &csvOutput{ContentType: "text/csv; charset=utf-8", ContentDisposition: `attachment; filename="batch-` + v.ID + `.csv"`, Body: data}, nil
	})
}

func batchCSV(v service.BatchView) ([]byte, error) {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	w.UseCRLF = true
	if err := w.Write([]string{"batch_id", "dataset_version_id", "manifest_sha256", "source_sha256", "profile_id", "source_kind", "batch_state", "case_id", "task_id", "attempt_id", "input_sha256", "state", "verdict", "error_category", "duration_ms", "cost_usd", "cost_status"}); err != nil {
		return nil, err
	}
	for _, item := range v.Items {
		duration, cost, category := "", "", ""
		if item.DurationMS != nil {
			duration = strconv.FormatInt(*item.DurationMS, 10)
		}
		if item.CostUSD != nil {
			cost = *item.CostUSD
		}
		if item.ErrorCategory != nil {
			category = *item.ErrorCategory
		}
		row := []string{v.ID, v.DatasetVersionID, v.ManifestSHA256, v.SourceSHA256, v.ProfileID, v.SourceKind, v.State, item.CaseID, item.TaskID, item.AttemptID, item.InputSHA256, string(item.State), string(item.Verdict), category, duration, cost, item.CostStatus}
		for i, value := range row {
			trimmed := strings.TrimLeft(value, " \t\r\n")
			if strings.HasPrefix(value, "\t") || strings.HasPrefix(value, "\r") || strings.HasPrefix(value, "\n") || len(trimmed) > 0 && strings.ContainsRune("=+-@", rune(trimmed[0])) {
				row[i] = "'" + value
			}
		}
		if err := w.Write(row); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return b.Bytes(), w.Error()
}
