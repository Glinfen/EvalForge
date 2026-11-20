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

func TestRuleATIFRequirements(t *testing.T) {
	current := evaluation.Rules("sha256:" + strings.Repeat("a", 64))
	old := json.RawMessage(`{"atif":"ATIF-v1.8","offline":true}`)
	for _, tc := range []struct {
		schema          string
		current, legacy bool
	}{
		{"ATIF-v1.7", true, false}, {"ATIF-v1.8", true, true},
		{"ATIF-v1.6", false, false}, {"ATIF-v1.9", false, false},
		{"ATIF-v2.0", false, false}, {"", false, false}, {"unavailable", false, false},
	} {
		if evaluation.SupportsRuleATIF(current.Requirements, tc.schema) != tc.current ||
			evaluation.SupportsRuleATIF(old, tc.schema) != tc.legacy ||
			evaluation.SupportsRuleATIF(json.RawMessage(`{"offline":true}`), tc.schema) != tc.legacy {
			t.Errorf("unexpected evaluator compatibility for %q", tc.schema)
		}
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

func TestNativeHarborRewardsPreserveTheDatasetOutcome(t *testing.T) {
	run := runner.RunV2{AttemptID: uuid.NewString(), InitialGradeID: uuid.NewString()}
	ev := domain.EvaluatorRevision{Name: "harbor-native-verifier", Revision: "1",
		Config: json.RawMessage(`{"reward_mapping":"harbor_rewards_v1","pass_mapping":"binary_reward_v1"}`)}
	artifact := domain.ArtifactV2{ID: uuid.NewString(), SHA256: strings.Repeat("c", 64)}
	for _, tc := range []struct {
		rewards, passed, status string
	}{
		{`{"reward":1.0}`, "true", "valid"},
		{`{"reward":0}`, "false", "valid"},
		{`{"reward":0.25}`, "null", "not_supported"},
		{`{"reward":1,"quality":0.5}`, "null", "not_supported"},
		{`{"tests":5,"coverage":0.75}`, "null", "not_supported"},
		{`{}`, "null", "not_supported"},
	} {
		raw := []byte(`{"schema":"acp.verifier/2","verifier_revision":"harbor-native-verifier@1","contract":"harbor_rewards_v1","state":"succeeded","measurements":{},"error_category":null,"rewards":` + tc.rewards + `}`)
		out, err := evaluation.ImportVerifier(run, ev, raw, artifact)
		if err != nil || out.State != domain.Succeeded || len(out.Scores) != 1 {
			t.Fatal(tc, out, err)
		}
		score := out.Scores[0]
		if err := score.Validate(); err != nil || score.Status != tc.status || string(score.Value) != tc.passed ||
			score.Evidence[0].ID != artifact.ID || tc.status == "not_supported" && score.Evidence[0].Pointer != "/rewards" {
			t.Fatal(tc, score, err)
		}
	}
	ev.Config = json.RawMessage(`{"reward_mapping":"harbor_rewards_v1","pass_mapping":"none"}`)
	endpoint := []byte(`{"schema":"acp.verifier/2","verifier_revision":"harbor-native-verifier@1","contract":"harbor_rewards_v1","state":"succeeded","measurements":{},"error_category":null,"rewards":{"reward":1}}`)
	unmapped, err := evaluation.ImportVerifier(run, ev, endpoint, artifact)
	if err != nil || unmapped.State != domain.Succeeded || unmapped.Scores[0].Status != "not_supported" {
		t.Fatal(unmapped, err)
	}
	raw := []byte(`{"schema":"acp.verifier/2","verifier_revision":"harbor-native-verifier@1","contract":"harbor_rewards_v1","state":"failed","rewards":null,"measurements":{},"error_category":"verifier_error","native_type":"VerifierTimeoutError"}`)
	out, err := evaluation.ImportVerifier(run, ev, raw, artifact)
	if err != nil || out.State != domain.Failed || len(out.Scores) != 0 || out.Error.NativeType != "VerifierTimeoutError" {
		t.Fatal(out, err)
	}
	for _, stage := range []string{"preparing", "cleanup"} {
		record := []byte(`{"schema":"acp.verifier/3","verifier_revision":"harbor-native-verifier@1","contract":"harbor_rewards_v1","state":"failed","rewards":null,"measurements":{},"error_category":"resource_error","native_type":"ToolCleanupError","primary_error":"CancelledError","error_stage":"` + stage + `"}`)
		out, err := evaluation.ImportVerifier(run, ev, record, artifact)
		if err != nil || len(out.Scores) != 0 || out.Error == nil || out.Error.Stage != stage || out.Error.NativeType != "ToolCleanupError" || evaluation.ErrorSource(out.Error.Category) != "platform" {
			t.Fatal(stage, out, err)
		}
	}
}
