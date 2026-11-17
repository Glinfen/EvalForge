package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type RegressionInput struct {
	BadCaseID            string `json:"bad_case_id" format:"uuid"`
	BadCaseRevisionID    string `json:"bad_case_revision_id" format:"uuid"`
	Name                 string `json:"name,omitempty" maxLength:"128" doc:"New set name. For a revision, supply parent_dataset_version_id instead."`
	ParentID             string `json:"parent_dataset_version_id,omitempty" format:"uuid"`
	Selection            string `json:"selection" enum:"original,registered"`
	TaskDatasetVersionID string `json:"task_dataset_version_id,omitempty" format:"uuid"`
	TaskCaseID           string `json:"task_case_id,omitempty" maxLength:"128"`
	ExpectedBehavior     string `json:"expected_behavior" minLength:"1" maxLength:"4000"`
	Reviewed             bool   `json:"reviewed" doc:"Reviewer confirmed executable input, environment, expected behavior and verifier."`
}

type RegressionPublished struct {
	DatasetVersionID string   `json:"dataset_version_id"`
	Name             string   `json:"name"`
	Revision         string   `json:"revision"`
	CaseIDs          []string `json:"case_ids"`
}
type RegressionResponse = AcceptedResponse[RegressionPublished]

func (s *Service) PublishRegression(ctx context.Context, key string, in RegressionInput) (RegressionResponse, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.ExpectedBehavior = strings.TrimSpace(in.ExpectedBehavior)
	if !in.Reviewed || !domain.ValidID(in.BadCaseID) || !domain.ValidID(in.BadCaseRevisionID) || in.ExpectedBehavior == "" || !badCaseNotesValid(in.ExpectedBehavior) {
		return RegressionResponse{}, problem(422, "review_required", "请确认案例版本并填写已核对的预期行为。")
	}
	if in.ParentID == "" && !domain.CatalogName.MatchString(in.Name) || in.ParentID != "" && (!domain.ValidID(in.ParentID) || in.Name != "") {
		return RegressionResponse{}, problem(422, "invalid_input", "请选择上一个回归集版本或填写新题集标识。")
	}
	switch in.Selection {
	case "original":
		if in.TaskDatasetVersionID != "" || in.TaskCaseID != "" {
			return RegressionResponse{}, problem(422, "invalid_input", "引用原题时，执行输入取自案例来源。")
		}
	case "registered":
		if !domain.ValidID(in.TaskDatasetVersionID) || !domain.CatalogName.MatchString(in.TaskCaseID) {
			return RegressionResponse{}, problem(422, "invalid_input", "请选择已登记的可执行题目。")
		}
	default:
		return RegressionResponse{}, problem(422, "invalid_input", "未知的题目来源。")
	}
	return idempotent(s, ctx, "POST /api/v2/regression-sets", key, in, func(tx pgx.Tx) (RegressionPublished, error) {
		st := store.New(tx)
		c, err := st.BadCase(ctx, in.BadCaseID, true)
		if err != nil {
			return RegressionPublished{}, err
		}
		if stringID(c.CurrentRevisionID) != in.BadCaseRevisionID {
			return RegressionPublished{}, problem(409, "revision_conflict", "案例已修订，请重新核对当前版本。")
		}
		r, err := st.BadCaseRevision(ctx, c.ID, in.BadCaseRevisionID)
		if err != nil {
			return RegressionPublished{}, err
		}
		if !domain.OneOf(badCaseAnnotation(r).Status, "triaged", "resolved") {
			return RegressionPublished{}, problem(422, "review_required", "须先将案例标注为已确认或已解决。")
		}
		source, private, err := s.badCaseSource(ctx, st, r, true)
		if err != nil {
			return RegressionPublished{}, err
		}
		datasetID, caseID := source.DatasetVersionID, source.CaseID
		if in.Selection == "registered" {
			datasetID, caseID = in.TaskDatasetVersionID, in.TaskCaseID
		}
		origin, err := st.DatasetV2(ctx, datasetID)
		if err != nil {
			return RegressionPublished{}, err
		}
		task, err := regressionTask(ctx, st, origin, caseID)
		if err != nil {
			return RegressionPublished{}, err
		}
		m := domain.RegressionMember{CaseID: caseID, BadCaseID: c.ID, BadCaseRevisionID: r.ID, OriginalAttemptID: r.AttemptID, OriginalExperimentID: source.ExperimentID,
			TaskDatasetVersionID: origin.ID, TaskManifestSHA256: origin.ManifestSHA256, SourceSHA256: origin.SourceSHA256, Selection: in.Selection, ExpectedBehavior: badCaseNotes(in.ExpectedBehavior, private...)}
		if origin.Role == domain.RegressionRole {
			physical, ok := origin.Members[caseID]
			if !ok {
				return RegressionPublished{}, problem(422, "invalid_input", "回归成员缺少已登记的执行来源。")
			}
			m.TaskDatasetVersionID, m.TaskManifestSHA256, m.SourceSHA256 = physical.TaskDatasetVersionID, physical.TaskManifestSHA256, physical.SourceSHA256
		}
		d := domain.DatasetV2{ID: uuid.NewString(), Role: domain.RegressionRole, ParentID: in.ParentID, RegressionNumber: 1,
			Manifest: domain.ManifestV2{SchemaVersion: domain.ProtocolV2, SuiteID: in.Name}, Members: map[string]domain.RegressionMember{}}
		if in.ParentID != "" {
			parent, err := st.DatasetV2(ctx, in.ParentID)
			if err != nil {
				return RegressionPublished{}, err
			}
			if parent.Role != domain.RegressionRole {
				return RegressionPublished{}, problem(422, "invalid_parent", "只可修订已发布的开发回归集。")
			}
			d.RegressionNumber, d.Manifest.SuiteID = parent.RegressionNumber+1, parent.Manifest.SuiteID
			for _, previous := range parent.Manifest.Tasks {
				binding := parent.Members[previous.ID]
				if binding.BadCaseID == c.ID {
					continue
				}
				if previous.ID == caseID {
					return RegressionPublished{}, problem(409, "duplicate_case", "该题目标识已关联其他案例。")
				}
				d.Members[previous.ID] = binding
				d.Manifest.Tasks = append(d.Manifest.Tasks, previous)
			}
		}
		d.Manifest.Revision = fmt.Sprintf("r%d", d.RegressionNumber)
		d.Manifest.Tasks = append(d.Manifest.Tasks, task)
		slices.SortFunc(d.Manifest.Tasks, func(a, b domain.CaseV2) int { return strings.Compare(a.ID, b.ID) })
		d.Members[caseID] = m
		if err := d.Manifest.Validate(); err != nil {
			return RegressionPublished{}, problem(422, "invalid_input", "题集输入不完整。")
		}
		if err := st.PublishRegression(ctx, d); err != nil {
			if errors.Is(err, store.ErrDatasetTooLarge) {
				return RegressionPublished{}, problem(422, "dataset_too_large", "该题集清单超过 v2 协议允许的大小。")
			}
			return RegressionPublished{}, err
		}
		out := RegressionPublished{DatasetVersionID: d.ID, Name: d.Manifest.SuiteID, Revision: d.Manifest.Revision}
		for _, c := range d.Manifest.Tasks {
			out.CaseIDs = append(out.CaseIDs, c.ID)
		}
		return out, nil
	})
}

func regressionTask(ctx context.Context, st *store.Store, d domain.DatasetV2, id string) (domain.CaseV2, error) {
	evaluators, err := st.Evaluators(ctx)
	if err != nil {
		return domain.CaseV2{}, err
	}
	for _, task := range d.Manifest.Tasks {
		if task.ID != id || strings.TrimSpace(task.Instruction) == "" {
			continue
		}
		for _, e := range evaluators {
			var metrics []string
			if !e.UsesModel && e.Name+"@"+e.Revision == task.VerifierRevision && json.Unmarshal(e.Metrics, &metrics) == nil && slices.Contains(metrics, "task.pass") {
				return task, nil
			}
		}
	}
	return domain.CaseV2{}, problem(422, "invalid_executable_case", "请选择具有固定输入、环境和已登记 task.pass verifier 的题目。")
}
