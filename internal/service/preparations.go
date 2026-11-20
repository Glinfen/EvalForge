package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// A draft can change experiment options only. Its dataset, members and profiles
// always come from the immutable, explicitly confirmed preparation.
type PreparationDraft struct {
	Name        string               `json:"name,omitempty" maxLength:"120"`
	RepeatCount int                  `json:"repeat_count,omitempty" minimum:"1" maximum:"100"`
	Protocol    *evaluation.Protocol `json:"protocol,omitempty"`
}
type PreparationConfirm struct {
	PlanSHA string            `json:"plan_sha256" pattern:"^[0-9a-f]{64}$"`
	Draft   *PreparationDraft `json:"draft,omitempty"`
}
type PreparationAccepted struct {
	ID string `json:"id" format:"uuid"`
}
type PreparationResponse = AcceptedResponse[PreparationAccepted]

const preparationExperimentKey = "harbor-prep-"

type PreparationProgress struct {
	CaseID              string `json:"case_id"`
	Verified            bool   `json:"verified"`
	DownloadedTaskBytes *int64 `json:"downloaded_task_bytes"`
}
type PreparationView struct {
	Items        []PreparationProgress `json:"items"`
	ID           string                `json:"id" format:"uuid"`
	PlanSHA      string                `json:"plan_sha256"`
	State        string                `json:"state"`
	Reason       string                `json:"reason,omitempty"`
	Selection    HarborSelection       `json:"selection"`
	Completed    int                   `json:"completed"`
	Total        int                   `json:"total"`
	DatasetID    string                `json:"dataset_id,omitempty"`
	ExperimentID string                `json:"experiment_id,omitempty"`
	UpdatedAt    time.Time             `json:"updated_at"`
}

func (p harborPlan) experiment(dataset string, d PreparationDraft) ExperimentInput {
	return ExperimentInput{PreflightInput: PreflightInput{DatasetVersionID: dataset, CaseIDs: p.Selection.CaseIDs, ProfileIDs: p.Selection.Profiles, RepeatCount: d.RepeatCount}, Name: d.Name, Protocol: d.Protocol}
}

func (s *Service) frozenHarborPlan(ctx context.Context, sha string) (harborPlan, error) {
	var plan harborPlan
	if !domain.SHA256Pattern.MatchString(sha) {
		return plan, problem(422, "invalid_input", "invalid plan digest")
	}
	err := s.Pool.QueryRow(ctx, `SELECT plan FROM harbor_plans WHERE deployment=$1 AND sha256=$2`, s.deployment(), sha).Scan(&plan)
	if err != nil {
		return plan, translate(err)
	}
	if plan.public().PlanSHA != sha {
		return plan, problem(409, "plan_changed", "资源清单校验失败，请重新预览")
	}
	return plan, nil
}

func (s *Service) inspectPlan(ctx context.Context, p harborPlan) (harborPlan, error) {
	var current harborPlan
	if s.HarborBridge == nil || s.HarborImage != p.ExecutorImage || s.HarborToolsImage != p.ToolsImage {
		return current, problem(409, "plan_changed", "准备环境已变化，请重新预览")
	}
	approved := map[string]map[string]string{}
	for _, item := range p.Items {
		if len(item.ImageSources) > 0 {
			approved[item.Case] = item.ImageSources
		}
	}
	err := s.HarborBridge(ctx, map[string]any{"action": "preview", "selection": p.Selection, "resolved": p.harborMetadata, "agents": p.Agents, "tools_image": p.ToolsImage, "approved_images": approved}, &current)
	if err != nil {
		return current, err
	}
	return current, checkConsent(p, current)
}

