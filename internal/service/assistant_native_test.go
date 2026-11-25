package service

import (
	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/domain"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAnalysisNativeLifecycleSources(t *testing.T) {
	cut := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, msg string
		execution any
		want      string
	}{
		{"setup", "docker create timed out; create=unknown; secret=fixture", nil, "container create"},
		{"cleanup", "native command cleanup was not confirmed; AgentTimeoutError", map[string]string{"started_at": cut.Add(-time.Hour).Format(time.RFC3339)}, "agent timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trial, _ := json.Marshal(map[string]any{"task_name": "fixture", "finished_at": cut, "agent_execution": tc.execution, "verifier": nil, "exception_info": map[string]any{"exception_type": "DockerError", "exception_message": tc.msg}})
			h := domain.SHA256(trial)
			source := func(hash string) []byte {
				b, _ := json.Marshal(map[string]any{"sha256": hash, "trial": json.RawMessage(trial)})
				return b
			}
			project := func(data []byte, when time.Time) []analysis.Fact {
				var facts []analysis.Fact
				err := projectTrial(data, when, analysis.Fact{Attempt: "selected"}, func(f analysis.Fact) error { facts = append(facts, f); return nil })
				if err != nil {
					t.Fatal(err)
				}
				return facts
			}
			facts := project(source(h), cut)
			if len(facts) != 2 || facts[0].Value != "verifier did not start" || facts[1].SHA != h || !strings.Contains(facts[1].Value, tc.want) || strings.Contains(facts[1].Value, "secret") {
				t.Fatal(facts)
			}
			if len(project(source(strings.Repeat("a", 64)), cut)) != 0 || len(project(source(h), cut.Add(-time.Second))) != 0 {
				t.Fatal("unbound or late source accepted")
			}
		})
	}
	// The schema alone supplies no observation if its phase was absent in the raw source.
	x := []byte(`{"task_name":"old","finished_at":"2026-11-19T00:00:00Z"}`)
	wrapped, _ := json.Marshal(map[string]any{"sha256": domain.SHA256(x), "trial": json.RawMessage(x)})
	projectTrial(wrapped, cut, analysis.Fact{}, func(analysis.Fact) error { t.Fatal("missing field treated as a measured phase"); return nil })

}
