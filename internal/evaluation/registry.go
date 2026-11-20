// Package evaluation binds registered deterministic evaluators to frozen inputs.
package evaluation

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"github.com/google/uuid"
)

const RulesRevision = "acp-rules-4"

// Updated alongside the pinned Python implementation; checked again in-container.
const RulesSHA256 = "c60b0f87ccaeecba1e1bbd96215a1eb23e5cce8cea6aa45ee3485d967ad94479"

const MetricPagesSHA256 = "95dc9bb678d1674a001d1a06b707dd881868c73a117b3bca2d334f9e35efe318"

// PagedRules pins the external score transport as well as the underlying rule set.
func PagedRules(image string) domain.EvaluatorRevision {
	e := Rules(image)
	e.Revision = "acp-rules-5-" + domain.SHA256([]byte(image + MetricPagesSHA256 + RulesSHA256 + string(e.Requirements)))[:20]
	e.ID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("acp/"+e.Revision)).String()
	e.CodeSHA256 = MetricPagesSHA256
	e.Config, _ = json.Marshal(map[string]any{"mode": "trace_rule", "tool_schemas": map[string]any{}, "rules_sha256": RulesSHA256, "transport": runner.MetricPagesSchema})
	return e
}

// Newest first. Each implementation can run only in its registered executor image.
var RuleCodeHashes = []string{
	RulesSHA256,
	"b27dffcc02fba42191d50bcab0741113249641e2b1748373e89f3e08f7c6c430",
	"e28a435a18e6736898569416771240480c20826f1c958a523300dabcf3d396c7",
}

var RuleMetrics = []string{"tool.call_count", "tool.observed_call_count", "tool.blocked_count", "tool.execution_success", "tool.argument_schema_valid", "latency.queue_ms", "latency.setup_ms", "latency.agent_ms", "latency.verifier_ms", "latency.end_to_end_ms", "latency.model_request_ms", "latency.ttft_ms", "usage.input_tokens", "usage.output_tokens", "usage.cached_input_tokens", "cost.known_usd", "cost.known_units", "cost.unknown_units", "cost.coverage_state"}

// The pinned Codex adapter emits v1.7 and the PatchLoop projection emits v1.8.
var ruleATIFSchemas = []string{"ATIF-v1.7", "ATIF-v1.8"}

func Rules(image string) domain.EvaluatorRevision {
	requirements, _ := json.Marshal(map[string]any{"atif_versions": ruleATIFSchemas, "offline": true})
	// An input contract change needs a new revision even for the same Python code and image.
	revision := RulesRevision + "-" + domain.SHA256([]byte(image))[:12] + "-" + domain.SHA256(requirements)[:12]
	metrics, _ := json.Marshal(RuleMetrics)
	return domain.EvaluatorRevision{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte("acp/"+revision)).String(), Name: "acp-trace-rules", Revision: revision, CodeSHA256: RulesSHA256, Image: image, Config: json.RawMessage(`{"mode":"trace_rule","tool_schemas":{}}`), Requirements: requirements, Metrics: metrics, TimeoutMS: 60000}
}

// SupportsRuleATIF also honors the single-version contract on historical evaluators.
func SupportsRuleATIF(requirements json.RawMessage, schema string) bool {
	if !domain.OneOf(schema, ruleATIFSchemas...) {
		return false
	}
	var declared *struct {
		ATIF     *string  `json:"atif"`
		Versions []string `json:"atif_versions"`
	}
	if json.Unmarshal(requirements, &declared) != nil || declared == nil {
		return false
	}
	if declared.Versions != nil {
		return declared.ATIF == nil && domain.OneOf(schema, declared.Versions...)
	}
	if declared.ATIF != nil {
		return *declared.ATIF == schema
	}
	// Custom rule revisions registered without a version used the original v1.8 gate.
	return schema == "ATIF-v1.8"
}