func checkConsent(p, now harborPlan) error {
	changed := func() error {
		return problem(409, "plan_changed", "资源指纹或下载范围已变化，请重新预览并确认")
	}
	if p.Platform != now.Platform || p.Revision != now.Revision || !slices.Equal(p.Selection.CaseIDs, now.Selection.CaseIDs) || len(p.Items) != len(now.Items) {
		return changed()
	}
	type itemID struct{ member, kind, agent string }
	old := map[itemID]HarborResource{}
	for _, i := range p.Items {
		old[itemID{i.Case, i.Kind, i.Agent}] = i
	}
	for _, next := range now.Items {
		key := itemID{next.Case, next.Kind, next.Agent}
		prev, ok := old[key]
		delete(old, key)
		if !ok {
			return changed()
		}
		if prev.State == "blocked" {
			return problem(422, "preparation_blocked", prev.Reason)
		}
		if next.State == "blocked" || !domain.OneOf(next.State, "cached", prev.State) {
			return changed()
		}
		// A warm observation must still denote the same local OCI image.
		if prev.Key != next.Key || prev.Resolved != "" && prev.Resolved != next.Resolved ||
			prev.ResolvedVerifier != "" && prev.ResolvedVerifier != next.ResolvedVerifier ||
			len(prev.ImageSources) > 0 && !maps.Equal(prev.ImageSources, next.ImageSources) {
			return changed()
		}
	}
	if len(old) != 0 {
		return changed()
	}
	return nil
}

