package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

type GradeInput struct {
	Mode            string `json:"mode" enum:"trace_rule,verifier_replay"`
	EvaluatorID     string `json:"evaluator_revision_id" format:"uuid"`
	TraceRevisionID string `json:"trace_revision_id,omitempty"`
	ParentID        string `json:"parent_grade_run_id" format:"uuid"`
	Reason          string `json:"reason" minLength:"1" maxLength:"500"`
	Retry           bool   `json:"retry"`
}
type GradeCreated struct {
	ID          string       `json:"grade_run_id"`
	AttemptID   string       `json:"attempt_id"`
	State       domain.State `json:"state"`
	InputSHA256 string       `json:"input_sha256"`
}
type GradeCreatedResponse = AcceptedResponse[GradeCreated]
type GradeView struct {
	ID               string         `json:"id"`
	AttemptID        string         `json:"attempt_id"`
	EvaluatorID      string         `json:"evaluator_revision_id"`
	InputSHA256      string         `json:"input_sha256"`
	Trigger          string         `json:"trigger"`
	ParentID         *string        `json:"parent_grade_run_id"`
	RetryOf          *string        `json:"retry_of"`
	State            domain.State   `json:"state"`
	ErrorCategory    *string        `json:"error_category"`
	ResourcesStopped bool           `json:"resources_stopped"`
	Scores           []domain.Score `json:"scores"`
	HasMoreScores    bool           `json:"has_more_scores"`
	NextScoreCursor  string         `json:"next_score_cursor,omitempty"`
}

func evidenceInsufficient() error {
	return problem(422, "evidence_insufficient", "fixed evidence, schema, baseline or content hash is unavailable")
}

func (s *Service) CreateGrade(ctx context.Context, id, key string, in GradeInput) (GradeCreatedResponse, error) {
	var err error
	id, err = normalizeID(id)
	if err != nil {
		return GradeCreatedResponse{}, err
	}
	if !domain.OneOf(in.Mode, "trace_rule", "verifier_replay") || !domain.ValidID(in.EvaluatorID) || !domain.ValidID(in.ParentID) || len(strings.TrimSpace(in.Reason)) == 0 || len(in.Reason) > 500 || strings.ContainsRune(in.Reason, 0) || in.TraceRevisionID != "" && !domain.ValidID(in.TraceRevisionID) || !idempotencyKey.MatchString(key) {
		return GradeCreatedResponse{}, problem(422, "invalid_input", "invalid grading selection or Idempotency-Key")
	}
	if in.Mode == "trace_rule" && !domain.ValidID(in.TraceRevisionID) {
		return GradeCreatedResponse{}, problem(422, "invalid_input", "trace_rule requires a trace_revision_id")
	}
	operation := "POST /api/v2/attempts/" + id + "/grade-runs@" + s.deployment()
	request, _ := domain.CanonicalJSON(in)
	st := store.New(s.Pool)
	if record, err := st.Idempotency(ctx, operation, key); err == nil {
		return replay[GradeCreated](record, domain.SHA256(request))
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return GradeCreatedResponse{}, translate(err)
	}
	if s.V2SubmissionsDisabled {
		return GradeCreatedResponse{}, problem(503, "submissions_disabled", "v2 submissions are disabled; history remains readable")
	}
	a, err := st.Attempt(ctx, id)
	if err != nil {
		return GradeCreatedResponse{}, translate(err)
	}
	if a.ProtocolMajor != 2 {
		return GradeCreatedResponse{}, evidenceInsufficient()
	}
	if !a.State.Terminal() {
		return GradeCreatedResponse{}, problem(409, "execution_active", "source execution is not sealed")
	}
	if a.DeploymentID != s.deployment() {
		return GradeCreatedResponse{}, problem(409, "deployment_mismatch", "source belongs to another deployment")
	}
	parent, err := st.Grade(ctx, in.ParentID)
	if err != nil {
		return GradeCreatedResponse{}, translate(err)
	}
	if parent.AttemptID != id || !parent.State.Terminal() || in.Retry && parent.State != domain.Failed {
		return GradeCreatedResponse{}, problem(409, "grade_active", "parent must be a terminal grade for this attempt; retry requires failure")
	}
	e, _, err := st.ExecutionV2(ctx, a)
	if err != nil {
		return GradeCreatedResponse{}, translate(err)
	}
	// A sealed attempt may only have the previous built-in revision registered.
	// insertGrade registers the new one atomically with the first grade that uses it.
	evaluator := evaluation.Rules(e.Run.ExecutorImage)
	if s.HarborImage != "" && in.EvaluatorID == evaluation.PagedRules(s.HarborImage).ID {
		evaluator = evaluation.PagedRules(s.HarborImage)
	}
	if in.EvaluatorID != evaluator.ID {
		evaluator, err = st.Evaluator(ctx, in.EvaluatorID)
		if err != nil {
			return GradeCreatedResponse{}, translate(err)
		}
	}
	run, err := s.buildGrade(ctx, e, in, evaluator)
	if err != nil {
		return GradeCreatedResponse{}, err
	}
	return idempotent(s, ctx, operation, key, in, func(tx pgx.Tx) (GradeCreated, error) {
		trigger := "regrade"
		if in.Retry {
			trigger = "retry"
		}
		return s.insertGrade(ctx, tx, run, trigger, in.Retry)
	})
}

