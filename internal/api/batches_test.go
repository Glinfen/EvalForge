package api_test

import (
	"context"
	"encoding/csv"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
)

type csvBackend struct{ stubBackend }

func (*csvBackend) Batch(context.Context, string) (service.BatchView, error) {
	category := "=DANGEROUS(1,2)\nquoted \"text\""
	return service.BatchView{Batch: domain.Batch{ID: testID}, SourceKind: "fake", State: "completed", Items: []service.BatchCase{{CaseID: "case", State: domain.Failed, Verdict: domain.NotRun, ErrorCategory: &category, CostStatus: "unknown"}}}, nil
}
func TestBatchCSVContentAndEscaping(t *testing.T) {
	s := server(t, &csvBackend{})
	w := request(s, "GET", "/api/v1/evaluation-batches/"+testID+"/results.csv", "", "Bearer "+testToken, "", false)
	rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if w.Code != 200 || err != nil || len(rows) != 2 || len(rows[1]) != 17 {
		t.Fatalf("invalid raw CSV: %d %v %s", w.Code, err, w.Body.String())
	}
	if rows[1][13] != "'=DANGEROUS(1,2)\nquoted \"text\"" || rows[1][14] != "" || rows[1][15] != "" || rows[1][16] != "unknown" {
		t.Fatal("CSV changed missing values or failed to neutralize a formula", rows[1])
	}
	if w.Header().Get("Content-Type") != "text/csv; charset=utf-8" || w.Header().Get("Content-Disposition") != `attachment; filename="batch-`+testID+`.csv"` {
		t.Fatal(w.Header())
	}
}