func (s *Service) ConfirmPreparation(ctx context.Context, key string, in PreparationConfirm) (PreparationResponse, error) {
	const endpoint = "POST /api/v2/preparations@"
	operation := endpoint + s.deployment()
	if !idempotencyKey.MatchString(key) {
		return PreparationResponse{}, problem(422, "invalid_idempotency_key", "invalid Idempotency-Key")
	}
	if r, err := store.New(s.Pool).Idempotency(ctx, operation, key); err == nil {
		raw, _ := domain.CanonicalJSON(in)
		return replay[PreparationAccepted](r, domain.SHA256(raw))
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return PreparationResponse{}, translate(err)
	}
	plan, err := s.frozenHarborPlan(ctx, in.PlanSHA)
	if err != nil {
		return PreparationResponse{}, err
	}
	if in.Draft != nil {
		if s.V2SubmissionsDisabled {
			return PreparationResponse{}, problem(503, "submissions_disabled", checkMessages["submissions_disabled"])
		}
		if _, err = normalizeExperiment(plan.experiment(uuid.Nil.String(), *in.Draft)); err != nil {
			return PreparationResponse{}, err
		}
	}
	if _, err = s.inspectPlan(ctx, plan); err != nil {
		return PreparationResponse{}, err
	}
	return idempotent(s, ctx, operation, key, in, func(tx pgx.Tx) (PreparationAccepted, error) {
		result := PreparationAccepted{ID: uuid.NewString()}
		job, err := s.Queue.InsertTx(ctx, tx, queue.PreparationArgs{ID: result.ID}, &river.InsertOpts{Queue: queue.Name(s.deployment())})
		if err != nil {
			return result, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO harbor_preparations(id,deployment,plan_sha256,draft,river_job_id) VALUES($1,$2,$3,$4,$5)`, result.ID, s.deployment(), in.PlanSHA, in.Draft, job.Job.ID)
		return result, err
	})
}

func (s *Service) Preparation(ctx context.Context, id string) (PreparationView, error) {
	var out PreparationView
	if !domain.ValidID(id) {
		return out, problem(422, "invalid_id", "invalid preparation id")
	}
	err := s.Pool.QueryRow(ctx, `SELECT j.id,j.plan_sha256,j.state,j.reason,p.plan->'selection',jsonb_array_length(p.plan->'selection'->'case_ids'),
        (SELECT count(*) FROM harbor_preparation_items i WHERE (i.deployment,i.plan_sha256)=(j.deployment,j.plan_sha256)),
        coalesce(j.dataset_id::text,''),coalesce(j.experiment_id::text,''),j.updated_at,
        (SELECT jsonb_agg(jsonb_build_object('case_id',member,'verified',i.case_id IS NOT NULL,
          'downloaded_task_bytes',i.result->'downloaded_task_bytes') ORDER BY ord)
         FROM jsonb_array_elements_text(p.plan->'selection'->'case_ids') WITH ORDINALITY selected(member,ord)
         LEFT JOIN harbor_preparation_items i ON (i.deployment,i.plan_sha256,i.case_id)=(j.deployment,j.plan_sha256,member))
        FROM harbor_preparations j JOIN harbor_plans p ON (p.deployment,p.sha256)=(j.deployment,j.plan_sha256) WHERE j.id=$1 AND j.deployment=$2`, id, s.deployment()).
		Scan(&out.ID, &out.PlanSHA, &out.State, &out.Reason, &out.Selection, &out.Total, &out.Completed, &out.DatasetID, &out.ExperimentID, &out.UpdatedAt, &out.Items)
	return out, translate(err)
}

func (s *Service) CancelPreparation(ctx context.Context, id string) (PreparationView, error) {
	if !domain.ValidID(id) {
		return PreparationView{}, problem(422, "invalid_id", "invalid preparation id")
	}
	_, err := s.Pool.Exec(ctx, `UPDATE harbor_preparations SET state='cancelled',updated_at=now() WHERE id=$1 AND deployment=$2 AND state IN ('queued','running')`, id, s.deployment())
	if err != nil {
		return PreparationView{}, translate(err)
	}
	v, err := s.Preparation(ctx, id)
	if err == nil && v.State != "cancelled" {
		return v, problem(409, "already_finished", "准备已结束或已开始提交实验")
	}
	return v, err
}

type materializedCase struct {
	Binding    json.RawMessage `json:"binding"`
	Downloaded int64           `json:"downloaded_task_bytes"`
}

func (r materializedCase) images(a harborAgent) ([]string, error) {
	var b struct {
		Image    string `json:"image"`
		Verifier *struct {
			Image string `json:"image"`
		} `json:"verifier_binding"`
		Agents map[string]string `json:"agent_images"`
	}
	if json.Unmarshal(r.Binding, &b) != nil || !domain.ImagePattern.MatchString(b.Image) {
		return nil, problem(422, "invalid_binding", "原题镜像没有固定摘要")
	}
	out := []string{b.Image}
	if b.Verifier != nil {
		out = append(out, b.Verifier.Image)
	}
	if a.Binding != nil {
		raw, _ := domain.CanonicalJSON([]any{a.Name, a.Version, a.Binding})
		out = append(out, b.Agents[domain.SHA256(raw)])
	}
	for _, v := range out {
		if !domain.ImagePattern.MatchString(v) {
			return nil, problem(422, "invalid_binding", "安装层或 verifier 镜像没有固定摘要")
		}
	}
	return out, nil
}

func (s *Service) prepareMember(ctx context.Context, sha, member string, p harborPlan) (materializedCase, error) {
	var result materializedCase
	// Use this connection for every SQL operation while its session lock is held.
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Release()
	lock := s.deployment() + "/" + sha + "/" + member
	var claimed bool
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1,0))`, lock).Scan(&claimed); err != nil {
		return result, err
	}
	if !claimed {
		return result, river.JobSnooze(time.Second)
	}
	defer func() {
		release, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := conn.Exec(release, `SELECT pg_advisory_unlock(hashtextextended($1,0))`, lock); err != nil {
			_ = conn.Conn().Close(release)
		}
	}()
	err = conn.QueryRow(ctx, `SELECT result FROM harbor_preparation_items WHERE deployment=$1 AND plan_sha256=$2 AND case_id=$3`, s.deployment(), sha, member).Scan(&result)
	if err == nil {
		// A DB checkpoint alone cannot attest that the physical cache survived.
		single := p
		single.Selection.CaseIDs = []string{member}
		single.Items = nil
		for _, item := range p.Items {
			if item.Case == member {
				single.Items = append(single.Items, item)
			}
		}
		now, err := s.inspectPlan(ctx, single)
		if err != nil {
			return result, err
		}
		if !slices.ContainsFunc(now.Items, func(i HarborResource) bool { return i.State != "cached" }) {
			return result, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	if err = s.HarborBridge(ctx, map[string]any{"action": "materialize", "case_id": member, "plan": p}, &result); err != nil {
		return result, err
	}
	if len(result.Binding) == 0 || result.Downloaded < 0 {
		return result, problem(422, "invalid_binding", "Harbor 未返回可校验的资源绑定")
	}
	_, err = conn.Exec(ctx, `INSERT INTO harbor_preparation_items(deployment,plan_sha256,case_id,result) VALUES($1,$2,$3,$4) ON CONFLICT(deployment,plan_sha256,case_id) DO UPDATE SET result=excluded.result`, s.deployment(), sha, member, result)
	return result, err
}

func (s *Service) ExecutePreparation(ctx context.Context, id string, last bool) error {
	err := s.runPreparation(ctx, id)
	if err == nil || ctx.Err() != nil {
		// River can still retry an interruption. Once the queue job ends, the
		// reconciler owns recovery, including any already committed experiment.
		return err
	}
	var snooze *river.JobSnoozeError
	if errors.As(err, &snooze) {
		return err
	}
	var app *Error
	permanent := errors.As(err, &app) && app.Status < 500
	if !permanent && !last {
		return err
	}
	reason := "worker_unavailable"
	if app != nil {
		reason = app.Code + ": " + app.Message
	}
	tag, saveErr := s.Pool.Exec(ctx, `UPDATE harbor_preparations SET state='failed',reason=$3,updated_at=now()
        WHERE id=$1 AND deployment=$2 AND (state IN ('queued','running') OR $4 AND state='starting')`, id, s.deployment(), reason, permanent)
	if saveErr == nil && tag.RowsAffected() == 0 && !permanent {
		return err
	}
	return saveErr
}

// A queue job can be discarded or pruned without calling the worker again.
// For a start that committed before the worker exited, recover the existing
// experiment via the same idempotency record used by the normal retry path.
func (s *Service) ReconcilePreparations(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT p.id, coalesce(j.state::text,'missing'), coalesce(p.dataset_id::text,''), p.state='starting'
        FROM harbor_preparations p
        LEFT JOIN river_job j ON j.id=p.river_job_id
        WHERE p.deployment=$1 AND p.state IN ('queued','running','starting')
          AND (j.id IS NULL OR j.state IN ('cancelled','completed','discarded'))
        ORDER BY p.id LIMIT 100 FOR UPDATE OF p SKIP LOCKED`, s.deployment())
		if err != nil {
			return err
		}
		type abandoned struct {
			ID, QueueState, Dataset string
			Starting                bool
		}
		items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[abandoned])
		if err != nil {
			return err
		}
		for _, item := range items {
			state, reason, experimentID := "failed", "preparation_queue_"+item.QueueState, ""
			if item.Starting && item.Dataset != "" {
				experimentID, err = s.preparedExperiment(ctx, tx, item.ID, item.Dataset)
				if err != nil {
					return err
				}
				if experimentID != "" {
					state, reason = "ready", ""
				}
			}
			if _, err = tx.Exec(ctx, `UPDATE harbor_preparations SET state=$2,reason=$3,experiment_id=NULLIF($4,'')::uuid,updated_at=now() WHERE id=$1`, item.ID, state, reason, experimentID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) preparedExperiment(ctx context.Context, tx pgx.Tx, id, datasetID string) (string, error) {
	record, err := store.New(tx).Idempotency(ctx, experimentCreateOperation+s.deployment(), preparationExperimentKey+id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var p harborPlan
	var draft *PreparationDraft
	err = tx.QueryRow(ctx, `SELECT p.plan,j.draft FROM harbor_preparations j JOIN harbor_plans p ON (p.deployment,p.sha256)=(j.deployment,j.plan_sha256) WHERE j.id=$1`, id).Scan(&p, &draft)
	if err != nil || draft == nil {
		return "", err
	}
	input, err := normalizeExperiment(p.experiment(datasetID, *draft))
	if err != nil {
		return "", nil
	}
	raw, err := domain.CanonicalJSON(input)
	if err != nil {
		return "", err
	}
	created, err := replay[ExperimentCreated](record, domain.SHA256(raw))
	if err != nil || !domain.ValidID(created.Body.ExperimentID) {
		return "", nil
	}
	return created.Body.ExperimentID, nil
}

func (s *Service) runPreparation(ctx context.Context, id string) error {
	row, err := s.Preparation(ctx, id)
	if err != nil {
		return err
	}
	if !domain.OneOf(row.State, "queued", "running", "starting") {
		return nil
	}
	p, err := s.frozenHarborPlan(ctx, row.PlanSHA)
	if err != nil {
		return err
	}
	var draft *PreparationDraft
	if err = s.Pool.QueryRow(ctx, `SELECT draft FROM harbor_preparations WHERE id=$1`, id).Scan(&draft); err != nil {
		return err
	}
	if row.State != "starting" {
		if _, err = s.inspectPlan(ctx, p); err != nil {
			return err
		}
		results := map[string]materializedCase{}
		for _, member := range p.Selection.CaseIDs {
			tag, err := s.Pool.Exec(ctx, `UPDATE harbor_preparations SET state='running',updated_at=now() WHERE id=$1 AND state IN ('running','queued')`, id)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			r, err := s.prepareMember(ctx, row.PlanSHA, member, p)
			if err != nil {
				return err
			}
			results[member] = r
		}
		input := map[string]any{"action": "register", "plan": p, "results": results}
		if p.Selection.Source == "registered" {
			d, err := store.New(s.Pool).DatasetV2(ctx, p.Selection.Name)
			if err != nil {
				return err
			}
			input["dataset"] = domain.DatasetRegistration{Manifest: d.Manifest, SourceSHA256: d.SourceSHA256, Role: d.Role}
		}
		var r struct {
			DatasetID string                      `json:"dataset_id"`
			Catalog   *domain.CatalogRegistration `json:"catalog"`
		}
		if err = s.HarborBridge(ctx, input, &r); err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			var state string
			if err := tx.QueryRow(ctx, `SELECT state FROM harbor_preparations WHERE id=$1 FOR UPDATE`, id).Scan(&state); err != nil {
				return err
			}
			if state != "running" {
				return nil
			}
			if r.Catalog != nil {
				if len(r.Catalog.Datasets) != 1 || len(r.Catalog.Profiles) != 0 {
					return problem(422, "invalid_catalog", "无效的题集登记结果")
				}
				if _, err := store.New(tx).ImportCatalog(ctx, *r.Catalog); err != nil {
					return err
				}
				d := r.Catalog.Datasets[0]
				if err := tx.QueryRow(ctx, `SELECT id FROM dataset_versions WHERE name=$1 AND version=$2`, d.Manifest.SuiteID, d.Manifest.Revision).Scan(&r.DatasetID); err != nil {
					return err
				}
			} else if p.Selection.Source != "registered" || r.DatasetID != p.Selection.Name {
				return problem(422, "invalid_catalog", "题集绑定校验失败")
			}
			row.DatasetID = r.DatasetID
			for _, member := range p.Selection.CaseIDs {
				for _, agent := range p.Agents {
					images, err := results[member].images(agent)
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `INSERT INTO harbor_member_bindings(deployment,dataset_id,case_id,profile_id,plan_sha256,images) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(deployment,dataset_id,case_id,profile_id) DO UPDATE SET plan_sha256=excluded.plan_sha256,images=excluded.images,verified_at=now()`, s.deployment(), r.DatasetID, member, agent.ID, row.PlanSHA, images); err != nil {
						return err
					}
					if err := store.New(tx).PutMemberHealth(ctx, s.deployment(), store.MemberKey{r.DatasetID, agent.ID, member}, true); err != nil {
						return err
					}
				}
			}
			if p.Selection.Source != "registered" {
				metrics := p.Metrics
				if len(metrics) == 0 {
					metrics = json.RawMessage("[]")
				}
				if _, err := tx.Exec(ctx, `INSERT INTO harbor_dataset_sources(dataset_id,source,name,upstream_version,revision,metrics,harbor_version) VALUES($1,$2,$3,$4,$5,$6,'0.25.0') ON CONFLICT DO NOTHING`, r.DatasetID, p.Selection.Source, p.Selection.Name, p.Selection.Version, p.Revision, metrics); err != nil {
					return err
				}
			} else if r.DatasetID != p.Selection.Name {
				if _, err := tx.Exec(ctx, `INSERT INTO harbor_dataset_sources SELECT $1,source,name,upstream_version,revision,metrics,harbor_version FROM harbor_dataset_sources WHERE dataset_id=$2 ON CONFLICT DO NOTHING`, r.DatasetID, p.Selection.Name); err != nil {
					return err
				}
			}
			state = "ready"
			if draft != nil {
				state = "starting"
			}
			_, err := tx.Exec(ctx, `UPDATE harbor_preparations SET dataset_id=$2,state=$3,updated_at=now() WHERE id=$1`, id, r.DatasetID, state)
			return err
		})
		if err != nil {
			return err
		}
		if row.DatasetID == "" {
			return nil
		} // Cancellation won the row lock.
	}
	if draft == nil {
		return nil
	}
	created, err := s.CreateExperiment(ctx, preparationExperimentKey+id, p.experiment(row.DatasetID, *draft))
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `UPDATE harbor_preparations SET experiment_id=$2,state='ready',updated_at=now() WHERE id=$1 AND state='starting'`, id, created.Body.ExperimentID)
	return err
}
