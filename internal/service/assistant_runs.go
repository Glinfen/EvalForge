package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

type AnalysisInput struct {
	Mode            string   `json:"mode" enum:"analysis,adapt"`
	TargetKind      string   `json:"target_kind,omitempty" enum:"agent"`
	Target          string   `json:"target,omitempty" maxLength:"49"`
	SourcePath      string   `json:"source_path,omitempty" maxLength:"240"`
	ParentCandidate string   `json:"parent_candidate_id,omitempty" format:"uuid"`
	AssessmentID    string   `json:"assessment_id,omitempty" format:"uuid"`
	Question        string   `json:"question,omitempty" maxLength:"1000"`
	Samples         []string `json:"sample_ids,omitempty" maxItems:"100"`
	Parent          string   `json:"parent_run_id,omitempty" format:"uuid"`
}
type AnalysisAccepted struct {
	ID    string `json:"id"`
	State string `json:"state"`
}
type AnalysisRun struct {
	Mode        string           `json:"mode"`
	CandidateID string           `json:"candidate_id,omitempty"`
	Question    string           `json:"question,omitempty"`
	Samples     []string         `json:"sample_ids"`
	ID          string           `json:"id"`
	Assessment  string           `json:"assessment_id"`
	ManifestSHA string           `json:"manifest_sha256"`
	State       string           `json:"state"`
	Reason      string           `json:"reason,omitempty"`
	Created     time.Time        `json:"created_at"`
	Stopped     *time.Time       `json:"finished_at,omitempty"`
	Image       string           `json:"image"`
	Profile     string           `json:"profile_id"`
	Parent      string           `json:"parent_run_id,omitempty"`
	Model       string           `json:"model"`
	Limit       int              `json:"request_limit"`
	Requests    int              `json:"requests_started"`
	ReportSHA   string           `json:"report_sha256,omitempty"`
	Report      *analysis.Report `json:"report,omitempty"`
}
type AnalysisHistory struct {
	Runs []AnalysisAccepted `json:"runs"`
}

type AnalysisReadiness struct {
	Configured bool   `json:"configured"`
	Reason     string `json:"reason,omitempty"`
}

func (s *Service) analysisProfile(ctx context.Context, st *store.Store) (domain.ProfileV2, error) {
	var empty domain.ProfileV2
	if s.AssistantProfileID == "" || s.AssistantImage == "" || s.meterKey == "" {
		return empty, problem(422, "assistant_unconfigured", "configure an assistant image and metered Chat profile on this deployment")
	}
	profile, err := st.ProfileV2(ctx, s.AssistantProfileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, problem(422, "assistant_profile_unavailable", "registered assistant profile unavailable")
	}
	if err != nil {
		return empty, err
	}
	c := profile.Config
	chat := c.AgentKind == "patchloop" || c.HarborAgent != nil && c.HarborAgent.Wire == "chat"
	if !profile.Enabled || profile.SourceKind != "real" || !chat || c.Metering == nil || !c.Metering.Valid() || c.Metering.URL != s.MeterURL || c.Provider != s.MeterProvider || c.CredentialRef != s.MeterAccount {
		return empty, problem(422, "assistant_route_unavailable", "select an enabled Chat profile matching this deployment's meter URL, provider and account")
	}
	return profile, nil
}

func (s *Service) AnalysisReadiness(ctx context.Context) (AnalysisReadiness, error) {
	_, err := s.analysisProfile(ctx, store.New(s.Pool))
	if err == nil {
		return AnalysisReadiness{Configured: true}, nil
	}
	var problem *Error
	if errors.As(err, &problem) {
		return AnalysisReadiness{Reason: problem.Code}, nil
	}
	return AnalysisReadiness{}, translate(err)
}

const assistantRequestLimit = 24