type VerifierConfig struct {
	Mode                 string `json:"mode"`
	RewardMapping        string `json:"reward_mapping"`
	PassMapping          string `json:"pass_mapping"`
	SourceSHA256         string `json:"source_sha256"`
	TaskPath             string `json:"task_path"`
	BaselineSHA256       string `json:"baseline_sha256"`
	ReplayIdentitySHA256 string `json:"replay_identity_sha256"`
}

func (c VerifierConfig) binaryPassRegistered() bool {
	return c.RewardMapping == "binary_reward_v1" || c.RewardMapping == domain.HarborRewards && c.PassMapping == "binary_reward_v1"
}

// The experiment's immutable verifier revision determines applicability before
// any attempt has completed, and regardless of the selected grade's outcome.
func HarborPassNotApplicable(e domain.EvaluatorRevision) bool {
	var c VerifierConfig
	return json.Unmarshal(e.Config, &c) == nil && c.RewardMapping == domain.HarborRewards && !c.binaryPassRegistered()
}

func Verifier(e domain.EvaluatorRevision) (c VerifierConfig, err error) {
	native := e.NativeHarborVerifier()
	if json.Unmarshal(e.Config, &c) != nil || c.Mode != "verifier_replay" || !domain.OneOf(c.RewardMapping, "binary_reward_v1", domain.HarborRewards) || !domain.SHA256Pattern.MatchString(c.SourceSHA256) || !domain.SHA256Pattern.MatchString(c.BaselineSHA256) || !domain.SHA256Pattern.MatchString(c.ReplayIdentitySHA256) || !SafePath(c.TaskPath) || e.Network != native || e.UsesModel || e.TimeoutMS <= 0 || e.TimeoutMS > domain.MaxHardMS {
		err = errors.New("unregistered verifier replay")
	}
	return
}
func SafePath(p string) bool {
	return p != "" && path.Clean(p) == p && p != "." && !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\:\x00")
}

type VerifierRecord struct {
	Schema        string                      `json:"schema"`
	Revision      string                      `json:"verifier_revision"`
	Contract      string                      `json:"contract"`
	State         string                      `json:"state"`
	Passed        *bool                       `json:"passed" contract:"optional"`
	Rewards       *map[string]json.RawMessage `json:"rewards"`
	Measurements  map[string]int64            `json:"measurements"`
	ErrorCategory *string                     `json:"error_category"`
	NativeType    string                      `json:"native_type,omitempty" contract:"optional"`
	ErrorStage    string                      `json:"error_stage,omitempty" contract:"optional"`
	PrimaryError  string                      `json:"primary_error,omitempty" contract:"optional"`
}