func (s *Service) insertGrade(ctx context.Context, tx pgx.Tx, run runner.RunV2, trigger string, retry bool) (GradeCreated, error) {
	st := store.New(tx)
	if err := st.RegisterEvaluator(ctx, run.Grading.Evaluator); err != nil {
		return GradeCreated{}, err
	}
	job, err := s.Queue.InsertTx(ctx, tx, queue.GradeArgs{GradeID: run.Owner.ID}, &river.InsertOpts{Queue: queue.Name(s.deployment())})
	if err != nil {
		return GradeCreated{}, err
	}
	g := domain.GradeRun{ID: run.Owner.ID, AttemptID: run.AttemptID, EvaluatorRevisionID: run.EvaluatorRevisionID, Trigger: trigger, ParentID: &run.Grading.ParentID}
	if retry {
		g.RetryOf = g.ParentID
	}
	if err = st.InsertGrade(ctx, g, run, s.deployment(), job.Job.ID); err != nil {
		return GradeCreated{}, err
	}
	raw, _ := domain.CanonicalJSON(run)
	return GradeCreated{ID: g.ID, AttemptID: g.AttemptID, State: domain.Queued, InputSHA256: domain.SHA256(raw)}, nil
}

// Hashing, archive traversal and task-tree checks deliberately precede the
// short business/queue transaction. All selected database evidence is immutable.
func (s *Service) buildGrade(ctx context.Context, e runner.ExecutionV2, in GradeInput, ev domain.EvaluatorRevision) (runner.RunV2, error) {
	var out runner.RunV2
	nativeReplay := in.Mode == "verifier_replay" && ev.NativeHarborVerifier()
	if ev.UsesModel || ev.Network != nativeReplay || nativeReplay && !e.Run.Snapshot.Config.Network {
		return out, problem(422, "evaluator_unavailable", "evaluator network or model requirements are incompatible with this run")
	}
	st := store.New(s.Pool)
	g := &runner.GradeInputV2{Mode: in.Mode, Evaluator: ev, ParentID: in.ParentID, Reason: in.Reason, Nodes: []domain.TraceNode{}, Artifacts: []domain.ArtifactV2{}, Facts: json.RawMessage(`{}`)}
	ids := []string{}
	if in.Mode == "trace_rule" {
		expected := evaluation.Rules(e.Run.ExecutorImage)
		paged := s.HarborImage != "" && ev.ID == evaluation.PagedRules(s.HarborImage).ID && ev.CodeSHA256 == evaluation.MetricPagesSHA256 && ev.Image == s.HarborImage
		var config struct {
			Mode        string                     `json:"mode"`
			ToolSchemas map[string]json.RawMessage `json:"tool_schemas"`
		}
		if json.Unmarshal(ev.Config, &config) != nil || config.Mode != "trace_rule" || ev.Name != expected.Name || !paged && (!domain.OneOf(ev.CodeSHA256, evaluation.RuleCodeHashes...) || ev.Image != e.Run.ExecutorImage) || ev.TimeoutMS <= 0 || ev.TimeoutMS > 300000 {
			return out, problem(422, "evaluator_unavailable", "rule revision is not installed in this executor")
		}
		var revision domain.TraceRevision
		err := s.Pool.QueryRow(ctx, `SELECT id,attempt_id,native_manifest_sha256,converter_revision,atif_schema,artifact_id,artifact_sha256,coverage FROM trace_revisions WHERE id=$1 AND attempt_id=$2`, in.TraceRevisionID, e.Attempt.ID).Scan(&revision.ID, &revision.AttemptID, &revision.NativeManifestSHA256, &revision.ConverterRevision, &revision.ATIFSchema, &revision.ArtifactID, &revision.ArtifactSHA256, &revision.Coverage)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return out, evidenceInsufficient()
			}
			return out, translate(err)
		}
		if revision.ATIFSchema != "unavailable" && !evaluation.SupportsRuleATIF(ev.Requirements, revision.ATIFSchema) {
			return out, evidenceInsufficient()
		}
		g.Trace = &revision
		ids = append(ids, revision.ArtifactID)
		if paged {
			g.NodeMap, err = nodeMap(ctx, st, revision.ID, io.Discard)
		} else {
			g.Nodes, err = st.TraceNodes(ctx, revision.ID, -1, 501, "", 0, false)
			if len(g.Nodes) > 500 {
				return out, problem(422, "grade_limit", "this historical evaluator requires inline nodes; select the paged rule evaluator")
			}
		}
		if err != nil {
			return out, translate(err)
		}
	} else {
		cfg, err := evaluation.Verifier(ev)
		if err != nil || ev.Image != e.Run.Snapshot.Case.EnvironmentImage {
			return out, evidenceInsufficient()
		}
		if err = verifyTaskTree(s.DataRoot, cfg); err != nil {
			return out, evidenceInsufficient()
		}
		rows, err := s.Pool.Query(ctx, `SELECT id::text FROM artifacts WHERE owner_kind='attempt' AND owner_id=$1 AND role='replay_bundle' AND state='published' ORDER BY id`, e.Attempt.ID)
		if err != nil {
			return out, translate(err)
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return out, translate(err)
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, translate(err)
		}
		if len(ids) != 1 {
			return out, evidenceInsufficient()
		}
	}
	// Server-clock durations and executor measurements are kept in separate,
	// explicit intervals. Missing endpoints remain absent, never zero-filled.
	facts := map[string]any{}
	var queueMS, endMS *int64
	err := s.Pool.QueryRow(ctx, `SELECT (extract(epoch FROM (s.launch_requested_at-a.created_at))*1000)::bigint,(extract(epoch FROM (s.resources_stopped_at-a.created_at))*1000)::bigint FROM execution_sessions s JOIN attempts a ON a.id=s.attempt_id WHERE s.owner_kind='attempt' AND s.owner_id=$1 AND s.resources_stopped_at IS NOT NULL`, e.Attempt.ID).Scan(&queueMS, &endMS)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, evidenceInsufficient()
		}
		return out, translate(err)
	}
	if queueMS != nil {
		facts["latency.queue_ms"] = *queueMS
	}
	if endMS != nil {
		facts["latency.end_to_end_ms"] = *endMS
	}
	var recordID string
	err = s.Pool.QueryRow(ctx, `SELECT id::text FROM artifacts WHERE owner_kind='attempt' AND owner_id=$1 AND role='verifier_record' AND state='published' ORDER BY id LIMIT 1`, e.Attempt.ID).Scan(&recordID)
	if err == nil && in.Mode == "trace_rule" {
		ids = append(ids, recordID)
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, translate(err)
	}
	sort.Strings(ids)
	for _, id := range ids {
		a, deployment, err := st.ArtifactV2(ctx, id)
		if err != nil {
			return out, evidenceInsufficient()
		}
		if a.Owner != (domain.Owner{Kind: "attempt", ID: e.Attempt.ID}) || deployment != s.deployment() {
			return out, evidenceInsufficient()
		}
		root, err := traceingest.OwnerRoot(s.DataRoot, deployment, a.Owner)
		if err != nil {
			return out, evidenceInsufficient()
		}
		f, err := artifacts.OpenPublishedFile(root, a)
		if err != nil {
			return out, evidenceInsufficient()
		}
		if a.Role == "replay_bundle" {
			cfg, _ := evaluation.Verifier(ev)
			err = evaluation.CheckReplay(f, a.Size, cfg.ReplayIdentitySHA256)
		}
		if a.Role == "verifier_record" {
			var raw []byte
			raw, err = io.ReadAll(io.LimitReader(f, domain.MaxProtocolBytes+1))
			var record evaluation.VerifierRecord
			if err == nil && domain.DecodeStrict(raw, &record) == nil {
				for k, v := range record.Measurements {
					facts[k] = v
				}
			}
		}
		if a.Role == "atif" || a.Role == "trace_manifest" {
			var raw []byte
			raw, err = io.ReadAll(io.LimitReader(f, domain.MaxRawTraceBytes+1))
			var header struct {
				Version string `json:"schema_version"`
				Schema  string `json:"schema"`
			}
			if err == nil {
				err = json.Unmarshal(raw, &header)
			}
			if g.Trace == nil || a.SHA256 != g.Trace.ArtifactSHA256 ||
				a.Role == "atif" && (g.Trace.ATIFSchema == "unavailable" || header.Version != g.Trace.ATIFSchema) ||
				a.Role == "trace_manifest" && (g.Trace.ATIFSchema != "unavailable" || header.Schema != "acp.collection/1") {
				err = errors.New("trace artifact does not match its revision")
			}
		}
		f.Close()
		if err != nil {
			return out, evidenceInsufficient()
		}
		g.Artifacts = append(g.Artifacts, a)
	}
	g.Facts, _ = domain.CanonicalJSON(facts)
	out = e.Run
	if g.NodeMap != nil {
		out.ExecutorImage = ev.Image
	}
	out.Owner = domain.Owner{Kind: "grade", ID: uuid.NewString()}
	out.InitialGradeID = out.Owner.ID
	out.EvaluatorRevisionID = ev.ID
	out.Grading = g
	out.Evidence = []domain.EvidenceRef{}
	for _, a := range g.Artifacts {
		out.Evidence = append(out.Evidence, domain.EvidenceRef{Kind: "artifact", ID: a.ID, SHA256: a.SHA256})
	}
	raw, err := domain.CanonicalJSON(out)
	if err != nil || len(raw) > domain.MaxProtocolBytes {
		return out, evidenceInsufficient()
	}
	out.InputSHA256, err = runner.RunHashV2(raw)
	if err == nil {
		err = out.Validate()
	}
	return out, err
}