func (s *Service) CreateAnalysis(ctx context.Context, key string, in AnalysisInput) (AcceptedResponse[AnalysisAccepted], error) {
	var empty AcceptedResponse[AnalysisAccepted]
	if in.Mode == "adapt" {
		return s.createAdaptation(ctx, key, in)
	}
	if in.TargetKind != "" || in.Target != "" || in.SourcePath != "" || in.ParentCandidate != "" || in.Mode != "analysis" || !domain.ValidID(in.AssessmentID) || len(in.Samples) > 100 || utf8.RuneCountInString(in.Question) > 1000 || in.Parent != "" && !domain.ValidID(in.Parent) {
		return empty, problem(422, "invalid_analysis", "invalid analysis scope")
	}
	in.Question = domain.RedactBadCaseText(strings.TrimSpace(in.Question), s.meterKey, s.DataRoot)
	in.Samples = append([]string{}, in.Samples...)
	slices.Sort(in.Samples)
	for n, id := range in.Samples {
		if !domain.ValidID(id) || n > 0 && id == in.Samples[n-1] {
			return empty, problem(422, "invalid_scope", "invalid or repeated sample id")
		}
	}
	return idempotent(s, ctx, "POST /api/v2/assistant-runs@"+s.deployment(), key, in, func(tx pgx.Tx) (AnalysisAccepted, error) {
		var out AnalysisAccepted

		st := store.New(tx)
		r, err := st.Assessment(ctx, in.AssessmentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, problem(422, "sealed_assessment_required", "a sealed assessment with a reproducible manifest is required")
		}
		if err != nil {
			return out, err
		}
		if _, err = analysis.Select(r, in.Samples); err != nil {
			return out, problem(422, "invalid_scope", err.Error())
		}
		var foreign bool
		err = tx.QueryRow(ctx, `SELECT coalesce(bool_or(a.deployment_id<>$2),true) FROM experiment_samples es JOIN attempts a ON a.task_id=es.task_id WHERE es.experiment_id=$1 AND a.created_at<=$3`, r.Manifest.ExperimentID, s.deployment(), r.Manifest.Cutoff).Scan(&foreign)
		if err != nil {
			return out, err
		}
		if foreign {
			return out, problem(422, "assessment_deployment_mismatch", "assessment belongs to another deployment")
		}
		if in.Parent != "" {
			var ok bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM assistant_runs WHERE id=$1 AND assessment_id=$2 AND deployment_id=$3)`, in.Parent, r.ID, s.deployment()).Scan(&ok)
			if err != nil {
				return out, err
			}
			if !ok {
				return out, problem(422, "invalid_parent", "parent analysis is outside this assessment")
			}
		}
		profile, err := s.analysisProfile(ctx, st)
		if err != nil {
			return out, err
		}
		out = AnalysisAccepted{uuid.NewString(), "queued"}
		raw, _ := domain.CanonicalJSON([]any{in, r.ManifestSHA256, s.AssistantImage, profile.ConfigSHA256, assistantRequestLimit})
		inputSHA := domain.SHA256(raw)
		job, err := s.Queue.InsertTx(ctx, tx, queue.AnalysisArgs{ID: out.ID}, &river.InsertOpts{Queue: queue.AssistantQueue(s.deployment())})
		if err != nil {
			return out, err
		}
		ids, _ := json.Marshal(in.Samples)
		_, err = tx.Exec(ctx, `INSERT INTO assistant_runs(id,deployment_id,assessment_id,manifest_sha256,question,sample_ids,input_sha256,image,profile_id,profile_sha256,parent_id,request_limit,river_job_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,'')::uuid,$12,$13)`, out.ID, s.deployment(), r.ID, r.ManifestSHA256, in.Question, ids, inputSHA, s.AssistantImage, profile.ID, profile.ConfigSHA256, in.Parent, assistantRequestLimit, job.Job.ID)
		if err != nil {
			return out, err
		}
		return out, s.enrollAssistant(ctx, tx, out.ID, inputSHA, profile.Config)
	})
}
func (s *Service) Analysis(ctx context.Context, id string) (v AnalysisRun, err error) {
	if !domain.ValidID(id) {
		return v, problem(422, "invalid_id", "invalid analysis id")
	}
	var data []byte
	err = s.Pool.QueryRow(ctx, `SELECT a.mode,coalesce((SELECT id::text FROM adapter_candidates WHERE id=a.id),''),a.id,coalesce(a.assessment_id::text,''),a.manifest_sha256,a.state,a.reason,a.question,a.sample_ids,a.created_at,a.resources_stopped_at,a.image,a.profile_id,coalesce(a.parent_id::text,''),u.model,a.request_limit,a.requests_started,coalesce(a.report_sha256,''),a.report FROM assistant_runs a JOIN usage_sessions u ON u.owner_kind='assistant' AND u.owner_id=a.id WHERE a.id=$1 AND a.deployment_id=$2`, id, s.deployment()).Scan(&v.Mode, &v.CandidateID, &v.ID, &v.Assessment, &v.ManifestSHA, &v.State, &v.Reason, &v.Question, &v.Samples, &v.Created, &v.Stopped, &v.Image, &v.Profile, &v.Parent, &v.Model, &v.Limit, &v.Requests, &v.ReportSHA, &data)
	if err == nil && data != nil {
		err = json.Unmarshal(data, &v.Report)
		if err == nil {
			raw, e := domain.CanonicalJSON(v.Report)
			if e != nil || domain.SHA256(raw) != v.ReportSHA {
				err = errors.New("report integrity mismatch")
			}
		}
	}
	return v, translate(err)
}
func (s *Service) AnalysisHistory(ctx context.Context, id string) (AnalysisHistory, error) {
	out := AnalysisHistory{Runs: []AnalysisAccepted{}}
	if !domain.ValidID(id) {
		return out, problem(422, "invalid_id", "invalid assessment id")
	}
	rows, err := s.Pool.Query(ctx, `SELECT id,state FROM assistant_runs WHERE assessment_id=$1 AND deployment_id=$2 ORDER BY created_at DESC,id DESC LIMIT 30`, id, s.deployment())
	if err != nil {
		return out, translate(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a AnalysisAccepted
		if err = rows.Scan(&a.ID, &a.State); err != nil {
			return out, translate(err)
		}
		out.Runs = append(out.Runs, a)
	}
	return out, translate(rows.Err())
}
func (s *Service) CancelAnalysis(ctx context.Context, id string) (AnalysisRun, error) {
	if !domain.ValidID(id) {
		return AnalysisRun{}, problem(422, "invalid_id", "invalid analysis id")
	}
	_, err := s.Pool.Exec(ctx, `UPDATE assistant_runs SET state=CASE WHEN state='queued' THEN 'cancelled' ELSE 'cancelling' END,reason='user_cancelled',stop_requested_at=coalesce(stop_requested_at,clock_timestamp()),resources_stopped_at=CASE WHEN state='queued' THEN clock_timestamp() END WHERE id=$1 AND deployment_id=$2 AND state IN ('queued','running','cleanup_required')`, id, s.deployment())
	if err != nil {
		return AnalysisRun{}, translate(err)
	}
	return s.Analysis(ctx, id)
}
func (s *Service) AnalysisUsage(ctx context.Context, id string, cut time.Time, offset, limit int) (store.UsagePage, error) {
	if !domain.ValidID(id) || offset < 0 || limit < 1 || limit > 100 {
		return store.UsagePage{}, problem(422, "invalid_page", "invalid analysis usage query")
	}
	tx, err := store.BeginRead(ctx, s.Pool)
	if err != nil {
		return store.UsagePage{}, translate(err)
	}
	defer tx.Rollback(context.Background())
	var now time.Time
	err = tx.QueryRow(ctx, `SELECT statement_timestamp() FROM assistant_runs WHERE id=$1 AND deployment_id=$2`, id, s.deployment()).Scan(&now)
	if err != nil {
		return store.UsagePage{}, translate(err)
	}
	if cut.IsZero() {
		cut = now
	} else if cut.After(now) {
		return store.UsagePage{}, problem(422, "invalid_cutoff", "cutoff is in the future")
	}
	p, err := store.New(tx).AssistantUsagePage(ctx, id, cut, offset, limit)
	return p, translate(err)
}
