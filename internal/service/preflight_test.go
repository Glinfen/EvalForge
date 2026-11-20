package service

import (
	"agentcontrolplane/internal/domain"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func catalogFixture(t *testing.T) (catalogState, PreflightInput, time.Time) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/vnext/catalog/fake.json")
	if err != nil {
		t.Fatal(err)
	}
	var c domain.CatalogRegistration
	if err = domain.DecodeStrict(raw, &c); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 7, 1, 0, 0, 0, time.UTC)
	if err = c.Validate(now); err != nil {
		t.Fatal(err)
	}
	d := domain.DatasetV2{ID: "00000000-0000-4000-8000-000000000001", Manifest: c.Datasets[0].Manifest}
	manifest, _ := domain.CanonicalJSON(d.Manifest)
	d.ManifestSHA256 = domain.SHA256(manifest)
	entry := c.Profiles[0]
	p := domain.ProfileV2{ID: "00000000-0000-4000-8000-000000000002", Name: entry.Name, Revision: entry.Revision, Config: entry.Config, SourceKind: entry.SourceKind, Enabled: true}
	config, _ := domain.CanonicalJSON(p.Config)
	p.ConfigSHA256 = domain.SHA256(config)
	data := catalogState{datasets: []domain.DatasetV2{d}, profiles: []domain.ProfileV2{p}, evaluators: c.Evaluators, preparations: map[string]*domain.Preparation{p.ID: &entry.Preparation}, readiness: map[string]*domain.Readiness{p.ID: {DeploymentID: "mvp", ProfileID: p.ID, ConfigSHA256: p.ConfigSHA256, ExecutorImage: p.Config.ExecutorImage, AdapterVersion: p.Config.Versions.Adapter, CredentialState: "configured", ResourceState: "ready", CheckedAt: now, PreparationSHA256: preparationHash(&entry.Preparation)}}}
	return data, PreflightInput{DatasetVersionID: d.ID, ProfileIDs: []string{p.ID}, CaseIDs: []string{d.Manifest.Tasks[0].ID}}, now
}
func hasIssue(v PreflightView, code string) bool {
	for _, e := range v.Errors {
		if e.Code == code {
			return true
		}
	}
	return false
}
func TestPreflightGates(t *testing.T) {
	tests := []struct {
		name, code string
		mutate     func(*catalogState, *PreflightInput, time.Time)
	}{
		{"empty_catalog", "dataset_unavailable", func(d *catalogState, _ *PreflightInput, _ time.Time) { d.datasets = nil; d.profiles = nil }},
		{"stale", "worker_stale", func(d *catalogState, _ *PreflightInput, n time.Time) {
			d.readiness[d.profiles[0].ID].CheckedAt = n.Add(-121 * time.Second)
		}},
		{"future", "worker_stale", func(d *catalogState, _ *PreflightInput, n time.Time) {
			d.readiness[d.profiles[0].ID].CheckedAt = n.Add(time.Second)
		}},
		{"unknown", "worker_unknown", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.readiness[d.profiles[0].ID].CredentialState = "unknown"
		}},
		{"unconfigured", "credentials_missing", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.readiness[d.profiles[0].ID].CredentialState = "unconfigured"
		}},
		{"no_worker", "worker_unavailable", func(d *catalogState, _ *PreflightInput, _ time.Time) { d.readiness = map[string]*domain.Readiness{} }},
		{"new_preparation", "worker_unavailable", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.readiness[d.profiles[0].ID].PreparationSHA256 = strings.Repeat("0", 64)
		}},
		{"resources", "resources_unavailable", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.readiness[d.profiles[0].ID].ResourceState = "not_ready"
		}},
		{"unsupported_version", "version_unsupported", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.profiles[0].Config.Versions.Harbor = "unknown"
		}},
		{"cost_limit", "budget_not_enforceable", func(_ *catalogState, in *PreflightInput, _ time.Time) { in.RequireCostLimit = true }},
		{"live_trace", "capability_unsupported", func(_ *catalogState, in *PreflightInput, _ time.Time) { in.RequireLiveTrace = true }},
		{"duplicates", "selection_limit", func(_ *catalogState, in *PreflightInput, _ time.Time) {
			in.ProfileIDs = append(in.ProfileIDs, in.ProfileIDs[0])
		}},
		{"wrong_case", "case_unavailable", func(_ *catalogState, in *PreflightInput, _ time.Time) { in.CaseIDs = []string{"not-in-dataset"} }},
		{"evaluator", "evaluator_unavailable", func(d *catalogState, _ *PreflightInput, _ time.Time) { d.evaluators = nil }},
		{"legacy_native_dataset", "native_dataset_upgrade_required", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			ev := &d.evaluators[0]
			ev.Name = "harbor-native-verifier"
			d.datasets[0].Manifest.Harbor = &domain.HarborInventory{}
			d.datasets[0].Manifest.Tasks[0].VerifierRevision = ev.Name + "@" + ev.Revision
		}},
		{"superseded_native_image", "native_dataset_upgrade_required", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			ev := &d.evaluators[0]
			ev.Name = "harbor-native-verifier"
			ev.Config = json.RawMessage(`{"reward_mapping":"harbor_rewards_v1"}`)
			d.datasets[0].Manifest.Harbor = &domain.HarborInventory{}
			d.datasets[0].Manifest.Tasks[0].VerifierRevision = ev.Name + "@" + ev.Revision
		}},
		{"public_native_verifier", "native_network_required", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			ev := &d.evaluators[0]
			ev.Name, ev.Network = "harbor-native-verifier", true
			ev.Config = json.RawMessage(`{"reward_mapping":"harbor_rewards_v1"}`)
			d.datasets[0].Manifest.Tasks[0].VerifierRevision = ev.Name + "@" + ev.Revision
		}},
		{"invalid_amount", "budget_invalid", func(_ *catalogState, in *PreflightInput, _ time.Time) { in.MaxTotalCostUSD = "NaN" }},
		{"prepared", "template_unverified", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.preparations[d.profiles[0].ID].State = "prepared"
		}},
		{"unattended", "unattended_unverified", func(d *catalogState, _ *PreflightInput, _ time.Time) {
			d.preparations[d.profiles[0].ID].Evidence.Unattended = false
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, in, now := catalogFixture(t)
			tc.mutate(&d, &in, now)
			out := (&Service{}).checkPreflight(in, d, now)
			if out.Ready || !hasIssue(out, tc.code) {
				t.Fatalf("want %s: %+v", tc.code, out)
			}
		})
	}
	d, in, now := catalogFixture(t)
	d.readiness[d.profiles[0].ID].CheckedAt = now.Add(-ReadinessTTL)
	if out := (&Service{}).checkPreflight(in, d, now); !out.Ready || out.SampleCount != 1 {
		t.Fatal(out)
	}
}
func TestAcceptanceIsNarrowException(t *testing.T) {
	d, in, now := catalogFixture(t)
	p := &d.profiles[0]
	p.Config.Metering = &domain.Metering{URL: "https://meter", Tariff: domain.Tariff{Revision: "test", Currency: "USD", Input: "1", Cached: "0", Output: "1", FX: "1", FXRevision: "test", Window: "all"}}
	p.SourceKind = "real"
	p.Config.AgentKind = "codex"
	p.Config.PermissionMode = "codex_exec"
	p.Config.Versions.Adapter = "acp-codex-swe-rebench-0.169.0-1"
	p.Config.Model = "test-model"
	p.Config.Provider = "fixture"
	p.Config.CredentialRef = "SENSITIVE_FIXTURE_API_KEY"
	prep := d.preparations[p.ID]
	prep.Evidence.Versions = p.Config.Versions
	prep.State = "prepared"
	prep.Evidence.Source = "administrator"
	prep.Evidence.Connectivity = "reachable"
	d.readiness[p.ID].PreparationSHA256 = preparationHash(prep)
	manifest := &domain.AcceptancePlan{SchemaVersion: "2.0", DeploymentID: "acceptance-fixture", DatasetVersionID: in.DatasetVersionID, ManifestSHA256: d.datasets[0].ManifestSHA256, Profiles: []domain.AcceptanceProfile{{ID: p.ID, ConfigSHA256: p.ConfigSHA256}}, CaseIDs: in.CaseIDs}
	s := &Service{MeterURL: "https://meter", RealRunsEnabled: true, AcceptanceMode: true, DeploymentID: manifest.DeploymentID, AcceptanceManifest: manifest, AcceptanceManifestSHA256: strings.Repeat("a", 64)}
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "template_unverified") {
		t.Fatal(out)
	}
	in.Purpose = "acceptance"
	in.AcceptanceManifestSHA256 = s.AcceptanceManifestSHA256
	if out := s.checkPreflight(in, d, now); !out.Ready || out.SourceKind != "real" {
		t.Fatal(out)
	}
	p.Config.PermissionMode = "autonomous"
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "evaluation_mode_required") {
		t.Fatal("acceptance bypassed the evaluation-mode gate", out)
	}
	p.Config.PermissionMode = "codex_exec"
	in.RepeatCount = 3
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "acceptance_not_authorized") {
		t.Fatal("single-run acceptance manifest authorized extra executions", out)
	}
	approved := 3
	manifest.RepeatCount = &approved
	if out := s.checkPreflight(in, d, now); !out.Ready || out.SampleCount != 3 {
		t.Fatal("approved repeat selection", out)
	}
	manifest.RepeatCount = nil
	in.RepeatCount = 1
	in.AcceptanceManifestSHA256 = strings.Repeat("b", 64)
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "acceptance_not_authorized") {
		t.Fatal(out)
	}
	in.AcceptanceManifestSHA256 = s.AcceptanceManifestSHA256
	d.readiness[p.ID].ResourceState = "not_ready"
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "resources_unavailable") {
		t.Fatal(out)
	}
	s.DeploymentID = "mvp"
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "acceptance_not_authorized") {
		t.Fatal(out)
	}
}

