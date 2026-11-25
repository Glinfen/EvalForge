package config

import (
	"agentcontrolplane/internal/domain"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type Config struct {
	Environment                                    string
	DatabaseURL                                    string
	APIToken                                       string
	DataRoot                                       string
	DockerDataRoot                                 string
	DeploymentID                                   string
	CredentialAllowlist                            string
	RunnerImage                                    string
	WorkerConcurrency                              int
	RealRunsEnabled                                bool
	ListenAddr                                     string
	AcceptanceMode                                 bool
	AcceptanceManifest                             *domain.AcceptancePlan
	AcceptanceManifestSHA256                       string
	MinFreeDiskBytes                               uint64
	MetricsAddr                                    string
	V2SubmissionsEnabled                           bool
	ExecutionCapacity                              int
	GradeCapacity                                  int
	MeterURL                                       string
	HarborImage                                    string
	HarborToolsImage                               string
	HarborWorkerURL                                string
	AssistantImage, AssistantProfileID             string
	AdapterSourceRoot, AdapterDataset, AdapterCase string
	MeterProvider, MeterAccount                    string
}

var ImageID = regexp.MustCompile(`^(sha256:[0-9a-f]{64}|[^\s]+@sha256:[0-9a-f]{64})$`)
var DeploymentID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

func Load(role string) (Config, error) {
	c := Config{Environment: env("ACP_ENV", "production"), DatabaseURL: os.Getenv("ACP_DATABASE_URL"),
		APIToken: os.Getenv("ACP_API_TOKEN"), DataRoot: os.Getenv("ACP_DATA_ROOT"),
		RunnerImage: os.Getenv("ACP_RUNNER_IMAGE"), ListenAddr: env("ACP_LISTEN_ADDR", "127.0.0.1:8080")}
	c.DeploymentID = env("ACP_DEPLOYMENT_ID", "mvp")
	c.HarborImage = os.Getenv("ACP_HARBOR_EXECUTOR_IMAGE")
	c.AssistantImage, c.AssistantProfileID = os.Getenv("ACP_ASSISTANT_IMAGE"), os.Getenv("ACP_ASSISTANT_PROFILE_ID")
	c.MeterProvider, c.MeterAccount = env("ACP_METER_PROVIDER", "deepseek"), env("ACP_METER_CREDENTIAL_REF", "DEEPSEEK_API_KEY")
	if (c.AssistantImage != "" || c.AssistantProfileID != "") && (!ImageID.MatchString(c.AssistantImage) || !domain.ValidID(c.AssistantProfileID)) {
		return Config{}, errors.New("configure both an immutable ACP_ASSISTANT_IMAGE and a registered ACP_ASSISTANT_PROFILE_ID")
	}
	c.AdapterSourceRoot = os.Getenv("ACP_ADAPTER_SOURCE_ROOT")
	if c.AdapterSourceRoot != "" && !filepath.IsAbs(c.AdapterSourceRoot) {
		return Config{}, errors.New("ACP_ADAPTER_SOURCE_ROOT must be absolute")
	}
	if c.AdapterSourceRoot == "" && c.DataRoot != "" {
		c.AdapterSourceRoot = filepath.Join(c.DataRoot, c.DeploymentID, "adapter-sources")
	}
	c.AdapterDataset, c.AdapterCase = os.Getenv("ACP_ADAPTER_VERIFY_DATASET_ID"), os.Getenv("ACP_ADAPTER_VERIFY_CASE_ID")
	if (c.AdapterDataset != "" || c.AdapterCase != "") && (!domain.ValidID(c.AdapterDataset) || !domain.CatalogName.MatchString(c.AdapterCase)) {
		return Config{}, errors.New("configure a valid adapter verification dataset and case together")
	}
	c.HarborToolsImage = os.Getenv("ACP_HARBOR_TOOLS_IMAGE")
	c.HarborWorkerURL = env("ACP_HARBOR_WORKER_URL", "http://worker:8082")
	if c.HarborToolsImage != "" && !ImageID.MatchString(c.HarborToolsImage) {
		return Config{}, errors.New("ACP_HARBOR_TOOLS_IMAGE must be immutable")
	}
	if c.HarborImage != "" && !ImageID.MatchString(c.HarborImage) {
		return Config{}, errors.New("ACP_HARBOR_EXECUTOR_IMAGE must be a fixed image ID or digest")
	}
	c.MeterURL = env("ACP_METER_PUBLIC_URL", "https://172.17.0.1:18081")
	c.DockerDataRoot = env("ACP_DOCKER_DATA_ROOT", c.DataRoot)
	c.CredentialAllowlist = env("ACP_RUNNER_CREDENTIAL_ENVS", "")
	c.MetricsAddr = env("ACP_METRICS_ADDR", "")
	var err error
	c.WorkerConcurrency, err = strconv.Atoi(env("ACP_WORKER_CONCURRENCY", "2"))
	if err != nil {
		return Config{}, errors.New("ACP_WORKER_CONCURRENCY must be an integer")
	}
	c.ExecutionCapacity, err = strconv.Atoi(env("ACP_EXECUTION_CAPACITY", strconv.Itoa(c.WorkerConcurrency)))
	if err != nil || c.ExecutionCapacity < 1 || c.ExecutionCapacity > 64 {
		return Config{}, errors.New("ACP_EXECUTION_CAPACITY must be between 1 and 64")
	}
	c.GradeCapacity, err = strconv.Atoi(env("ACP_GRADE_CAPACITY", strconv.Itoa(c.ExecutionCapacity)))
	if err != nil || c.GradeCapacity < 1 || c.GradeCapacity > c.ExecutionCapacity {
		return Config{}, errors.New("ACP_GRADE_CAPACITY must be positive and no greater than shared execution capacity")
	}
	c.V2SubmissionsEnabled, err = strconv.ParseBool(env("ACP_V2_SUBMISSIONS_ENABLED", "false"))
	if err != nil {
		return Config{}, errors.New("ACP_V2_SUBMISSIONS_ENABLED must be a boolean")
	}
	if c.MetricsAddr != "" {
		host, port, parseErr := net.SplitHostPort(c.MetricsAddr)
		n, numErr := strconv.Atoi(port)
		if parseErr != nil || numErr != nil || net.ParseIP(host) == nil || n < 1024 || n > 65535 {
			return Config{}, errors.New("ACP_METRICS_ADDR must be an explicit IP and unprivileged port")
		}
	}
	c.RealRunsEnabled, err = strconv.ParseBool(env("ACP_REAL_RUNS_ENABLED", "false"))
	if err != nil {
		return Config{}, errors.New("ACP_REAL_RUNS_ENABLED must be a boolean")
	}
	c.AcceptanceMode, err = strconv.ParseBool(env("ACP_ACCEPTANCE_MODE", "false"))
	if err != nil {
		return Config{}, errors.New("ACP_ACCEPTANCE_MODE must be a boolean")
	}
	c.MinFreeDiskBytes, err = strconv.ParseUint(env("ACP_MIN_FREE_DISK_BYTES", "1073741824"), 10, 64)
	if err != nil || c.MinFreeDiskBytes == 0 {
		return Config{}, errors.New("ACP_MIN_FREE_DISK_BYTES must be positive")
	}
	if c.AcceptanceMode && (role == "api" || role == "worker") {
		c.AcceptanceManifest, c.AcceptanceManifestSHA256, err = loadAcceptance(env("ACP_ACCEPTANCE_MANIFEST", ""))
		if err != nil {
			return Config{}, err
		}
	}
	return c, c.Validate(role)
}

func (c Config) Validate(role string) error {
	if c.Environment != "production" && c.Environment != "development" && c.Environment != "test" {
		return errors.New("ACP_ENV must be production, development or test")
	}
	if c.DatabaseURL == "" {
		return errors.New("ACP_DATABASE_URL is required")
	}
	if c.WorkerConcurrency < 1 || c.WorkerConcurrency > 64 {
		return errors.New("ACP_WORKER_CONCURRENCY must be between 1 and 64")
	}
	if role == "migrate" {
		return nil
	}
	if role == "seed-v2" {
		return nil
	}
	if role == "seed" {
		if !ImageID.MatchString(c.RunnerImage) {
			return errors.New("ACP_RUNNER_IMAGE must be a fixed image ID or digest")
		}
		return nil
	}
	if role != "api" && role != "worker" {
		return errors.New("unknown process role")
	}
	if !DeploymentID.MatchString(c.DeploymentID) {
		return errors.New("ACP_DEPLOYMENT_ID must be a stable lowercase deployment identifier")
	}
	if c.AcceptanceMode && (!c.RealRunsEnabled || !strings.HasPrefix(c.DeploymentID, "acceptance-") || c.AcceptanceManifest == nil || c.AcceptanceManifest.DeploymentID != c.DeploymentID) {
		return errors.New("acceptance mode requires real runs, an isolated acceptance deployment and its fixed manifest")
	}
	if c.Environment == "production" && (c.APIToken == "" || c.APIToken == "CHANGE_ME") {
		return errors.New("ACP_API_TOKEN is required in production")
	}
	if !filepath.IsAbs(c.DataRoot) {
		return errors.New("ACP_DATA_ROOT must be an existing absolute directory")
	}
	info, err := os.Stat(c.DataRoot)
	if err != nil || !info.IsDir() {
		return errors.New("ACP_DATA_ROOT is not an accessible directory")
	}
	dir, err := os.Open(c.DataRoot)
	if err != nil {
		return errors.New("ACP_DATA_ROOT is not readable")
	}
	dir.Close()
	if role == "api" {
		if _, _, err := net.SplitHostPort(c.ListenAddr); err != nil {
			return errors.New("ACP_LISTEN_ADDR must contain host:port")
		}
	}
	if role == "worker" {
		if !ImageID.MatchString(c.RunnerImage) {
			return errors.New("ACP_RUNNER_IMAGE must be a fixed image ID or digest")
		}
		probe, err := os.CreateTemp(c.DataRoot, ".acp-write-check-*")
		if err != nil {
			return errors.New("ACP_DATA_ROOT is not writable by Worker")
		}
		probe.Close()
		if err := os.Remove(probe.Name()); err != nil {
			return fmt.Errorf("ACP_DATA_ROOT write-check cleanup failed")
		}
	}
	return nil
}

func loadAcceptance(path string) (*domain.AcceptancePlan, string, error) {
	failure := errors.New("invalid or unavailable acceptance manifest")
	if !filepath.IsAbs(path) {
		return nil, "", failure
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", failure
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, domain.MaxProtocolBytes+1))
	if err != nil {
		return nil, "", failure
	}
	var plan domain.AcceptancePlan
	if domain.DecodeStrict(raw, &plan) != nil || plan.SchemaVersion != domain.ProtocolV2 || !domain.ValidID(plan.DatasetVersionID) || !domain.SHA256Pattern.MatchString(plan.ManifestSHA256) || len(plan.Profiles) < 1 || len(plan.Profiles) > 2 || len(plan.CaseIDs) < 1 || len(plan.CaseIDs) > 50 {
		return nil, "", failure
	}
	repeats := plan.PlannedRepeats()
	if !domain.ValidRepeatCount(repeats) || repeats*len(plan.CaseIDs)*len(plan.Profiles) > domain.MaxExperimentSamples {
		return nil, "", failure
	}
	seen := map[string]bool{}
	for _, p := range plan.Profiles {
		if !domain.ValidID(p.ID) || !domain.SHA256Pattern.MatchString(p.ConfigSHA256) || seen[p.ID] {
			return nil, "", failure
		}
		seen[p.ID] = true
	}
	seen = map[string]bool{}
	for _, id := range plan.CaseIDs {
		if id == "" || seen[id] {
			return nil, "", failure
		}
		seen[id] = true
	}
	canonical, err := domain.CanonicalJSON(plan)
	if err != nil {
		return nil, "", failure
	}
	return &plan, domain.SHA256(canonical), nil
}

func env(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}