func verifyTaskTree(root string, c evaluation.VerifierConfig) error {
	base := filepath.Join(root, "tasks", c.SourceSHA256, filepath.FromSlash(c.TaskPath))
	resolved, err := filepath.EvalSymlinks(base)
	if err != nil || resolved != base {
		return errors.New("unsafe prepared task")
	}
	entries := []map[string]any{}
	var total int64
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("unsafe task entry")
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unsafe task entry")
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		f, err := artifacts.OpenControlled(base, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 16*1024*1024+1))
		total += int64(len(b))
		if err != nil || len(b) > 16*1024*1024 || total > 64*1024*1024 {
			return errors.New("task quota")
		}
		entries = append(entries, map[string]any{"path": filepath.ToSlash(rel), "size": len(b), "sha256": domain.SHA256(b)})
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i]["path"].(string) < entries[j]["path"].(string) })
	raw, _ := domain.CanonicalJSON(entries)
	if domain.SHA256(raw) != c.BaselineSHA256 {
		return errors.New("prepared task hash mismatch")
	}
	return nil
}

func (s *Service) Grade(ctx context.Context, id string, after string, limit int) (GradeView, error) {
	var out GradeView
	id, err := normalizeID(id)
	if err != nil {
		return out, err
	}
	if limit < 1 || limit > 100 {
		return out, problem(422, "invalid_input", "invalid score limit")
	}
	// Cursor includes the grade ID so it cannot silently be reused across grades.
	cursor := ""
	if after != "" {
		parts := strings.Split(after, "/")
		if len(parts) != 2 || parts[0] != id || !domain.ValidID(parts[1]) {
			return out, problem(400, "invalid_cursor", "cursor does not match grade")
		}
		cursor = parts[1]
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return out, translate(err)
	}
	defer tx.Rollback(context.Background())
	st := store.New(tx)
	g, err := st.Grade(ctx, id)
	if err != nil {
		return out, translate(err)
	}
	out = GradeView{ID: g.ID, AttemptID: g.AttemptID, EvaluatorID: g.EvaluatorRevisionID, InputSHA256: g.InputSHA256, Trigger: g.Trigger, ParentID: g.ParentID, RetryOf: g.RetryOf, State: g.State, ErrorCategory: g.ErrorCategory}
	owner := domain.Owner{Kind: "grade", ID: g.ID}
	if g.Trigger == "initial" {
		owner = domain.Owner{Kind: "attempt", ID: g.AttemptID}
	}
	err = tx.QueryRow(ctx, `SELECT resources_stopped_at IS NOT NULL FROM execution_sessions WHERE owner_kind=$1 AND owner_id=$2`, owner.Kind, owner.ID).Scan(&out.ResourcesStopped)
	if err != nil {
		return out, translate(err)
	}
	out.Scores, err = st.Scores(ctx, id, cursor, limit+1)
	if err != nil {
		return out, translate(err)
	}
	if len(out.Scores) > limit {
		out.HasMoreScores = true
		out.Scores = out.Scores[:limit]
		out.NextScoreCursor = id + "/" + out.Scores[limit-1].ID
	}
	return out, nil
}

