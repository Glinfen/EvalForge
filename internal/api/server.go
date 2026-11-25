package api

import (
	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/evaluation"
	"agentcontrolplane/internal/store"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"agentcontrolplane/internal/service"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humagin"
	"github.com/gin-gonic/gin"
)

type Backend interface {
	StartAdapterSmoke(context.Context, string, string, service.CandidateSmokeInput) (service.AcceptedResponse[service.AnalysisAccepted], error)
	AdapterCandidate(context.Context, string) (service.AdapterCandidate, error)
	PublishAdapter(context.Context, string, service.CandidatePublish) (service.AdapterCandidate, error)
	CreateAnalysis(context.Context, string, service.AnalysisInput) (service.AcceptedResponse[service.AnalysisAccepted], error)
	Analysis(context.Context, string) (service.AnalysisRun, error)
	AttemptScore(context.Context, string, string) (domain.Score, error)
	AnalysisHistory(context.Context, string) (service.AnalysisHistory, error)
	AnalysisReadiness(context.Context) (service.AnalysisReadiness, error)
	CancelAnalysis(context.Context, string) (service.AnalysisRun, error)
	AnalysisUsage(context.Context, string, time.Time, int, int) (store.UsagePage, error)
	HarborMembers(context.Context, service.HarborDatasetRef) (service.HarborMembers, error)
	AttemptUsage(context.Context, string, time.Time, int, int) (store.UsagePage, error)
	PublishRegression(context.Context, string, service.RegressionInput) (service.RegressionResponse, error)
	AssessmentExport(context.Context, string, string) (service.ReportFile, error)
	ReportHistory(context.Context, string, service.PageInput) (service.ReportPage, error)
	CreateBadCase(context.Context, string, service.BadCaseInput) (service.BadCaseCreatedResponse, error)
	ReviseBadCase(context.Context, string, string, service.BadCasePatch) (service.BadCaseCreatedResponse, error)
	BadCase(context.Context, string, string) (service.BadCaseView, error)
	BadCases(context.Context, service.BadCaseQuery) (service.BadCasePage, error)
	BadCaseRevisions(context.Context, string, service.PageInput) (service.BadCaseRevisionPage, error)
	ExportBadCase(context.Context, string, string) (service.BadCaseExport, error)
	CreateAssessment(context.Context, string, service.AssessmentInput) (service.AssessmentCreatedResponse, error)
	Assessment(context.Context, string) (evaluation.AssessmentReport, error)
	ProvisionalAssessment(context.Context, string) (evaluation.AssessmentReport, error)
	Submit(context.Context, string, service.SubmitInput) (service.CreatedResponse, error)
	Retry(context.Context, string, string) (service.CreatedResponse, error)
	Cancel(context.Context, string) (service.CancelResponse, error)
	Tasks(context.Context, service.PageInput) (service.TaskPage, error)
	Task(context.Context, string) (service.TaskView, error)
	Attempt(context.Context, string) (service.AttemptView, error)
	Datasets(context.Context) ([]service.DatasetView, error)
	Dataset(context.Context, string) (service.DatasetView, error)
	Profiles(context.Context) ([]service.ProfileView, error)
	CatalogV2(context.Context) (service.CatalogView, error)
	HarborCatalog(context.Context, string, string, int, int) (service.HarborCatalogPage, error)
	PreviewHarbor(context.Context, service.HarborSelection) (service.HarborPreview, error)
	ConfirmPreparation(context.Context, string, service.PreparationConfirm) (service.PreparationResponse, error)
	Preparation(context.Context, string) (service.PreparationView, error)
	CancelPreparation(context.Context, string) (service.PreparationView, error)
	Preflight(context.Context, service.PreflightInput) (service.PreflightView, error)
	CreateExperiment(context.Context, string, service.ExperimentInput) (service.ExperimentCreatedResponse, error)
	Experiments(context.Context, service.PageInput) (service.ExperimentPage, error)
	Experiment(context.Context, string) (service.ExperimentView, error)
	ExperimentSamples(context.Context, string, service.PageInput) (service.SamplePage, error)
	AttemptV2(context.Context, string) (service.AttemptV2View, error)
	RetrySample(context.Context, string, string) (service.SampleCreatedResponse, error)
	CancelV2(context.Context, string) (service.CancelV2Response, error)
	CreateBatch(context.Context, string, service.BatchInput) (service.BatchCreatedResponse, error)
	Batch(context.Context, string) (service.BatchView, error)
	CompareBatches(context.Context, string, string) (service.BatchComparison, error)
	Artifact(context.Context, string, string) (artifacts.File, error)
	ArtifactV2(context.Context, string) (artifacts.Download, error)
	TraceEvents(context.Context, string, int64, int) (domain.TracePage, error)
	TraceRevisions(context.Context, string, string) ([]domain.ListedTraceRevision, error)
	TraceNodes(context.Context, string, service.NodeQuery) (domain.TraceNodePage, error)
	TraceNode(context.Context, string, string) (domain.TraceNode, error)
	CreateGrade(context.Context, string, string, service.GradeInput) (service.GradeCreatedResponse, error)
	Grade(context.Context, string, string, int) (service.GradeView, error)
	Grades(context.Context, string, string, int) (service.GradePage, error)
	GradeEvaluators(context.Context) ([]domain.EvaluatorRevision, error)
}
type Server struct {
	Handler http.Handler
	API     huma.API
}

