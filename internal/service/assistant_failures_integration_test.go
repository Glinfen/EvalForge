//go:build integration

package service_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentcontrolplane/internal/domain"
)

func TestAnalysisInterruptedExitAndEvidenceMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		exit         int
		write        bool
	}{
		{"lost_container", "interrupted", 0, false},
		{"failed_process", "assistant_execution_failed", 70, true},
		{"invalid_snapshot", "evidence_digest_mismatch", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, s, d, in := analysisFixture(t)
			if !domain.ValidID(in.AssessmentID) {
				t.Fatal("missing assessment")
			}
			job, err := s.CreateAnalysis(e.ctx, "failure", in)
			if err != nil {
				t.Fatal(err)
			}
			stop, done := startAnalysis(t, e.ctx, s, d, job.Body.ID)
			stop()
			<-done
			if tc.write {
				path := filepath.Join(s.DataRoot, "mvp", "assistant", job.Body.ID, "output", "report.json")
				data := `{"bundle_sha256":"` + strings.Repeat("0", 64) + `","findings":[],"steps":[],"case_analyses":[]}`
				if err = os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			d.state = "exited"
			d.exit = tc.exit
			// Persist the observed exit; a worker can stop here, before database publication.
			if err = s.ReconcileAnalyses(e.ctx); err != nil {
				t.Fatal(err)
			}
			d.state = ""
			if err = s.ExecuteAnalysis(e.ctx, job.Body.ID); err != nil {
				t.Fatal(err)
			}
			got, err := s.Analysis(e.ctx, job.Body.ID)
			if err != nil || got.State != "failed" || got.Reason != tc.reason || got.Report != nil || d.starts != 1 {
				t.Fatal(got.State, got.Reason, err)
			}
		})
	}
}