func (s *Service) AttemptScore(ctx context.Context, attempt, id string) (domain.Score, error) {
	if !domain.ValidID(attempt) || !domain.ValidID(id) {
		return domain.Score{}, problem(422, "invalid_id", "invalid attempt or score id")
	}
	score, err := store.New(s.Pool).BadCaseScore(ctx, id, attempt)
	return score, translate(err)
}

func (s *Service) GradeEvaluators(ctx context.Context) ([]domain.EvaluatorRevision, error) {
	out, err := store.New(s.Pool).Evaluators(ctx)
	if err != nil {
		return nil, translate(err)
	}
	// Offer the current input contract for images already known to contain the
	// same rule code. Keep registered historical and custom revisions selectable.
	registered := make(map[string]bool, len(out))
	for _, ev := range out {
		registered[ev.ID] = true
	}
	if s.HarborImage != "" {
		ev := evaluation.PagedRules(s.HarborImage)
		if !registered[ev.ID] {
			out = append(out, ev)
		}
	}
	for _, ev := range out {
		if ev.CodeSHA256 != evaluation.RulesSHA256 {
			continue
		}
		current := evaluation.Rules(ev.Image)
		if ev.Name == current.Name && !registered[current.ID] {
			out = append(out, current)
			registered[current.ID] = true
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Revision < out[j].Revision
	})
	return out, nil
}

