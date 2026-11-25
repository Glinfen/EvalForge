package service

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type ExperimentInput struct {
	PreflightInput
	Protocol *evaluation.Protocol `json:"protocol,omitempty"`
	Name     string               `json:"name,omitempty" maxLength:"120"`
}
type ExperimentPlan struct {
	ExperimentInput
	Dataset      *domain.DatasetSelection `json:"dataset,omitempty"`
	RepeatPolicy *domain.RepeatPolicy     `json:"repeat_policy,omitempty"`
}
type ExperimentCreated struct {
	ExperimentID string `json:"experiment_id" format:"uuid"`
	URL          string `json:"url"`
	SourceKind   string `json:"source_kind"`
	Purpose      string `json:"purpose"`
	Total        int    `json:"total"`
}
type ExperimentCreatedResponse = AcceptedResponse[ExperimentCreated]
type SampleCreated struct {
	SampleID   string       `json:"sample_id" format:"uuid"`
	AttemptID  string       `json:"attempt_id" format:"uuid"`
	Ordinal    int          `json:"ordinal"`
	State      domain.State `json:"state"`
	SourceKind string       `json:"source_kind"`
}
type SampleCreatedResponse = AcceptedResponse[SampleCreated]
type EvaluationPlan struct {
	Protocol      evaluation.Protocol       `json:"protocol"`
	SchemaVersion string                    `json:"schema_version"`
	Evaluators    []domain.PlannedEvaluator `json:"evaluators"`
}

func experimentProtocol(in ExperimentInput) evaluation.Protocol {
	if in.Protocol == nil {
		return (evaluation.Protocol{}).Defaults()
	}
	return in.Protocol.Defaults()
}

func normalizeExperiment(in ExperimentInput) (ExperimentInput, error) {
	var err error
	protocol := experimentProtocol(in)
	if !domain.OneOf(protocol.CompletionPolicy, "artifact_verification", "normal_completion_required") || protocol.CancellationPolicy != "exclude_user_cancelled" || !domain.OneOf(protocol.Cohort, "autonomous", "assisted") || len(protocol.ComparisonVariables) > 2 {
		return in, problem(422, "invalid_input", "invalid evaluation protocol")
	}
	protocol.ComparisonVariables = append([]string{}, protocol.ComparisonVariables...)
	sort.Strings(protocol.ComparisonVariables)
	for i, v := range protocol.ComparisonVariables {
		if !domain.OneOf(v, "agent", "model") || i > 0 && v == protocol.ComparisonVariables[i-1] {
			return in, problem(422, "invalid_input", "invalid comparison variables")
		}
	}
	if in.Protocol != nil {
		in.Protocol = &protocol
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = "未命名评测"
	}
	if utf8.RuneCountInString(in.Name) > 120 || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 {
		return in, problem(422, "invalid_input", "invalid experiment name")
	}
	if in.RepeatCount == 0 {
		in.RepeatCount = 1
	}
	if in.Purpose == "" {
		in.Purpose = "normal"
	}
	if in.DatasetVersionID, err = normalizeID(in.DatasetVersionID); err != nil {
		return in, err
	}
	if len(in.ProfileIDs) < 1 || len(in.ProfileIDs) > 2 || len(in.CaseIDs) < 1 || len(in.CaseIDs) > 50 {
		return in, problem(422, "selection_limit", checkMessages["selection_limit"])
	}
	if _, code := in.plannedSamples(); code != "" {
		return in, problem(422, code, checkMessages[code])
	}
	in.ProfileIDs = append([]string{}, in.ProfileIDs...)
	in.CaseIDs = append([]string{}, in.CaseIDs...)
	for i, id := range in.ProfileIDs {
		in.ProfileIDs[i], err = normalizeID(id)
		if err != nil {
			return in, err
		}
	}
	sort.Strings(in.ProfileIDs)
	sort.Strings(in.CaseIDs)
	for _, ids := range [][]string{in.ProfileIDs, in.CaseIDs} {
		for i, id := range ids {
			if !domain.CatalogName.MatchString(id) || i > 0 && id == ids[i-1] {
				return in, problem(422, "selection_limit", checkMessages["selection_limit"])
			}
		}
	}
	return in, nil
}
func (s *Service) checkSubmission(ctx context.Context, st *store.Store, in PreflightInput) (catalogState, string, error) {
	data, err := s.loadCatalogFrom(ctx, st)
	if err != nil {
		return data, "", err
	}
	check := s.checkPreflight(in, data, time.Now().UTC())
	if !check.Ready {
		return data, "", problem(422, check.Errors[0].Code, check.Errors[0].Message)
	}
	if check.SourceKind != "fake" {
		for _, id := range in.ProfileIDs {
			for _, p := range data.profiles {
				if p.ID == id && !domain.RegisteredAgent(p.Config) {
					return data, "", problem(422, "executor_unavailable", "agent adapter/version is not registered")
				}
			}
		}
	}
	return data, check.SourceKind, nil
}

