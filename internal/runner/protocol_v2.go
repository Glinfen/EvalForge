package runner

import (
	"agentcontrolplane/internal/domain"
	"encoding/json"
	"fmt"
	"time"
)

// RunV2 is a frozen input. Grade owners reuse the source attempt, never create
// an extra attempt or invoke an agent. LaunchV2 is a separate durable intent.
type RunV2 struct {
	ProtocolVersion     string               `json:"protocol_version"`
	Owner               domain.Owner         `json:"owner"`
	AttemptID           string               `json:"attempt_id"`
	SampleID            string               `json:"sample_id"`
	InputSHA256         string               `json:"input_sha256"`
	ExecutorImage       string               `json:"executor_image"`
	RequiredVersions    domain.Versions      `json:"required_versions"`
	Snapshot            domain.SnapshotV2    `json:"snapshot"`
	InitialGradeID      string               `json:"initial_grade_id"`
	EvaluatorRevisionID string               `json:"evaluator_revision_id"`
	Evidence            []domain.EvidenceRef `json:"evidence"`
	Grading             *GradeInputV2        `json:"grading,omitempty" contract:"optional"`
}

// GradeInputV2 is selected before queue insertion, never from mutable live files.
type GradeInputV2 struct {
	NodeMap   *GradeNodeMap            `json:"node_map,omitempty" contract:"optional"`
	Mode      string                   `json:"mode"`
	Evaluator domain.EvaluatorRevision `json:"evaluator"`
	ParentID  string                   `json:"parent_grade_run_id"`
	Reason    string                   `json:"reason"`
	Trace     *domain.TraceRevision    `json:"trace"`
	Nodes     []domain.TraceNode       `json:"nodes"`
	Artifacts []domain.ArtifactV2      `json:"artifacts"`
	Facts     json.RawMessage          `json:"facts"`
}

const MetricPagesSchema = "acp.metric-pages/1"

type GradeNodeMap struct {
	Schema string `json:"schema"`
	Count  int64  `json:"count"`
	SHA256 string `json:"sha256"`
}

func (r RunV2) HardMS() int64 {
	if r.Grading != nil {
		return r.Grading.Evaluator.TimeoutMS
	}
	return r.Snapshot.Config.Budget.HardMS
}

func (r RunV2) Validate() error {
	if r.ProtocolVersion != domain.ProtocolV2 || !r.Owner.Valid() || !domain.ValidID(r.AttemptID) || !domain.ValidID(r.SampleID) || !domain.ValidID(r.InitialGradeID) || !domain.ValidID(r.EvaluatorRevisionID) {
		return fmt.Errorf("invalid run identity")
	}
	if r.Owner.Kind == "attempt" && r.Owner.ID != r.AttemptID || r.Owner.Kind == "grade" && (r.Owner.ID != r.InitialGradeID || len(r.Evidence) == 0) {
		return fmt.Errorf("owner binding mismatch")
	}
	if err := r.Snapshot.Validate(); err != nil {
		return err
	}
	if g := r.Grading; g != nil {
		nativeReplay := g.Mode == "verifier_replay" && g.Evaluator.NativeHarborVerifier()
		maxTimeout := int64(300000)
		if nativeReplay {
			maxTimeout = domain.MaxHardMS
		}
		if g.Evaluator.TimeoutMS <= 0 || g.Evaluator.TimeoutMS > maxTimeout {
			return fmt.Errorf("invalid grade timeout")
		}
		if r.Owner.Kind != "grade" || !domain.OneOf(g.Mode, "trace_rule", "verifier_replay") || g.Evaluator.ID != r.EvaluatorRevisionID || g.Evaluator.Network != nativeReplay || nativeReplay && !r.Snapshot.Config.Network || g.Evaluator.UsesModel || !domain.ValidID(g.ParentID) || g.Reason == "" {
			return fmt.Errorf("invalid frozen grade input")
		}
		if len(g.Artifacts) != len(r.Evidence) || len(g.Artifacts) == 0 {
			return fmt.Errorf("grade artifact set mismatch")
		}
		for i, a := range g.Artifacts {
			if !a.Valid() || a.State != "published" || a.Owner != (domain.Owner{Kind: "attempt", ID: r.AttemptID}) || r.Evidence[i].ID != a.ID || r.Evidence[i].SHA256 != a.SHA256 {
				return fmt.Errorf("invalid grade artifact")
			}
		}
		if g.Mode == "trace_rule" && (g.Trace == nil || g.Trace.AttemptID != r.AttemptID) {
			return fmt.Errorf("grade trace required")
		}
		if m := g.NodeMap; m != nil && (m.Schema != MetricPagesSchema || m.Count < 0 || !domain.SHA256Pattern.MatchString(m.SHA256) || len(g.Nodes) != 0 || g.Mode != "trace_rule" || g.Evaluator.Image != r.ExecutorImage) {
			return fmt.Errorf("invalid paged rule binding")
		}
	}
	paged := r.Grading != nil && r.Grading.NodeMap != nil
	if !paged && r.ExecutorImage != r.Snapshot.Config.ExecutorImage || r.RequiredVersions != r.Snapshot.Config.Versions {
		return fmt.Errorf("executor version mismatch")
	}
	raw, err := domain.CanonicalJSON(r)
	hash, hashErr := RunHashV2(raw)
	if err != nil || hashErr != nil || hash != r.InputSHA256 {
		return fmt.Errorf("input fingerprint mismatch")
	}
	evidenceHashes := map[string]string{}
	for _, e := range r.Evidence {
		if e.Kind != "artifact" || !domain.ValidID(e.ID) || !domain.SHA256Pattern.MatchString(e.SHA256) {
			return fmt.Errorf("grade requires published artifact references")
		}
		if hash, exists := evidenceHashes[e.ID]; exists && hash != e.SHA256 {
			return fmt.Errorf("conflicting input artifact hashes")
		}
		evidenceHashes[e.ID] = e.SHA256
	}
	return nil
}

