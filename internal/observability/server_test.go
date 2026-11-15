package observability

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsExportAuthorizationAndCommittedValues(t *testing.T) {
	m := New()
	m.ActiveOwners.Set(2)
	m.TraceEvents.WithLabelValues("new").Add(3)
	m.Grades.WithLabelValues("succeeded", "").Inc()
	m.ScoresPublished.Add(4)
	m.TraceCommit.Observe(.01)
	h := Handler(m, "fixture-token")
	for _, authorization := range []string{"", "fixture-token", "Bearer wrong"} {
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("Authorization", authorization)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer fixture-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	for _, want := range []string{"acp_execution_active_owners 2", `acp_trace_events_total{outcome="new"} 3`, `acp_grade_runs_total{error_category="",state="succeeded"} 1`, "acp_scores_published_total 4", "acp_trace_commit_seconds_count 1"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal("missing", want)
		}
	}
	for _, forbidden := range []string{"fixture-token", "attempt_id", "resource_id", "case_id"} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatal("unbounded or sensitive label")
		}
	}
	stop, err := Start(context.Background(), "", "", m)
	if err != nil {
		t.Fatal(err)
	}
	stop()
}
