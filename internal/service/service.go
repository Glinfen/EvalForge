package service

import (
	"errors"
	"net/http"

	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

type Service struct {
	Pool                                             *pgxpool.Pool
	Queue                                            *river.Client[pgx.Tx]
	Runner                                           runner.Runner
	Harbor                                           runner.LifecycleV2
	Admission                                        *runner.Admission
	RealRunsEnabled                                  bool
	DeploymentID                                     string
	DataRoot                                         string
	AcceptanceMode                                   bool
	AcceptanceManifest                               *domain.AcceptancePlan
	AcceptanceManifestSHA256                         string
	V2SubmissionsDisabled                            bool
	MeterURL, meterKey                               string
	HarborImage                                      string
	HarborToolsImage                                 string
	HarborBridge                                     HarborBridge
	AssistantImage, AssistantProfileID, HostDataRoot string
	MeterProvider, MeterAccount                      string
	AssistantCLI                                     runner.Commander
	AdapterSourceRoot, AdapterDataset, AdapterCase   string
}

func New(c config.Config, pool *pgxpool.Pool) *Service {
	return &Service{
		Pool: pool, DataRoot: c.DataRoot, DeploymentID: c.DeploymentID, MeterURL: c.MeterURL, meterKey: c.APIToken, HarborImage: c.HarborImage, HarborToolsImage: c.HarborToolsImage,
		AdapterSourceRoot: c.AdapterSourceRoot, AdapterDataset: c.AdapterDataset, AdapterCase: c.AdapterCase,
		HarborBridge:   remoteHarborBridge(c.HarborWorkerURL, c.APIToken),
		AssistantImage: c.AssistantImage, AssistantProfileID: c.AssistantProfileID, HostDataRoot: c.DockerDataRoot, AssistantCLI: runner.DockerCLI{}, MeterProvider: c.MeterProvider, MeterAccount: c.MeterAccount,
		RealRunsEnabled: c.RealRunsEnabled, V2SubmissionsDisabled: !c.V2SubmissionsEnabled,
		AcceptanceMode: c.AcceptanceMode, AcceptanceManifest: c.AcceptanceManifest,
		AcceptanceManifestSHA256: c.AcceptanceManifestSHA256,
	}
}

func (s *Service) deployment() string {
	if s.DeploymentID == "" {
		return "mvp"
	}
	return s.DeploymentID
}

type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string                       { return e.Message }
func problem(status int, code, message string) error { return &Error{status, code, message} }
func translate(err error) error {
	if err == nil {
		return nil
	}
	var app *Error
	if errors.As(err, &app) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return problem(http.StatusNotFound, "not_found", "resource not found")
	}
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrState) {
		return problem(http.StatusConflict, "active_attempt", "task already has an active attempt or its state changed")
	}
	return problem(http.StatusServiceUnavailable, "dependency_unavailable", "database or queue is unavailable")
}
func normalizeID(value string) (string, error) {
	id, err := uuid.Parse(value)
	if err != nil {
		return "", problem(422, "invalid_id", "invalid UUID")
	}
	return id.String(), nil
}