func ImportVerifier(run runner.RunV2, e domain.EvaluatorRevision, record []byte, artifact domain.ArtifactV2) (runner.EvaluationV2, error) {
	v := runner.EvaluationV2{GradeRunID: run.InitialGradeID, State: domain.Succeeded, Scores: []domain.Score{}}
	var r VerifierRecord
	var config VerifierConfig
	_ = json.Unmarshal(e.Config, &config)
	contract, schema := "binary_reward_v1", "acp.verifier/1"
	if config.RewardMapping == domain.HarborRewards {
		contract, schema = domain.HarborRewards, "acp.verifier/2"
	}
	if err := domain.DecodeStrict(record, &r); err != nil || r.Revision != e.Name+"@"+e.Revision || r.Contract != contract {
		return v, errors.New("verifier report binding mismatch")
	}
	if r.Schema == "acp.verifier/3" && contract == domain.HarborRewards && r.State == "failed" && r.Rewards == nil && r.ErrorCategory != nil && *r.ErrorCategory == "resource_error" && domain.OneOf(r.ErrorStage, "preparing", "cleanup") {
		v.State = domain.Failed
		v.Error = &runner.ProtocolErrorV2{Category: "resource_error", Stage: r.ErrorStage, NativeType: r.NativeType, Message: "verifier did not start: " + r.PrimaryError}
		return v, nil
	}
	if r.Schema != schema || r.ErrorStage != "" || r.PrimaryError != "" {
		return v, errors.New("invalid verifier record version")
	}
	if r.State != "succeeded" || r.Rewards == nil {
		v.State = domain.Failed
		v.Error = &runner.ProtocolErrorV2{Category: "verifier_error", Stage: "verifying", NativeType: r.NativeType, Message: "registered verifier report failed"}
		return v, nil
	}
	rewards := *r.Rewards
	for _, raw := range rewards {
		if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
			return v, errors.New("invalid numeric Harbor reward")
		}
	}
	raw, hasReward := rewards["reward"]
	reward, err := json.Number(raw).Float64()
	binary := hasReward && len(rewards) == 1 && err == nil && (reward == 0 || reward == 1)
	if contract == "binary_reward_v1" && (!binary || r.Passed == nil || *r.Passed != (reward == 1)) {
		return v, errors.New("verifier verdict disagrees with rewards")
	}
	status, reason, value, pointer := "not_supported", "reward_mapping_unregistered", json.RawMessage("null"), "/rewards"
	if binary && config.binaryPassRegistered() {
		status, reason, value, pointer = "valid", "", json.RawMessage("false"), "/rewards/reward"
		if reward == 1 {
			value = json.RawMessage("true")
		}
	}
	score := domain.Score{ID: uuid.NewSHA1(uuid.MustParse(run.InitialGradeID), []byte("task.pass/"+run.AttemptID)).String(), GradeRunID: run.InitialGradeID, MetricKey: "task.pass", MetricVersion: "1", TargetKind: "attempt", TargetKey: run.AttemptID, Status: status, ReasonCode: reason, ValueType: "boolean", Value: value, Unit: "boolean", Source: "verifier", ProducerRevision: e.Name + "@" + e.Revision, Evidence: []domain.EvidenceRef{{Kind: "artifact", ID: artifact.ID, SHA256: artifact.SHA256, Pointer: pointer}}, CreatedAt: time.Now().UTC()}
	v.Scores = append(v.Scores, score)
	return v, nil
}