// Called under the attempt lock before a new execution or create/start RPC.
// Reuse the frozen selection and purpose, but reload mutable readiness and
// preparation evidence. Recovery and cleanup do not depend on these gates.
func (s *Service) checkExecutionPreflight(ctx context.Context, st *store.Store, sampleID string) error {
	e, err := st.SampleExperiment(ctx, sampleID)
	if err != nil {
		return err
	}
	var plan ExperimentInput
	if err = json.Unmarshal(e.Plan, &plan); err != nil {
		return err
	}
	if domain.OneOf(e.Purpose, "candidate_verification", "candidate_live_smoke") {
		return s.checkCandidateAttempt(ctx, st, sampleID, e)
	}
	_, _, err = s.checkSubmission(ctx, st, plan.PreflightInput)
	return err
}

const experimentCreateOperation = "POST /api/v2/experiments@"

func (s *Service) CreateExperiment(ctx context.Context, key string, input ExperimentInput) (ExperimentCreatedResponse, error) {
	input, err := normalizeExperiment(input)
	if err != nil {
		return ExperimentCreatedResponse{}, err
	}
	return idempotent(s, ctx, experimentCreateOperation+s.deployment(), key, input, func(tx pgx.Tx) (ExperimentCreated, error) {
		if s.V2SubmissionsDisabled {
			return ExperimentCreated{}, problem(503, "submissions_disabled", "v2 submissions are disabled; history remains readable")
		}
		st := store.New(tx)
		data, sourceKind, err := s.checkSubmission(ctx, st, input.PreflightInput)
		if err != nil {
			return ExperimentCreated{}, err
		}
		return s.insertExperiment(ctx, tx, st, input, data, sourceKind)
	})
}