type LaunchV2 struct {
	ProtocolVersion string       `json:"protocol_version"`
	Owner           domain.Owner `json:"owner"`
	InputSHA256     string       `json:"input_sha256"`
	StartedAt       time.Time    `json:"started_at"`
	Deadline        time.Time    `json:"deadline"`
}

func (l LaunchV2) Validate(r RunV2) error {
	duration := l.Deadline.Sub(l.StartedAt)
	if l.ProtocolVersion != domain.ProtocolV2 || l.Owner != r.Owner || l.InputSHA256 != r.InputSHA256 || l.StartedAt.IsZero() || duration.Milliseconds() != r.HardMS() || duration%time.Millisecond != 0 || !l.Deadline.After(l.StartedAt) {
		return fmt.Errorf("invalid fixed launch deadline")
	}
	return nil
}

type ProtocolErrorV2 struct {
	Category   string `json:"category"`
	Stage      string `json:"stage"`
	NativeType string `json:"native_type"`
	Message    string `json:"message"`
}

func (e *ProtocolErrorV2) valid() bool {
	return e == nil || domain.OneOf(e.Category, "agent_error", "verifier_error", "timeout", "user_cancelled", "execution_lost", "protocol_error", "collection_error", "resource_error") && domain.OneOf(e.Stage, "preparing", "agent", "verifying", "collecting", "cleanup") && len(e.Message) <= domain.MaxTraceInlineBytes
}

type AgentExecutionV2 struct {
	State      domain.State     `json:"state"`
	ExitCode   *int             `json:"exit_code"`
	DurationMS int64            `json:"duration_ms"`
	Error      *ProtocolErrorV2 `json:"error"`
}
type EvaluationV2 struct {
	GradeRunID string           `json:"grade_run_id"`
	State      domain.State     `json:"state"`
	Error      *ProtocolErrorV2 `json:"error"`
	Scores     []domain.Score   `json:"scores"`
}
type CollectionV2 struct {
	State             string           `json:"state"`
	TraceCompleteness string           `json:"trace_completeness"`
	ResourcesStopped  bool             `json:"resources_stopped"`
	TotalBytes        int64            `json:"total_bytes"`
	Error             *ProtocolErrorV2 `json:"error"`
	Sources           []TraceSourceV2  `json:"sources"`
}
type TraceSourceV2 struct {
	SourceID   string `json:"source_id"`
	FinalSeq   int64  `json:"final_seq"`
	ByteLength int64  `json:"byte_length"`
	SHA256     string `json:"sha256"`
}
type ResultV2 struct {
	ProtocolVersion   string              `json:"protocol_version"`
	Owner             domain.Owner        `json:"owner"`
	AttemptID         string              `json:"attempt_id"`
	SampleID          string              `json:"sample_id"`
	InputSHA256       string              `json:"input_sha256"`
	ActualVersions    domain.Versions     `json:"actual_versions"`
	AgentExecution    *AgentExecutionV2   `json:"agent_execution"`
	InitialEvaluation EvaluationV2        `json:"initial_evaluation"`
	Collection        CollectionV2        `json:"collection"`
	ArtifactManifest  []domain.ArtifactV2 `json:"artifact_manifest"`
	ResultSHA256      string              `json:"result_sha256"`
}