func (s *Service) prepareInitialGrade(ctx context.Context, e runner.ExecutionV2, r runner.ResultV2) (runner.ResultV2, error) {
	ev, err := store.New(s.Pool).Evaluator(ctx, e.Run.EvaluatorRevisionID)
	if err != nil {
		return r, err
	}
	for _, a := range r.ArtifactManifest {
		if a.Role != "verifier_record" {
			continue
		}
		root, err := traceingest.OwnerRoot(s.DataRoot, e.Attempt.DeploymentID, a.Owner)
		if err != nil {
			return r, err
		}
		f, err := artifacts.OpenPublished(root, a)
		if err != nil {
			return r, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, domain.MaxProtocolBytes+1))
		f.Close()
		if err != nil {
			return r, err
		}
		v, err := evaluation.ImportVerifier(e.Run, ev, raw, a)
		if err != nil {
			v = runner.EvaluationV2{GradeRunID: e.Run.InitialGradeID, State: domain.Failed, Error: &runner.ProtocolErrorV2{Category: "verifier_error", Stage: "verifying", Message: "verifier report validation failed"}, Scores: []domain.Score{}}
		}
		r.InitialEvaluation = v
		return runner.SealResultV2(r, e.Run)
	}
	return r, nil
}
func (s *Service) automaticRule(ctx context.Context, e runner.ExecutionV2) (*runner.RunV2, error) {
	var id *string
	err := s.Pool.QueryRow(ctx, `SELECT trace_revision_id::text FROM trace_collections WHERE attempt_id=$1`, e.Attempt.ID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && id == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Frozen executor images keep their registered implementation when the
	// control plane is upgraded. grade.py verifies the actual file SHA again.
	ev, err := s.automaticEvaluator(ctx, store.New(s.Pool), e.Run.ExecutorImage)
	if err != nil {
		return nil, err
	}
	run, err := s.buildGrade(ctx, e, GradeInput{Mode: "trace_rule", EvaluatorID: ev.ID, TraceRevisionID: *id, ParentID: e.Run.InitialGradeID, Reason: "Initial deterministic rules"}, ev)
	if err != nil {
		return nil, err
	}
	return &run, nil
}

func (s *Service) automaticEvaluator(ctx context.Context, st *store.Store, image string) (domain.EvaluatorRevision, error) {
	if s.HarborImage != "" {
		return evaluation.PagedRules(s.HarborImage), nil
	}
	return st.RegisteredRules(ctx, evaluation.Rules(image), evaluation.RuleCodeHashes)
}

// Input validation failed before any grade creator could exist. Persist that
// failure in the initial transaction without inventing outputs or capacity use.
func (s *Service) failedAutomaticRule(ctx context.Context, tx pgx.Tx, e runner.ExecutionV2) error {
	st := store.New(tx)
	ev, err := s.automaticEvaluator(ctx, st, e.Run.ExecutorImage)
	if err != nil {
		return err
	}
	if err := st.RegisterEvaluator(ctx, ev); err != nil {
		return err
	}
	id := uuid.NewString()
	raw, _ := domain.CanonicalJSON(map[string]any{"schema": "acp.grade-input-failure/1", "attempt_id": e.Attempt.ID, "parent_grade_run_id": e.Run.InitialGradeID, "evaluator_revision_id": ev.ID, "reason": "evidence_insufficient"})
	_, err = tx.Exec(ctx, `INSERT INTO grade_runs(id,attempt_id,evaluator_revision_id,input_manifest,input_sha256,trigger,parent_id) VALUES($1,$2,$3,$4,$5,'rule',$6)`, id, e.Attempt.ID, ev.ID, raw, domain.SHA256(raw), e.Run.InitialGradeID)
	if err != nil {
		return err
	}
	plan := []byte(`{"mode":"input_validation","resources":[]}`)
	_, err = tx.Exec(ctx, `INSERT INTO execution_sessions(owner_kind,owner_id,attempt_id,grade_run_id,deployment_id,supervisor_name,trial_id,input_sha256,executor_image,resource_plan,resource_plan_sha256,stop_requested_at,resources_stopped_at) VALUES('grade',$1,$2,$1,$3,$4,$5,$6,$7,$8,$9,now(),now())`, id, e.Attempt.ID, s.deployment(), runner.HarborProject(s.deployment(), domain.Owner{Kind: "grade", ID: id}, "supervisor"), "trial-"+id, domain.SHA256(raw), e.Run.ExecutorImage, plan, domain.SHA256(plan))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE grade_runs SET state='failed',error_category='evidence_insufficient',finished_at=now() WHERE id=$1`, id)
	return err
}

type GradePage struct {
	Items      []GradeCreated `json:"items"`
	HasMore    bool           `json:"has_more"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

func (s *Service) Grades(ctx context.Context, id, after string, limit int) (GradePage, error) {
	out := GradePage{Items: []GradeCreated{}}
	id, err := normalizeID(id)
	if err != nil {
		return out, err
	}
	if limit < 1 || limit > 100 {
		return out, problem(422, "invalid_input", "invalid grade limit")
	}
	cursor := ""
	if after != "" {
		parts := strings.Split(after, "/")
		if len(parts) != 2 || parts[0] != id || !domain.ValidID(parts[1]) {
			return out, problem(400, "invalid_cursor", "cursor does not match attempt")
		}
		cursor = parts[1]
	}
	a, err := store.New(s.Pool).Attempt(ctx, id)
	if err != nil {
		return out, translate(err)
	}
	if a.ProtocolMajor != 2 {
		return out, evidenceInsufficient()
	}
	rows, err := s.Pool.Query(ctx, `SELECT id,attempt_id,state,input_sha256 FROM grade_runs WHERE attempt_id=$1 AND ($2='' OR id>NULLIF($2,'')::uuid) ORDER BY id LIMIT $3`, id, cursor, limit+1)
	if err != nil {
		return out, translate(err)
	}
	defer rows.Close()
	for rows.Next() {
		var item GradeCreated
		if err = rows.Scan(&item.ID, &item.AttemptID, &item.State, &item.InputSHA256); err != nil {
			return out, translate(err)
		}
		out.Items = append(out.Items, item)
	}
	if err = rows.Err(); err != nil {
		return out, translate(err)
	}
	if len(out.Items) > limit {
		out.HasMore = true
		out.Items = out.Items[:limit]
		out.NextCursor = id + "/" + out.Items[limit-1].ID
	}
	return out, nil
}
