//go:build integration

package service_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/runner"
	"github.com/jackc/pgx/v5"
)

func TestMetricsPublishedFactsSurviveReplay(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", true)
	read := func() float64 {
		t.Helper()
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("Authorization", "Bearer fixture-token")
		w := httptest.NewRecorder()
		observability.Handler(observability.Default, "fixture-token").ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		for _, line := range strings.Split(w.Body.String(), "\n") {
			if strings.HasPrefix(line, "acp_scores_published_total ") {
				value, err := strconv.ParseFloat(strings.Fields(line)[1], 64)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
		}
		t.Fatal("metric missing")
		return 0
	}
	before := read()
	err := e.s.FinalizeV2(e.ctx, e.e, result, func(context.Context, pgx.Tx) error { return errors.New("fixture rollback") })
	if err == nil || read() != before {
		t.Fatal("rolled-back score was exported")
	}
	for range 2 {
		if err = e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
			t.Fatal(err)
		}
	}
	if read() != before+1 { // The fixed verifier record publishes exactly one score.
		t.Fatal("publication or replay counted incorrectly")
	}
}

func TestMetricsRestoreCleanupOccupancy(t *testing.T) {
	e := newExecutionEnvV2(t)
	e.claim(t)
	if _, err := e.s.Pool.Exec(e.ctx, `UPDATE attempts SET state='cleanup_required' WHERE id=$1`, e.e.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	h := &runner.Harbor{Control: func(context.Context, []byte) ([]byte, error) {
		return []byte(`{"owners":["attempt:unmatched-fixture"]}`), nil
	}}
	if err := e.s.RestoreAdmission(e.ctx, 3, h, 1); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer fixture-token")
	w := httptest.NewRecorder()
	observability.Handler(observability.Default, "fixture-token").ServeHTTP(w, r)
	for _, want := range []string{"acp_execution_active_owners 2\n", "acp_execution_cleanup_required 1\n", "acp_execution_orphan_owners 1\n"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal("restored gauge missing", want)
		}
	}
}