// Hash the received JSON document (not a reserialized struct with defaults).
// This preserves number lexemes and the existing CanonicalJSON v1 convention.
func ResultHashV2(raw []byte) (string, error) {
	return hashWithout(raw, "result_sha256")
}
func RunHashV2(raw []byte) (string, error) { return hashWithout(raw, "input_sha256") }
func hashWithout(raw []byte, field string) (string, error) {
	var obj map[string]json.RawMessage
	if err := domain.DecodeStrict(raw, &obj); err != nil {
		return "", err
	}
	delete(obj, field)
	canonical, err := domain.CanonicalJSON(obj)
	if err != nil {
		return "", err
	}
	return domain.SHA256(canonical), nil
}
func (r ResultV2) Validate(run RunV2) error {
	if err := run.Validate(); err != nil {
		return err
	}
	if r.ProtocolVersion != domain.ProtocolV2 || r.Owner != run.Owner || r.AttemptID != run.AttemptID || r.SampleID != run.SampleID || r.InputSHA256 != run.InputSHA256 || r.ActualVersions != run.RequiredVersions {
		return fmt.Errorf("result identity/version mismatch")
	}
	if run.Owner.Kind == "grade" {
		if r.AgentExecution != nil {
			return fmt.Errorf("grade owner cannot execute agent")
		}
	} else {
		a := r.AgentExecution
		if a == nil || !a.State.Terminal() || a.DurationMS < 0 || !a.Error.valid() {
			return fmt.Errorf("invalid agent execution")
		}
		if a.State == domain.Succeeded && (a.ExitCode == nil || *a.ExitCode != 0 || a.Error != nil) || a.State != domain.Succeeded && a.Error == nil {
			return fmt.Errorf("invalid agent outcome")
		}
	}
	g := r.InitialEvaluation
	if g.GradeRunID != run.InitialGradeID || !domain.OneOf(string(g.State), "succeeded", "failed", "cancelled") || !g.Error.valid() {
		return fmt.Errorf("invalid evaluation")
	}
	if g.State == domain.Succeeded && g.Error != nil || g.State != domain.Succeeded && (g.Error == nil || len(g.Scores) != 0) {
		return fmt.Errorf("failed grade cannot publish scores")
	}
	seen := map[string]bool{}
	for _, s := range g.Scores {
		if err := s.Validate(); err != nil {
			return err
		}
		key := s.MetricKey + "\x00" + s.TargetKey
		if s.GradeRunID != g.GradeRunID || seen[key] || s.TargetKind == "attempt" && s.TargetKey != run.AttemptID {
			return fmt.Errorf("score binding/duplicate")
		}
		seen[key] = true
	}
	c := r.Collection
	if !domain.OneOf(c.State, "complete", "partial", "error") || !domain.OneOf(c.TraceCompleteness, "complete", "gapped", "unavailable") || !c.ResourcesStopped || c.TotalBytes < 0 || c.TotalBytes > domain.MaxRunBytes || !c.Error.valid() || c.State == "error" && c.Error == nil || c.State == "complete" && c.Error != nil {
		return fmt.Errorf("invalid collection or resources still active")
	}
	sources := map[string]bool{}
	var sourceBytes int64
	for _, s := range c.Sources {
		if s.SourceID == "" || sources[s.SourceID] || s.FinalSeq < 0 || s.ByteLength < 0 || s.ByteLength > domain.MaxRawTraceBytes || !domain.SHA256Pattern.MatchString(s.SHA256) {
			return fmt.Errorf("invalid closed trace source")
		}
		sources[s.SourceID] = true
		sourceBytes += s.ByteLength
	}
	if sourceBytes > domain.MaxRawTraceBytes {
		return fmt.Errorf("raw trace byte limit")
	}
	total := int64(0)
	rawTraceTotal := int64(0)
	seen = map[string]bool{}
	paths := map[string]bool{}
	sourceOwner := domain.Owner{Kind: "attempt", ID: run.AttemptID}
	inputArtifacts := map[string]string{}
	for _, e := range run.Evidence {
		inputArtifacts[e.ID] = e.SHA256
	}
	for _, a := range r.ArtifactManifest {
		allowed := a.Owner == run.Owner || a.Owner == (domain.Owner{Kind: "attempt", ID: run.AttemptID}) || run.Owner.Kind == "attempt" && a.Owner == (domain.Owner{Kind: "grade", ID: run.InitialGradeID})
		if !a.Valid() || !allowed || seen[a.ID] || paths[a.Path] || a.Role == "raw_trace" && a.Size > domain.MaxRawTraceBytes {
			return fmt.Errorf("invalid artifact manifest")
		}
		if run.Owner.Kind == "grade" {
			hash, frozen := inputArtifacts[a.ID]
			// Returned source artifacts must match the frozen input. New
			// verifier outputs use the grade owner and a distinct artifact ID.
			if (a.Owner == sourceOwner || frozen) && (!frozen || a.Owner != sourceOwner || a.SHA256 != hash || a.State != "published") {
				return fmt.Errorf("source artifact differs from frozen grade input")
			}
		}
		seen[a.ID] = true
		paths[a.Path] = true
		total += a.Size
		if a.Role == "raw_trace" {
			rawTraceTotal += a.Size
		}
	}
	if total != c.TotalBytes || rawTraceTotal > domain.MaxRawTraceBytes {
		return fmt.Errorf("collection byte count mismatch")
	}
	for _, s := range g.Scores {
		for _, e := range s.Evidence {
			if e.Kind == "artifact" {
				found := false
				for _, a := range r.ArtifactManifest {
					if a.ID == e.ID && a.SHA256 == e.SHA256 && a.State == "published" {
						found = true
					}
				}
				if !found {
					return fmt.Errorf("score references unpublished artifact")
				}
			}
		}
	}
	return nil
}
func ParseRunV2(raw []byte) (RunV2, error) {
	var r RunV2
	if err := domain.DecodeStrict(raw, &r); err != nil {
		return r, err
	}
	hash, err := RunHashV2(raw)
	if err != nil || hash != r.InputSHA256 {
		return r, fmt.Errorf("input fingerprint mismatch")
	}
	return r, r.Validate()
}
func ParseLaunchV2(raw []byte, run RunV2) (LaunchV2, error) {
	var l LaunchV2
	err := domain.DecodeStrict(raw, &l)
	if err == nil {
		err = l.Validate(run)
	}
	return l, err
}
func ParseResultV2(raw []byte, run RunV2) (ResultV2, error) {
	var r ResultV2
	if err := domain.DecodeStrict(raw, &r); err != nil {
		return r, err
	}
	hash, err := ResultHashV2(raw)
	if err != nil || hash != r.ResultSHA256 {
		return r, fmt.Errorf("result fingerprint mismatch")
	}
	return r, r.Validate(run)
}

// ParseResult selects a concrete result validator, preserving legacy behavior.
func ParseResult(raw []byte, execution Execution, run *RunV2) (any, error) {
	v, err := domain.Version(raw, "protocol_version")
	if err != nil {
		return nil, err
	}
	if v == 2 {
		if run == nil {
			return nil, domain.ErrProtocolVersion
		}
		return ParseResultV2(raw, *run)
	}
	if run != nil || execution.Task.ProtocolMajor == 2 || execution.Attempt.ProtocolMajor == 2 {
		return nil, domain.ErrProtocolVersion
	}
	var r Result
	if err = json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.ProtocolVersion == "" {
		r.ProtocolVersion = "1.0"
	}
	return r, r.Validate(execution)
}
