package service

import (
	"context"
	"encoding/json"
	"errors"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (s *Service) ExecuteAnalysis(ctx context.Context, id string) error {
	for {
		done, err := s.advanceAnalysis(ctx, id)
		if done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

type assistantContainer struct {
	ID, State, Image string
	Exit             int
	Labels           map[string]string
}

func (s *Service) inspectAnalysis(ctx context.Context, j analysisJob) (*assistantContainer, error) {
	format := `{"ID":{{json .Id}},"Image":{{json .Config.Image}},"State":{{json .State.Status}},"Exit":{{.State.ExitCode}},"Labels":{{json .Config.Labels}}}`
	raw, err := s.AssistantCLI.Run(ctx, nil, "container", "inspect", "--format", format, "acp-analysis-"+j.ID)
	if errors.Is(err, runner.ErrContainerMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c assistantContainer
	if json.Unmarshal(raw, &c) != nil || !domain.SHA256Pattern.MatchString(c.ID) || c.Image != j.Image || c.Labels["acp.analysis_id"] != j.ID || c.Labels["acp.deployment_id"] != s.deployment() || c.Labels["acp.input_sha256"] != j.Input || c.Labels["acp.image"] != j.Image || c.Labels["acp.bundle"] != j.Bundle {
		return nil, errors.New("analysis_resource_identity_mismatch")
	}
	return &c, nil
}

func (s *Service) createAnalysisContainer(ctx context.Context, j analysisJob) error {
	root := s.HostDataRoot
	if root == "" {
		root = s.DataRoot
	}
	root = s.analysisDir(root, j.ID)
	if strings.ContainsAny(root, ",\r\n") || !filepath.IsAbs(root) {
		return errors.New("invalid_data_root")
	}
	token := store.MeterToken(s.meterKey, s.deployment(), store.MeterOwner{Kind: "assistant", ID: j.ID}, j.Input)
	_, err := s.AssistantCLI.Run(ctx, []string{"ACP_OPERATION_TOKEN=" + token}, "create", "--pull", "never", "--name", "acp-analysis-"+j.ID,
		"--label", "acp.analysis_id="+j.ID, "--label", "acp.deployment_id="+s.deployment(), "--label", "acp.input_sha256="+j.Input, "--label", "acp.bundle="+j.Bundle, "--label", "acp.image="+j.Image,
		"--network", "none", "--read-only", "--user", "10001:10001", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "128", "--cpus", "1", "--memory", "1536m", "--memory-swap", "1536m", "--init",
		"--log-driver", "local", "--log-opt", "max-size=1m", "--log-opt", "max-file=2", "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
		"--mount", "type=bind,src="+filepath.Join(root, "input")+",dst=/input,readonly", "--mount", "type=bind,src="+filepath.Join(root, "output")+",dst=/output",
		"--mount", "type=volume,src="+s.deployment()+"-assistant-meter,dst=/meter,readonly,volume-nocopy", "--env", "ACP_OPERATION_TOKEN", j.Image)
	return err
}
func (s *Service) readAnalysisReport(j analysisJob) (*analysis.Report, error) {
	path := filepath.Join(s.analysisDir(s.DataRoot, j.ID), "output", "report.json")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 256*1024 {
		return nil, errors.New("invalid_output")
	}
	// The container is stopped before this read. Neither the parent directory
	// nor the evidence mount is writable by the assistant.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 256*1024+1))
	if err != nil {
		return nil, err
	}
	var draft analysis.Draft
	if domain.DecodeStrict(raw, &draft) != nil {
		return nil, errors.New("invalid_output")
	}
	facts, err := os.Open(filepath.Join(s.analysisDir(s.DataRoot, j.ID), "input", "facts.jsonl"))
	if err != nil {
		return nil, err
	}
	defer facts.Close()
	report, err := analysis.Verify(draft, facts, j.Bundle, j.Assessment, j.Manifest, j.Cutoff.UTC().Format(time.RFC3339Nano))
	return &report, err
}

// A row lock serializes a short container control step with cancellation.
// Launch and start intent are committed on separate turns before docker start.
func (s *Service) advanceAnalysis(ctx context.Context, id string) (done bool, err error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.Background())
	var j analysisJob
	var ids []byte
	err = tx.QueryRow(ctx, `SELECT a.mode,a.id,coalesce(a.assessment_id::text,''),a.manifest_sha256,a.question,a.sample_ids,a.input_sha256,a.image,a.state,a.reason,coalesce(a.bundle_sha256,''),u.model,u.effort,a.request_limit,a.launch_intent,a.start_intent,a.exit_code,a.deadline,coalesce(r.cutoff,a.created_at) FROM assistant_runs a LEFT JOIN assessments r ON r.id=a.assessment_id JOIN usage_sessions u ON u.owner_kind='assistant' AND u.owner_id=a.id WHERE a.id=$1 AND a.deployment_id=$2 FOR UPDATE OF a`, id, s.deployment()).Scan(&j.Mode, &j.ID, &j.Assessment, &j.Manifest, &j.Question, &ids, &j.Input, &j.Image, &j.State, &j.Reason, &j.Bundle, &j.Model, &j.Effort, &j.Limit, &j.Created, &j.StartIntent, &j.Exit, &j.Deadline, &j.Cutoff)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if domain.OneOf(j.State, "succeeded", "failed", "cancelled") {
		return true, nil
	}
	if err = json.Unmarshal(ids, &j.Samples); err != nil {
		return false, err
	}
	finish := func(state, reason string, r *analysis.Report) (bool, error) {
		var data []byte
		var hash *string
		if r != nil {
			var e error
			data, e = domain.CanonicalJSON(r)
			if e != nil {
				return false, e
			}
			h := domain.SHA256(data)
			hash = &h
		}
		_, e := tx.Exec(ctx, `UPDATE assistant_runs SET state=$2,reason=$3,report=$4,report_sha256=$5,resources_stopped_at=clock_timestamp() WHERE id=$1`, id, state, reason, data, hash)
		if e != nil {
			return false, e
		}
		return true, tx.Commit(ctx)
	}
	update := func(sql string, args ...any) (bool, error) {
		_, e := tx.Exec(ctx, sql, args...)
		if e != nil {
			return false, e
		}
		return false, tx.Commit(ctx)
	}
	if j.State == "queued" {
		// Recovered work can outlive its original River delivery. Keep one active
		// assistant per deployment even while an old worker is being reconciled.
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "assistant-slot:"+s.deployment())
		if err != nil {
			return false, err
		}
		var busy bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM assistant_runs WHERE deployment_id=$1 AND state IN ('running','cancelling','cleanup_required'))`, s.deployment()).Scan(&busy)
		if err != nil || busy {
			return false, err
		}
		return update(`UPDATE assistant_runs SET state='running',deadline=clock_timestamp()+interval '15 minutes' WHERE id=$1`, id)
	}
	stopping := j.State == "cancelling" || j.State == "cleanup_required"
	if !stopping && j.Deadline != nil && !time.Now().Before(*j.Deadline) {
		return update(`UPDATE assistant_runs SET state='cleanup_required',reason='deadline_exceeded',stop_requested_at=clock_timestamp() WHERE id=$1`, id)
	}
	if !j.Created && !stopping {
		var digest string
		var e error
		if j.Mode == "adapt" {
			digest, e = s.prepareAdaptation(ctx, tx, j)
			if e != nil {
				return finish("failed", adaptReason(e), nil)
			}
		} else {
			digest, e = s.prepareAnalysis(ctx, tx, j)
		}
		if e != nil {
			return finish("failed", "evidence_unavailable", nil)
		}
		return update(`UPDATE assistant_runs SET bundle_sha256=$2,launch_intent=true WHERE id=$1`, id, digest)
	}
	cleanup := func(reason string) (bool, error) {
		return update(`UPDATE assistant_runs SET state='cleanup_required',reason=CASE WHEN reason='' THEN $2 ELSE reason END,stop_requested_at=coalesce(stop_requested_at,clock_timestamp()) WHERE id=$1`, id, reason)
	}
	c, e := s.inspectAnalysis(ctx, j)
	if e != nil {
		return cleanup("container_inspection_unconfirmed")
	}
	if stopping {
		if c != nil {
			_, e = s.AssistantCLI.Run(ctx, nil, "rm", "--force", c.ID)
			if e != nil && !errors.Is(e, runner.ErrContainerMissing) {
				return cleanup("cleanup_unconfirmed")
			}
			return false, tx.Commit(ctx)
		}
		if j.Reason == "user_cancelled" {
			return finish("cancelled", j.Reason, nil)
		}
		return finish("failed", j.Reason, nil)
	}
	if c == nil && !j.StartIntent {
		if e = s.createAnalysisContainer(ctx, j); e != nil {
			return cleanup("container_create_unconfirmed")
		}
		return update(`UPDATE assistant_runs SET start_intent=true WHERE id=$1`, id)
	}
	if c != nil && c.State == "created" {
		if !j.StartIntent {
			return update(`UPDATE assistant_runs SET start_intent=true WHERE id=$1`, id)
		}
		if _, e = s.AssistantCLI.Run(ctx, nil, "start", c.ID); e != nil {
			return cleanup("container_start_unconfirmed")
		}
		return false, tx.Commit(ctx)
	}
	if c != nil && c.State == "running" {
		return false, nil
	}
	if c != nil && !domain.OneOf(c.State, "exited", "dead") {
		return cleanup("container_state_unknown")
	}
	if c != nil {
		if j.Exit == nil {
			return update(`UPDATE assistant_runs SET exit_code=$2, stop_requested_at=coalesce(stop_requested_at,clock_timestamp()) WHERE id=$1`, id, c.Exit)
		}
		if _, e = s.AssistantCLI.Run(ctx, nil, "rm", c.ID); e != nil && !errors.Is(e, runner.ErrContainerMissing) {
			return false, e
		}
	}
	if j.Exit != nil && *j.Exit != 0 {
		return finish("failed", "assistant_execution_failed", nil)
	}
	if j.Mode == "adapt" {
		if j.Exit == nil {
			return finish("failed", "interrupted", nil)
		}
		if e := s.sealAdapter(ctx, tx, j); e != nil {
			if errors.Is(e, errAdapterSnapshot) {
				return finish("failed", "source_snapshot_mismatch", nil)
			}
			return false, e
		}
		return finish("succeeded", "", nil)
	}
	report, readErr := s.readAnalysisReport(j)
	if readErr != nil {
		reason := "invalid_report"
		var validation analysis.ValidationError
		if errors.As(readErr, &validation) {
			reason = validation.Error()
		}
		if errors.Is(readErr, os.ErrNotExist) {
			reason = "interrupted"
		}
		return finish("failed", reason, nil)
	}
	return finish("succeeded", "", report)
}
func (s *Service) ReconcileAnalyses(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, `UPDATE assistant_runs a SET state='failed',reason='queue_discarded',resources_stopped_at=clock_timestamp() WHERE deployment_id=$1 AND state='queued' AND NOT EXISTS(SELECT 1 FROM river_job j WHERE j.id=a.river_job_id AND j.state NOT IN ('discarded','cancelled','completed'))`, s.deployment())
	if err != nil {
		return err
	}
	var id string
	err = s.Pool.QueryRow(ctx, `SELECT id FROM assistant_runs WHERE deployment_id=$1 AND state IN ('running','cancelling','cleanup_required') ORDER BY created_at LIMIT 1`, s.deployment()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.advanceAnalysis(ctx, id)
	return err
}
