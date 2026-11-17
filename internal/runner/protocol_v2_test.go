package runner

import (
	"agentcontrolplane/internal/domain"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, e := os.ReadFile(filepath.Join("../../testdata/vnext/protocol", name))
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestV2SharedProtocol(t *testing.T) {
	run, err := ParseRunV2(fixture(t, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ParseLaunchV2(fixture(t, "launch.json"), run); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"success", "test_failure", "verifier_error", "timed_out_pass", "user_cancelled", "trace_gap"} {
		t.Run(name, func(t *testing.T) {
			r, err := ParseResultV2(fixture(t, "result-"+name+".json"), run)
			if err != nil {
				t.Fatal(err)
			}
			if (name == "timed_out_pass" || name == "user_cancelled") && string(r.InitialEvaluation.Scores[0].Value) != "true" {
				t.Fatal("independent task.pass lost")
			}
			if name == "verifier_error" && r.AgentExecution.State != domain.Succeeded {
				t.Fatal("verifier changed agent outcome")
			}
		})
	}
	grade, err := ParseRunV2(fixture(t, "run-grade.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ParseResultV2(fixture(t, "result-grade.json"), grade); err != nil {
		t.Fatal(err)
	}
	var rejects []struct {
		Name     string
		Kind     string
		Document json.RawMessage
	}
	if err = json.Unmarshal(fixture(t, "reject-vectors.json"), &rejects); err != nil {
		t.Fatal(err)
	}
	for _, v := range rejects {
		t.Run(v.Name, func(t *testing.T) {
			var err error
			switch v.Kind {
			case "run":
				_, err = ParseRunV2(v.Document)
			case "launch":
				_, err = ParseLaunchV2(v.Document, run)
			case "result":
				_, err = ParseResultV2(v.Document, run)
			case "grade_result":
				_, err = ParseResultV2(v.Document, grade)
			default:
				t.Fatalf("unknown vector kind: %s", v.Kind)
			}
			if err == nil {
				t.Fatal("invalid contract accepted")
			}
		})
	}
	for _, raw := range []string{`{"x":1,"x":2}`, `{"x":"\ud800"}`, `{"x":"\udc00"}`, `{} {}`, `{"x":NaN}`} {
		if domain.DecodeStrict([]byte(raw), new(any)) == nil {
			t.Fatalf("ambiguous JSON accepted: %s", raw)
		}
	}
	var obj map[string]json.RawMessage
	json.Unmarshal(fixture(t, "result-success.json"), &obj)
	obj["result_sha256"] = json.RawMessage(`"0000000000000000000000000000000000000000000000000000000000000000"`)
	raw, _ := json.Marshal(obj)
	if _, err = ParseResultV2(raw, run); err == nil {
		t.Fatal("tampered hash accepted")
	}
	var runObj map[string]json.RawMessage
	json.Unmarshal(fixture(t, "run.json"), &runObj)
	delete(runObj, "evidence")
	raw, _ = json.Marshal(runObj)
	if _, err = ParseRunV2(raw); err == nil {
		t.Fatal("missing required field accepted")
	}
	json.Unmarshal(fixture(t, "run.json"), &runObj)
	runObj["evaluator_revision_id"] = json.RawMessage(`"00000000-0000-4000-8000-000000000099"`)
	raw, _ = json.Marshal(runObj)
	if _, err = ParseRunV2(raw); err == nil {
		t.Fatal("run hash did not bind evaluator")
	}
}
func TestV2SharedAcceptedBoundaries(t *testing.T) {
	run, err := ParseRunV2(fixture(t, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	grade, err := ParseRunV2(fixture(t, "run-grade.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name, Kind string
		Document   json.RawMessage
	}
	if err = json.Unmarshal(fixture(t, "accept-vectors.json"), &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			var err error
			switch v.Kind {
			case "result":
				_, err = ParseResultV2(v.Document, run)
			case "grade_result":
				_, err = ParseResultV2(v.Document, grade)
			case "launch":
				_, err = ParseLaunchV2(v.Document, run)
			default:
				t.Fatalf("unknown vector kind: %s", v.Kind)
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestV2CanonicalVectorsAndDispatch(t *testing.T) {
	var vectors []struct{ Input, Canonical, SHA256 string }
	if err := json.Unmarshal(fixture(t, "canonical-vectors.json"), &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		raw, err := domain.CanonicalJSON(json.RawMessage(v.Input))
		if err != nil || string(raw) != v.Canonical || domain.SHA256(raw) != v.SHA256 {
			t.Fatalf("canonical mismatch: %s %v", raw, err)
		}
	}
	if _, err := domain.ParseProfile(fixture(t, "profile.json"), "fake"); err != nil {
		t.Fatal(err)
	}
	if _, err := domain.ParseDataset(fixture(t, "dataset.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := domain.ParseSnapshot(fixture(t, "snapshot.json")); err != nil {
		t.Fatal(err)
	}
	task := domain.Task{InputSnapshot: fixture(t, "snapshot.json")}
	if _, err := NewExecution(task, domain.Attempt{}); err != domain.ErrProtocolVersion {
		t.Fatalf("v2 reached legacy executor: %v", err)
	}
	if _, err := ParseResult(fixture(t, "result-success.json"), Execution{}, nil); err != domain.ErrProtocolVersion {
		t.Fatal("v2 reached legacy result")
	}
	if v, err := domain.Version([]byte(`{}`), "protocol_version"); err != nil || v != 1 {
		t.Fatal("legacy default changed")
	}
}

func TestLegacyMissingVersionResult(t *testing.T) {
	e := execution(t, "success")
	r := Failure(e, "protocol_error")
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	json.Unmarshal(raw, &obj)
	delete(obj, "protocol_version")
	raw, _ = json.Marshal(obj)
	if _, err := ParseResult(raw, e, nil); err != nil {
		t.Fatalf("legacy missing version rejected: %v", err)
	}
}

func TestV2RegisteredAgentAndScoreTypes(t *testing.T) {
	raw := fixture(t, "profile.json")
	var c domain.ProfileConfigV2
	if err := domain.DecodeStrict(raw, &c); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"codex", "patchloop"} {
		c.AgentKind = kind
		c.Provider = "fixture"
		c.Model = "fixture-model"
		c.CredentialRef = "FIXTURE_API_KEY"
		c.ModelParameters.ReasoningEffort = "high"
		if err := c.Validate("real"); err != nil {
			t.Fatal(err)
		}
	}
	c.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.1.0"}
	c.Capabilities = domain.Capabilities{NativeTrace: true, StructuredOutput: true}
	for _, adapter := range []string{"acp-patchloop-eval-1", "acp-patchloop-eval-a8ccc0667471-1"} {
		c.Versions.Adapter = adapter
		if !domain.RegisteredAgent(c) {
			t.Fatalf("missing PatchLoop evaluation adapter %s", adapter)
		}
	}
	c.AgentKind = "patchloop"
	c.Versions.Adapter = "acp-patchloop-eval-a8ccc0667471-2"
	c.PermissionMode = "sandboxed_benchmark_v1"
	if c.Validate("real") != nil || domain.EvaluationModeConfigured(c) {
		t.Fatal("a superseded benchmark mode must remain valid only for reading historical records")
	}
	c.AgentKind = "codex"
	c.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.169.0", Adapter: "acp-codex-swe-rebench-0.169.0-1"}
	if !domain.RegisteredAgent(c) {
		t.Fatal("missing Codex SWE-rebench adapter")
	}
	c.Versions.Adapter = "acp-codex-1"
	if domain.RegisteredAgent(c) {
		t.Fatal("new binary accepted with legacy Codex adapter")
	}
	run, err := ParseRunV2(fixture(t, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseResultV2(fixture(t, "result-success.json"), run)
	if err != nil {
		t.Fatal(err)
	}
	base := r.InitialEvaluation.Scores[0]
	base.MetricKey = "fixture.measurement"
	for _, v := range []struct{ kind, raw string }{{"boolean", "false"}, {"number", "0.125"}, {"number", "0"}, {"category", `"ok"`}, {"text", `"说明"`}, {"decimal", `"0.100"`}} {
		s := base
		s.ValueType = v.kind
		s.Value = json.RawMessage(v.raw)
		if err := s.Validate(); err != nil {
			t.Fatalf("%s: %v", v.kind, err)
		}
	}
	for _, status := range []string{"not_supported", "not_applicable", "missing", "error"} {
		s := base
		s.Status = status
		s.Value = json.RawMessage("null")
		s.ReasonCode = "fixture_reason"
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	base.ValueType = "number"
	base.Value = json.RawMessage("1e999")
	if base.Validate() == nil {
		t.Fatal("non-finite score accepted")
	}
}