func (s *Service) insertExperiment(ctx context.Context, tx pgx.Tx, st *store.Store, input ExperimentInput, data catalogState, sourceKind string) (ExperimentCreated, error) {
	evaluators := EvaluationPlan{Protocol: experimentProtocol(input), SchemaVersion: domain.ProtocolV2, Evaluators: []domain.PlannedEvaluator{}}
	byCase := map[string]string{}
	var dataset domain.DatasetV2
	for _, d := range data.datasets {
		if d.ID == input.DatasetVersionID {
			dataset = d
			break
		}
	}
	selected := domain.DatasetSelection{
		ID: dataset.ID, Name: dataset.Manifest.SuiteID, Revision: dataset.Manifest.Revision,
		Role: dataset.Role, ManifestSHA256: dataset.ManifestSHA256, ParentID: dataset.ParentID,
	}
	for _, caseID := range input.CaseIDs {
		if member, ok := dataset.Members[caseID]; ok {
			selected.Members = append(selected.Members, member)
		}
		for _, item := range dataset.Manifest.Tasks {
			if item.ID != caseID {
				continue
			}
			for _, e := range data.evaluators {
				if e.Name+"@"+e.Revision == item.VerifierRevision {
					evaluators.Evaluators = append(evaluators.Evaluators, domain.PlannedEvaluator{CaseID: caseID, ID: e.ID, Revision: e.Name + "@" + e.Revision, CodeSHA256: e.CodeSHA256})
					byCase[caseID] = e.ID
				}
			}
		}
	}
	plan, err := domain.CanonicalJSON(ExperimentPlan{ExperimentInput: input, Dataset: &selected, RepeatPolicy: repeatPolicy(input.RepeatCount)})
	if err != nil {
		return ExperimentCreated{}, err
	}
	evaluation, _ := domain.CanonicalJSON(evaluators)
	e := domain.Experiment{ID: uuid.NewString(), Name: input.Name, Purpose: input.Purpose, AcceptanceManifestSHA256: input.AcceptanceManifestSHA256, DatasetVersionID: input.DatasetVersionID, ProfileIDs: input.ProfileIDs, EvaluationProtocol: evaluation, SourceKind: sourceKind, Plan: plan}
	if err = st.InsertExperiment(ctx, e); err != nil {
		return ExperimentCreated{}, err
	}
	for repeat := 1; repeat <= input.RepeatCount; repeat++ {
		for _, caseID := range input.CaseIDs {
			for offset := range input.ProfileIDs {
				profileID := input.ProfileIDs[(repeat-1+offset)%len(input.ProfileIDs)]
				task, err := st.CreateTaskV2(ctx, input.DatasetVersionID, caseID, profileID)
				if err != nil {
					return ExperimentCreated{}, err
				}
				if err = st.InsertSample(ctx, e.ID, task, repeat); err != nil {
					return ExperimentCreated{}, err
				}
				if _, err = s.enqueueV2(ctx, tx, task, byCase[caseID]); err != nil {
					return ExperimentCreated{}, err
				}
			}
		}
	}
	if err = st.SealExperiment(ctx, e.ID); err != nil {
		return ExperimentCreated{}, err
	}
	total, _ := input.plannedSamples()
	return ExperimentCreated{ExperimentID: e.ID, URL: "/api/v2/experiments/" + e.ID, SourceKind: e.SourceKind, Purpose: e.Purpose, Total: total}, nil
}
func (s *Service) enqueueV2(ctx context.Context, tx pgx.Tx, t domain.Task, evaluatorID string) (SampleCreated, error) {
	parsed, err := domain.ParseSnapshot(t.InputSnapshot)
	if err != nil {
		return SampleCreated{}, err
	}
	snap, ok := parsed.(domain.SnapshotV2)
	if ok && snap.SourceKind == "real" && !domain.EvaluationModeConfigured(snap.Config) {
		return SampleCreated{}, problem(422, "evaluation_mode_required", checkMessages["evaluation_mode_required"])
	}
	raw, hashErr := domain.CanonicalJSON(t.InputSnapshot)
	if ok && snap.SourceKind == "real" && snap.Config.Metering == nil {
		return SampleCreated{}, problem(422, "metering_required", checkMessages["metering_required"])
	}
	if !ok || t.ProtocolMajor != 2 || hashErr != nil || domain.SHA256(raw) != t.InputSHA256 || !(snap.SourceKind == "fake" || snap.SourceKind == "real" && domain.RegisteredAgent(snap.Config)) {
		return SampleCreated{}, problem(422, "executor_unavailable", "invalid or unsupported v2 execution")
	}
	a, err := store.CreateAttempt(ctx, tx, t.ID, s.deployment())
	if err != nil {
		return SampleCreated{}, err
	}
	run := runner.RunV2{ProtocolVersion: domain.ProtocolV2, Owner: domain.Owner{Kind: "attempt", ID: a.ID}, AttemptID: a.ID, SampleID: t.ID, Snapshot: snap, ExecutorImage: snap.Config.ExecutorImage, RequiredVersions: snap.Config.Versions, InitialGradeID: uuid.NewString(), EvaluatorRevisionID: evaluatorID, Evidence: []domain.EvidenceRef{}}
	raw, err = domain.CanonicalJSON(run)
	if err != nil {
		return SampleCreated{}, err
	}
	run.InputSHA256, err = runner.RunHashV2(raw)
	if err != nil {
		return SampleCreated{}, err
	}
	st := store.New(tx)
	if err = st.InsertExecutionV2(ctx, a, run); err != nil {
		return SampleCreated{}, err
	}
	job, err := s.Queue.InsertTx(ctx, tx, queue.ExecuteAttemptV2Args{AttemptID: a.ID}, &river.InsertOpts{Queue: queue.Name(s.deployment())})
	if err != nil {
		return SampleCreated{}, err
	}
	if err = st.BindJob(ctx, a.ID, job.Job.ID); err != nil {
		return SampleCreated{}, err
	}
	return SampleCreated{SampleID: t.ID, AttemptID: a.ID, Ordinal: a.Ordinal, State: domain.Queued, SourceKind: snap.SourceKind}, nil
}
func (s *Service) RetrySample(ctx context.Context, id, key string) (SampleCreatedResponse, error) {
	id, err := normalizeID(id)
	if err != nil {
		return SampleCreatedResponse{}, err
	}
	return idempotent(s, ctx, "POST /api/v2/samples/"+id+"/attempts@"+s.deployment(), key, struct{}{}, func(tx pgx.Tx) (SampleCreated, error) {
		if s.V2SubmissionsDisabled {
			return SampleCreated{}, problem(503, "submissions_disabled", "v2 submissions are disabled; history remains readable")
		}
		st := store.New(tx)
		if err := st.LockTask(ctx, id); err != nil {
			return SampleCreated{}, err
		}
		e, err := st.SampleExperiment(ctx, id)
		if err != nil {
			return SampleCreated{}, err
		}
		if domain.OneOf(e.Purpose, "candidate_verification", "candidate_live_smoke") {
			return SampleCreated{}, problem(409, "verification_is_single_use", "请从候选创建新的验证修订。")
		}
		task, err := st.Task(ctx, id)
		if err != nil {
			return SampleCreated{}, err
		}
		attempts, err := st.Attempts(ctx, id)
		if err != nil {
			return SampleCreated{}, err
		}
		if len(attempts) == 0 || !attempts[0].State.Terminal() {
			return SampleCreated{}, store.ErrConflict
		}
		if attempts[0].DeploymentID != s.deployment() {
			return SampleCreated{}, problem(409, "deployment_mismatch", "sample belongs to another deployment")
		}
		var plan ExperimentInput
		if err = json.Unmarshal(e.Plan, &plan); err != nil {
			return SampleCreated{}, err
		}
		// Recheck the original fixed selection/acceptance manifest, without rebuilding
		// this sample's immutable input or adding another planned member.
		if _, _, err = s.checkSubmission(ctx, st, plan.PreflightInput); err != nil {
			return SampleCreated{}, err
		}
		var evaluation EvaluationPlan
		if err = json.Unmarshal(e.EvaluationProtocol, &evaluation); err != nil {
			return SampleCreated{}, err
		}
		for _, ev := range evaluation.Evaluators {
			if ev.CaseID == task.CaseID {
				return s.enqueueV2(ctx, tx, task, ev.ID)
			}
		}
		return SampleCreated{}, problem(422, "evaluator_unavailable", checkMessages["evaluator_unavailable"])
	})
}