func TestNativeWallBudgetFollowsSelectedRegressionCase(t *testing.T) {
	d, in, now := catalogFixture(t)
	origin := d.datasets[0]
	origin.ID = "source"
	origin.Manifest.Harbor = &domain.HarborInventory{Members: []domain.HarborMember{
		{ID: in.CaseIDs[0], State: "prepared", RequiredWallMS: 8_250_000},
	}}
	d.datasets = append(d.datasets, origin)
	d.datasets[0].Role = domain.RegressionRole
	d.datasets[0].Members = map[string]domain.RegressionMember{
		in.CaseIDs[0]: {TaskDatasetVersionID: origin.ID, TaskManifestSHA256: origin.ManifestSHA256},
	}
	s := &Service{}
	if result := s.checkPreflight(in, d, now); !hasIssue(result, "native_deadline_short") || hasIssue(result, "native_network_required") {
		t.Fatal(result)
	}
	d.profiles[0].Config.Budget.HardMS = 9_000_000
	if result := s.checkPreflight(in, d, now); !result.Ready {
		t.Fatal(result)
	}
}

func TestRegressionPreflightUsesPhysicalDatasetReadiness(t *testing.T) {
	d, in, now := catalogFixture(t)
	p := &d.profiles[0]
	p.SourceKind = "real"
	p.Config.AgentKind, p.Config.PermissionMode = "codex", "codex_exec"
	p.Config.Versions.Adapter = "acp-codex-swe-rebench-0.169.0-1"
	p.Config.Provider, p.Config.Model, p.Config.CredentialRef = "fixture", "fixture-model", "FIXTURE_API_KEY"
	p.Config.Metering = &domain.Metering{URL: "https://meter", Tariff: domain.Tariff{Revision: "test", Currency: "USD", Input: "1", Cached: "0", Output: "1", FX: "1", FXRevision: "test", Window: "all"}}
	prep := d.preparations[p.ID]
	prep.State, prep.Evidence.Source, prep.Evidence.Connectivity = "verified", "scripted_endpoint", "reachable"
	prep.Evidence.Versions = p.Config.Versions
	prep.Evidence.DatasetManifestSHA256s = nil
	d.readiness[p.ID].PreparationSHA256 = preparationHash(prep)

	origin := d.datasets[0]
	origin.ID = "10000000-0000-4000-8000-000000000007"
	regression := &d.datasets[0]
	regression.Role = domain.RegressionRole
	regression.ManifestSHA256 = strings.Repeat("a", 64)
	caseID := in.CaseIDs[0]
	regression.Members = map[string]domain.RegressionMember{
		caseID: {TaskDatasetVersionID: origin.ID, TaskManifestSHA256: origin.ManifestSHA256},
	}
	d.datasets = append(d.datasets, origin)
	physical := [3]string{origin.ID, p.ID, caseID}
	d.members = map[[3]string]bool{physical: true}
	d.healthy = map[[3]string]bool{physical: true}

	s := &Service{MeterURL: "https://meter", RealRunsEnabled: true, HarborImage: "sha256:" + strings.Repeat("b", 64)}
	if result := s.checkPreflight(in, d, now); !result.Ready {
		t.Fatal(result.Errors)
	}
	delete(d.healthy, physical)
	if result := s.checkPreflight(in, d, now); !hasIssue(result, "selected_resources_unavailable") {
		t.Fatal(result)
	}
}