// CheckReplay verifies every content entry, including required paths, before a
// work item is accepted. Harbor repeats schema/coverage validation at execution.
func CheckReplay(f *os.File, size int64, identity string) error {
	z, err := zip.NewReader(f, size)
	if err != nil {
		return err
	}
	if len(z.File) > 20001 {
		return errors.New("replay quota")
	}
	entries := map[string]*zip.File{}
	var total uint64
	for _, entry := range z.File {
		if !SafePath(entry.Name) || !entry.Mode().IsRegular() || entries[entry.Name] != nil {
			return errors.New("unsafe replay entry")
		}
		total += entry.UncompressedSize64
		if total > uint64(domain.MaxArtifactBytes)+2*1024*1024 {
			return errors.New("replay quota")
		}
		entries[entry.Name] = entry
	}
	read := func(name string, limit int64) ([]byte, error) {
		e := entries[name]
		if e == nil || e.UncompressedSize64 > uint64(limit) {
			return nil, errors.New("replay content missing/oversized")
		}
		r, err := e.Open()
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(io.LimitReader(r, limit+1))
	}
	raw, err := read("acp-replay.json", 2*1024*1024)
	if err != nil {
		return err
	}
	var m struct {
		Schema      string          `json:"schema"`
		Identity    string          `json:"identity_sha256"`
		Directories json.RawMessage `json:"directories,omitempty" contract:"optional"`
		Files       []struct {
			Path   string `json:"path"`
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if domain.DecodeStrict(raw, &m) != nil || !domain.OneOf(m.Schema, "acp.replay/1", "acp.replay/2") || m.Identity != identity || len(m.Files) != len(entries)-1 {
		return errors.New("replay baseline/schema mismatch")
	}
	legacy := m.Schema == "acp.replay/1"
	directories := map[string]bool{}
	if legacy {
		if len(m.Directories) != 0 {
			return errors.New("invalid legacy replay header")
		}
	} else {
		var names []string
		if json.Unmarshal(m.Directories, &names) != nil || names == nil || len(names)+len(m.Files) > 20000 {
			return errors.New("invalid replay directories")
		}
		for _, name := range names {
			if !SafePath(name) || !strings.HasPrefix(name, "artifacts/") || directories[name] || entries[name] != nil {
				return errors.New("duplicate/unsafe replay directory")
			}
			directories[name] = true
		}
	}
	addParents := func(name string) {
		for parent := path.Dir(name); parent != "." && parent != "artifacts"; parent = path.Dir(parent) {
			directories[parent] = true
		}
	}
	seen := map[string]bool{}
	for _, item := range m.Files {
		e := entries[item.Path]
		if e == nil || seen[item.Path] || item.Size < 0 || uint64(item.Size) != e.UncompressedSize64 || item.Path != "result.json" && !strings.HasPrefix(item.Path, "artifacts/") {
			return errors.New("replay file mismatch")
		}
		seen[item.Path] = true
		if legacy {
			addParents(item.Path)
		}
		data, err := e.Open()
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, io.LimitReader(data, item.Size+1))
		data.Close()
		if err != nil || hex.EncodeToString(hash.Sum(nil)) != item.SHA256 {
			return errors.New("replay content hash mismatch")
		}
	}
	raw, err = read("result.json", domain.MaxProtocolBytes)
	if err != nil {
		return err
	}
	var result struct {
		ID        string                     `json:"id"`
		TaskName  string                     `json:"task_name"`
		TrialName string                     `json:"trial_name"`
		TrialURI  string                     `json:"trial_uri"`
		Checksum  string                     `json:"task_checksum"`
		TaskID    map[string]json.RawMessage `json:"task_id"`
		Config    map[string]json.RawMessage `json:"config"`
		Agent     struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"agent_info"`
	}
	if json.Unmarshal(raw, &result) != nil || !domain.ValidID(result.ID) || result.TaskName == "" || result.TrialName == "" || result.TrialURI == "" || !domain.SHA256Pattern.MatchString(result.Checksum) || len(result.TaskID) == 0 || result.Config["task"] == nil || result.Agent.Name == "" || result.Agent.Version == "" {
		return errors.New("source result schema unavailable")
	}
	raw, err = read("artifacts/manifest.json", 2*1024*1024)
	if err != nil {
		return err
	}
	var manifest []struct {
		Source      string `json:"source"`
		Destination string `json:"destination"`
		Status      string `json:"status"`
		Type        string `json:"type"`
	}
	if json.Unmarshal(raw, &manifest) != nil || len(manifest) == 0 {
		return errors.New("artifact manifest missing")
	}
	for _, item := range manifest {
		if !SafePath(item.Destination) || !strings.HasPrefix(item.Destination, "artifacts/") || !domain.OneOf(item.Status, "ok", "empty") || !domain.OneOf(item.Type, "file", "directory") {
			return errors.New("artifact restoration unavailable")
		}
		if item.Status == "empty" {
			if item.Type != "directory" {
				return errors.New("invalid empty artifact")
			}
		}
		present := seen[item.Destination]
		if item.Type == "directory" {
			if legacy {
				if item.Status != "empty" {
					return errors.New("legacy replay lacks directory inventory")
				}
				directories[item.Destination] = true
				addParents(item.Destination)
			}
			present = directories[item.Destination]
		}
		if !present {
			return errors.New("artifact content missing")
		}
		if item.Status == "empty" {
			for name := range entries {
				if strings.HasPrefix(name, item.Destination+"/") {
					return errors.New("empty artifact contains content")
				}
			}
			for name := range directories {
				if strings.HasPrefix(name, item.Destination+"/") {
					return errors.New("empty artifact contains content")
				}
			}
		}
	}
	if len(seen)+len(directories) > 20000 {
		return errors.New("replay quota")
	}
	for name := range directories {
		if entries[name] != nil {
			return errors.New("conflicting replay directory")
		}
		parent := path.Dir(name)
		if parent != "artifacts" && !directories[parent] {
			return errors.New("replay parent directory missing")
		}
	}
	for name := range seen {
		parent := path.Dir(name)
		if name != "result.json" && parent != "artifacts" && !directories[parent] {
			return errors.New("replay parent directory missing")
		}
	}
	return nil
}