func NewServer(token string, backend Backend, ready func(context.Context) error) (*Server, error) {
	if token == "" || token == "CHANGE_ME" {
		return nil, errors.New("ACP_API_TOKEN must be configured")
	}
	router := gin.New()
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		slog.Error("API panic recovered")
		writeProblem(c, newProblem(500, "internal_error", "internal server error"))
	}))
	router.Use(businessMiddleware(token))
	router.NoRoute(func(c *gin.Context) { writeProblem(c, newProblem(404, "not_found", "route not found")) })
	app := humagin.New(router, docsConfig())
	registerHealth(app, ready)
	registerCatalog(app, backend)
	registerCatalogV2(app, backend)
	registerPreparations(app, backend)
	registerExperiments(app, backend)
	registerSettings(router)
	registerTasks(app, backend)
	registerBatches(app, backend)
	registerComparison(app, backend)
	registerArtifacts(app, backend)
	registerTraces(app, backend)
	registerEvaluations(app, backend)
	registerAssessments(app, backend)
	registerAnalysis(app, backend)
	registerBadCases(app, backend, token)
	registerRegressionSets(app, backend, token)
	registerReports(app, backend)
	// One run preserves the single-run contract. A repeat study starts at three.
	for _, name := range []string{"PreflightInput", "ExperimentInput", "ExperimentPlan"} {
		count := app.OpenAPI().Components.Schemas.Map()[name].Properties["repeat_count"]
		count.Not = &huma.Schema{Type: huma.TypeInteger, Enum: []any{2}}
		count.Not.PrecomputeMessages()
	}
	// Huma does not infer nullable object references from Go pointers. These
	// response fields are explicitly null when there is no comparison/target.
	for _, field := range [][2]string{{"AssessmentReport", "comparison"}, {"FixedReport", "comparison"}, {"Score", "target_ref"}} {
		schema := app.OpenAPI().Components.Schemas.Map()[field[0]]
		original := schema.Properties[field[1]]
		schema.Properties[field[1]] = &huma.Schema{AnyOf: []*huma.Schema{original, {Type: "null"}}}
	}
	return &Server{Handler: router, API: app}, nil
}

func operation(method, path, id string, status int) huma.Operation {
	return huma.Operation{OperationID: id, Method: method, Path: "/api/v1" + path, DefaultStatus: status, MaxBodyBytes: MaxBodyBytes,
		Security: []map[string][]string{{"bearer": {}}}, Errors: []int{400, 401, 404, 409, 413, 422, 503}}
}
