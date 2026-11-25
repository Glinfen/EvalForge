package store

import (
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const experimentColumns = `e.id,e.name,e.purpose,e.acceptance_manifest_sha256,e.dataset_version_id,e.profile_ids,e.evaluation_protocol,e.source_kind,e.plan,e.sealed,e.created_at`

func scanExperiment(row interface{ Scan(...any) error }) (domain.Experiment, error) {
	var e domain.Experiment
	err := row.Scan(&e.ID, &e.Name, &e.Purpose, &e.AcceptanceManifestSHA256, &e.DatasetVersionID, &e.ProfileIDs, &e.EvaluationProtocol, &e.SourceKind, &e.Plan, &e.Sealed, &e.CreatedAt)
	return e, err
}
func (s *Store) InsertExperiment(ctx context.Context, e domain.Experiment) error {
	_, err := s.db.Exec(ctx, `INSERT INTO experiments(id,name,purpose,acceptance_manifest_sha256,dataset_version_id,profile_ids,evaluation_protocol,source_kind,plan) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, e.ID, e.Name, e.Purpose, e.AcceptanceManifestSHA256, e.DatasetVersionID, e.ProfileIDs, e.EvaluationProtocol, e.SourceKind, e.Plan)
	return err
}
func (s *Store) InsertSample(ctx context.Context, eID string, t domain.Task, repeatIndex int) error {
	_, err := s.db.Exec(ctx, `INSERT INTO experiment_samples(experiment_id,task_id,case_id,profile_id,repeat_index) VALUES($1,$2,$3,$4,$5)`, eID, t.ID, t.CaseID, t.ProfileID, repeatIndex)
	return err
}
func (s *Store) SealExperiment(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `UPDATE experiments SET sealed=true WHERE id=$1 AND NOT sealed`, id)
	return err
}
func (s *Store) Experiment(ctx context.Context, id string) (domain.Experiment, error) {
	return scanExperiment(s.db.QueryRow(ctx, `SELECT `+experimentColumns+` FROM experiments e WHERE e.id=$1 AND e.sealed`, id))
}
func (s *Store) SampleExperiment(ctx context.Context, id string) (domain.Experiment, error) {
	return scanExperiment(s.db.QueryRow(ctx, `SELECT `+experimentColumns+` FROM experiments e JOIN experiment_samples m ON m.experiment_id=e.id WHERE m.task_id=$1 AND e.sealed`, id))
}

type ExperimentProgress struct {
	Total     int `json:"total"`
	Active    int `json:"active"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
}

func (p ExperimentProgress) State() string {
	if p.Active > 0 {
		return "running"
	}
	if p.Total > 0 && p.Cancelled == p.Total {
		return "cancelled"
	}
	return "completed"
}

const experimentProgressSQL = `SELECT count(*) AS total,
 count(*) FILTER(WHERE a.state IN ('queued','running','cancelling','cleanup_required')) AS active,
 count(*) FILTER(WHERE a.state='succeeded') AS succeeded,
 count(*) FILTER(WHERE a.state IN ('failed','timed_out')) AS failed,
 count(*) FILTER(WHERE a.state='cancelled') AS cancelled
 FROM experiment_samples m JOIN LATERAL (SELECT state FROM attempts WHERE task_id=m.task_id ORDER BY ordinal DESC LIMIT 1) a ON true WHERE m.experiment_id=e.id`

func (s *Store) ExperimentProgress(ctx context.Context, id string) (ExperimentProgress, error) {
	var p ExperimentProgress
	err := s.db.QueryRow(ctx, `SELECT p.* FROM experiments e CROSS JOIN LATERAL (`+experimentProgressSQL+`) p WHERE e.id=$1`, id).Scan(&p.Total, &p.Active, &p.Succeeded, &p.Failed, &p.Cancelled)
	return p, err
}
func (s *Store) ExperimentPage(ctx context.Context, state string, limit int, before *time.Time, id string) ([]domain.Experiment, error) {
	rows, err := s.db.Query(ctx, `SELECT `+experimentColumns+` FROM experiments e CROSS JOIN LATERAL (`+experimentProgressSQL+`) p
 WHERE e.sealed AND e.purpose NOT IN ('candidate_verification','candidate_live_smoke') AND ($1='' OR $1=CASE WHEN p.active>0 THEN 'running' WHEN p.total>0 AND p.cancelled=p.total THEN 'cancelled' ELSE 'completed' END)
 AND ($2::timestamptz IS NULL OR (e.created_at,e.id)<($2,$3::uuid)) ORDER BY e.created_at DESC,e.id DESC LIMIT $4`, state, before, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Experiment{}
	for rows.Next() {
		e, err := scanExperiment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type SampleRow struct {
	ID, CaseID, ProfileID, InputSHA256 string
	RepeatIndex                        int
	CreatedAt                          time.Time
}

func (s *Store) SamplePage(ctx context.Context, experimentID string, limit int, before *time.Time, id string) ([]SampleRow, error) {
	rows, err := s.db.Query(ctx, `SELECT t.id,t.case_id,t.profile_id,t.input_sha256,m.repeat_index,t.created_at FROM experiment_samples m JOIN tasks t ON t.id=m.task_id WHERE m.experiment_id=$1 AND ($2::timestamptz IS NULL OR (t.created_at,t.id)<($2,$3::uuid)) ORDER BY t.created_at DESC,t.id DESC LIMIT $4`, experimentID, before, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SampleRow{}
	for rows.Next() {
		var r SampleRow
		if err = rows.Scan(&r.ID, &r.CaseID, &r.ProfileID, &r.InputSHA256, &r.RepeatIndex, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// The frozen run is also the initial grade's declared input. Outputs and scores
// remain separate evidence; no private run JSON is used as an API response.
func (s *Store) InsertExecutionV2(ctx context.Context, a domain.Attempt, run runner.RunV2) error {
	if a.ProtocolMajor != 2 || run.Owner.Kind != "attempt" || run.AttemptID != a.ID || run.SampleID != a.TaskID {
		return errors.New("invalid session binding")
	}
	raw, err := domain.CanonicalJSON(run)
	if err != nil {
		return err
	}
	if err = run.Validate(); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO grade_runs(id,attempt_id,evaluator_revision_id,input_manifest,input_sha256,trigger) VALUES($1,$2,$3,$4,$5,'initial')`, run.InitialGradeID, a.ID, run.EvaluatorRevisionID, raw, domain.SHA256(raw))
	if err != nil {
		return err
	}
	resources := []map[string]string{}
	roles := []string{"supervisor", "agent", "verifier"}
	if run.Snapshot.SourceKind == "real" && domain.OneOf(run.Snapshot.Config.Versions.Adapter, "acp-patchloop-eval-a8ccc0667471-4", "acp-patchloop-eval-a8ccc0667471-5") &&
		strings.HasPrefix(run.Snapshot.Case.VerifierRevision, "harbor-native-verifier@") {
		roles = append(roles, "tools")
	}
	for _, role := range roles {
		project := runner.HarborProject(a.DeploymentID, run.Owner, role)
		name := project
		if role != "supervisor" {
			name += "-main"
		}
		resources = append(resources, map[string]string{"kind": "container", "name": name, "role": role, "project": project})
		if role == "agent" || role == "verifier" {
			resources = append(resources, map[string]string{"kind": "network", "name": project + "-net", "role": role, "project": project})
		}
		if role != "supervisor" {
			resources = append(resources, map[string]string{"kind": "volume", "name": project + "-scratch", "role": role, "project": project})
		}
	}
	plan, err := domain.CanonicalJSON(map[string]any{"schema_version": "2.0", "source_kind": run.Snapshot.SourceKind, "resources": resources})
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO execution_sessions(owner_kind,owner_id,attempt_id,initial_grade_id,deployment_id,supervisor_name,trial_id,input_sha256,executor_image,resource_plan,resource_plan_sha256) VALUES('attempt',$1,$1,$2,$3,$4,$5,$6,$7,$8,$9)`, a.ID, run.InitialGradeID, a.DeploymentID, runner.HarborProject(a.DeploymentID, run.Owner, "supervisor"), "trial-"+a.ID, run.InputSHA256, run.ExecutorImage, plan, domain.SHA256(plan))
	return err
}
func (s *Store) ExecutionRunV2(ctx context.Context, a domain.Attempt) (runner.RunV2, error) {
	var raw []byte
	var hash, image, deployment, planKind, planHash string
	var plan []byte
	err := s.db.QueryRow(ctx, `SELECT g.input_manifest,s.input_sha256,s.executor_image,s.deployment_id,s.resource_plan->>'source_kind',s.resource_plan,s.resource_plan_sha256 FROM execution_sessions s JOIN grade_runs g ON g.id=s.initial_grade_id AND g.attempt_id=s.attempt_id WHERE s.owner_kind='attempt' AND s.owner_id=$1 AND s.attempt_id=$1`, a.ID).Scan(&raw, &hash, &image, &deployment, &planKind, &plan, &planHash)
	if err != nil {
		return runner.RunV2{}, err
	}
	canonical, err := domain.CanonicalJSON(json.RawMessage(plan))
	if err != nil || domain.SHA256(canonical) != planHash {
		return runner.RunV2{}, errors.New("resource plan fingerprint mismatch")
	}
	run, err := runner.ParseRunV2(raw)
	if err == nil && (run.AttemptID != a.ID || run.SampleID != a.TaskID || run.InputSHA256 != hash || run.ExecutorImage != image || deployment != a.DeploymentID || planKind != run.Snapshot.SourceKind) {
		err = errors.New("execution session identity mismatch")
	}
	return run, err
}
func (s *Store) StartFakeSession(ctx context.Context, a domain.Attempt, run runner.RunV2) error {
	_, err := s.db.Exec(ctx, `UPDATE execution_sessions SET launch_requested_at=COALESCE(launch_requested_at,now()),deadline=COALESCE(deadline,now()+$2::bigint*interval '1 millisecond') WHERE owner_kind='attempt' AND owner_id=$1`, a.ID, run.Snapshot.Config.Budget.HardMS)
	return err
}
func (s *Store) FinishFakeSession(ctx context.Context, a domain.Attempt, run runner.RunV2, result runner.ResultV2) error {
	if run.Snapshot.SourceKind != "fake" || result.Validate(run) != nil {
		return errors.New("invalid fake result")
	}
	tag, err := s.db.Exec(ctx, `UPDATE execution_sessions SET resources_stopped_at=COALESCE(resources_stopped_at,now()) WHERE owner_kind='attempt' AND owner_id=$1 AND resource_plan->>'source_kind'='fake' AND NOT EXISTS(SELECT 1 FROM execution_resources WHERE owner_kind='attempt' AND owner_id=$1)`, a.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("fake resources not confirmed stopped")
	}
	var category *string
	if result.AgentExecution.Error != nil {
		value := result.AgentExecution.Error.Category
		category = &value
	}
	_, err = s.db.Exec(ctx, `UPDATE grade_runs SET state=$2,error_category=$3,finished_at=now() WHERE id=$1 AND state='queued'`, run.InitialGradeID, result.InitialEvaluation.State, category)
	if err != nil {
		return err
	}
	raw, err := domain.CanonicalJSON(result)
	if err != nil {
		return err
	}
	return s.Finish(ctx, a.ID, result.AgentExecution.State, domain.NotRun, category, raw, json.RawMessage(`[]`))
}
