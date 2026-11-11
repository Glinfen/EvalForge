package evaluation_test

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/runner"
	"encoding/json"
	"github.com/google/uuid"
	"os"
	"strings"
	"testing"
)

func TestRulesCodeAndMetricsArePinned(t *testing.T) {
	data, err := os.ReadFile("../../executor/acp_executor/rules.py")
	if err != nil {
		t.Fatal(err)
	}
	if domain.SHA256(data) != evaluation.RulesSHA256 {
		t.Fatal("Python evaluator changed without a registry revision")
	}
	if !strings.Contains(string(data), `REVISION = "`+evaluation.RulesRevision+`"`) {
		t.Fatal("Go registry and Python evaluator revision disagree")
	}
	a := evaluation.Rules("sha256:" + strings.Repeat("a", 64))
	b := evaluation.Rules("sha256:" + strings.Repeat("b", 64))
	if a.ID == b.ID || a.Network || a.UsesModel {
		t.Fatal("unbound evaluator")
	}
	oldRevision := "acp-rules-1-" + domain.SHA256([]byte(a.Image))[:12]
	if a.ID == uuid.NewSHA1(uuid.NameSpaceURL, []byte("acp/"+oldRevision)).String() {
		t.Fatal("accounting correction reused an immutable evaluator ID")
	}
}
func TestVerifierImportUsesRegisteredMappingAndIndependentOutcome(t *testing.T) {
	run := runner.RunV2{AttemptID: uuid.NewString(), InitialGradeID: uuid.NewString()}
	ev := domain.EvaluatorRevision{Name: "test-verifier", Revision: "1", Config: json.RawMessage(`{"reward_mapping":"binary_reward_v1"}`)}
	artifact := domain.ArtifactV2{ID: uuid.NewString(), SHA256: strings.Repeat("a", 64)}
	for _, value := range []string{"true", "false"} {
		reward := "0"
		if value == "true" {
			reward = "1"
		}
		raw := []byte(`{"schema":"acp.verifier/1","verifier_revision":"test-verifier@1","contract":"binary_reward_v1","state":"succeeded","passed":` + value + `,"rewards":{"reward":` + reward + `},"measurements":{},"error_category":null}`)
		out, err := evaluation.ImportVerifier(run, ev, raw, artifact)
		if err != nil || out.State != domain.Succeeded || len(out.Scores) != 1 || string(out.Scores[0].Value) != value || out.Scores[0].Validate() != nil {
			t.Fatal(out, err)
		}
		old := ev.Config
		ev.Config = json.RawMessage(`{}`)
		unsupported, err := evaluation.ImportVerifier(run, ev, raw, artifact)
		ev.Config = old
		if err != nil || unsupported.Scores[0].Status != "not_supported" || string(unsupported.Scores[0].Value) != "null" {
			t.Fatal(unsupported, err)
		}
	}
}
