//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
)

func TestHTTPAssessmentComparisonAndFrozenProtocol(t *testing.T) {
	for _, name := range []string{"compatible", "budget", "agent_undeclared", "agent_declared"} {
		t.Run(name, func(t *testing.T) {
			e := newExperimentEnv(t, func(c *domain.CatalogRegistration) {
				if name == "budget" {
					c.Profiles[1].Config.Budget.MaxCostUSD = "1.00"
				}
				if strings.HasPrefix(name, "agent_") {
					c.Profiles[1].Config.Versions.Agent = "fixture-2"
					c.Profiles[1].Preparation.Evidence.Versions = c.Profiles[1].Config.Versions
				}
			})
			if name == "agent_declared" {
				e.input.Protocol = &evaluation.Protocol{ComparisonVariables: []string{"agent"}}
			}
			experiment := e.create(t, "experiment")
			if _, err := e.backend.Pool.Exec(e.ctx, `UPDATE experiments SET evaluation_protocol='{}' WHERE id=$1`, experiment.ExperimentID); err == nil {
				t.Fatal("experiment protocol mutable")
			}
			preview := request(e.http, "GET", "/api/v2/experiments/"+experiment.ExperimentID+"/assessment-preview", "", "Bearer "+testToken, "", false)
			var p evaluation.AssessmentReport
			if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &p) != nil || !p.Provisional {
				t.Fatal(preview.Code, preview.Body.String())
			}
			for _, item := range e.samples(t, experiment.ExperimentID) {
				a, err := store.New(e.backend.Pool).Attempt(e.ctx, item.Attempts[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				if err = e.backend.ExecuteAttemptV2(e.ctx, a.ID, *a.RiverJobID, func(context.Context, pgx.Tx) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			in := service.AssessmentInput{ExperimentID: experiment.ExperimentID, BaselineProfileID: e.input.ProfileIDs[1]}
			raw, _ := json.Marshal(in)
			w := request(e.http, "POST", "/api/v2/assessments", string(raw), "Bearer "+testToken, "assessment", false)
			if w.Code != 202 {
				t.Fatal(w.Code, w.Body.String())
			}
			var created service.AssessmentCreated
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			w = request(e.http, "GET", "/api/v2/assessments/"+created.ID, "", "Bearer "+testToken, "", false)
			var report evaluation.AssessmentReport
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &report) != nil {
				t.Fatal(w.Code, w.Body.String())
			}
			c := report.Comparison
			want := name == "compatible" || name == "agent_declared"
			if c == nil || c.Compatible != want || c.BaselineProfileID != in.BaselineProfileID || c.PairedValid != 0 || c.Transitions["unpaired"] != 2 || c.ValidDeltaPP != nil {
				t.Fatal(c)
			}
			if !want && (c.PlannedDeltaPP != nil || len(c.Reasons) == 0) {
				t.Fatal("incompatible comparison", c)
			}
			export := request(e.http, "GET", "/api/v2/assessments/"+created.ID+"/report?format=json", "", "Bearer "+testToken, "", false)
			var doc evaluation.FixedReport
			if export.Code != 200 || json.Unmarshal(export.Body.Bytes(), &doc) != nil || doc.Comparison == nil || doc.Comparison.Compatible != want || len(doc.Configurations) != 2 {
				t.Fatalf("fixed comparison: %d %s", export.Code, export.Body.String())
			}
			switch name {
			case "compatible":
				if len(doc.Differences) != 0 {
					t.Fatal(doc.Differences)
				}
			case "budget":
				if len(doc.Differences) != 1 || doc.Differences[0].Field != "budget" || !strings.Contains(string(doc.Differences[0].Baseline), `"1.00"`) {
					t.Fatal(doc.Differences)
				}
			default:
				if len(doc.Differences) != 1 || doc.Differences[0].Field != "versions" {
					t.Fatal(doc.Differences)
				}
			}
			for _, s := range report.Summaries {
				if s.N != 2 || s.V != 0 || s.Buckets["unscored"] != 2 {
					t.Fatal("missing fake scores became pass/fail", s)
				}
			}
			for _, secret := range []string{"credential_ref", "task_path", "/data/"} {
				if strings.Contains(w.Body.String(), secret) {
					t.Fatal("private config", secret)
				}
			}
		})
	}
}