func TestRepeatPreflightBudgetAndSampleLimit(t *testing.T) {
	d, in, now := catalogFixture(t)
	d.profiles[0].Config.Budget.MaxCostUSD = "0.10"
	in.RepeatCount, in.MaxTotalCostUSD = 3, "0.30"
	s := &Service{}
	if out := s.checkPreflight(in, d, now); !out.Ready || out.SampleCount != 3 || out.RepeatPolicy == nil {
		t.Fatal(out)
	}
	in.MaxTotalCostUSD = "0.29"
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "total_budget_exceeded") {
		t.Fatal("budget missed repeated runs", out)
	}
	in.MaxTotalCostUSD, in.RepeatCount = "", domain.MaxExperimentSamples
	if out := s.checkPreflight(in, d, now); !out.Ready || out.SampleCount != 100 {
		t.Fatal(out)
	}
	in.CaseIDs = append(in.CaseIDs, "another-case")
	if out := s.checkPreflight(in, d, now); out.Ready || !hasIssue(out, "sample_limit") || out.SampleCount != 200 {
		t.Fatal(out)
	}
	if _, err := normalizeExperiment(ExperimentInput{PreflightInput: in}); err == nil {
		t.Fatal("oversized experiment accepted at submission")
	}
}
func TestCatalogRedactsPrivateConfiguration(t *testing.T) {
	d, _, now := catalogFixture(t)
	d.profiles[0].Config.CredentialRef = "PRIVATE_REFERENCE_API_KEY"
	d.datasets[0].Manifest.Tasks[0].TaskPath = "private/host/task"
	d.evaluators[0].Config = json.RawMessage(`{"private_path":"/data/private","key":"PRIVATE_SECRET"}`)
	raw, err := json.Marshal((&Service{}).catalogView(d, now))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"PRIVATE_REFERENCE", "private/host", "/data/private", "PRIVATE_SECRET", "credential_ref", "executor_image", "task_path"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("private field escaped: %s", secret)
		}
	}
}
