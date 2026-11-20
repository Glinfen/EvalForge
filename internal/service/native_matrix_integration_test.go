//go:build integration && linux

package service_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/queue"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"agentcontrolplane/internal/trace"
	"github.com/jackc/pgx/v5"
)

// Requires an isolated daemon/data root with the fixture provider binding and a
// Harbor registry named fixture containing terminal@2/polyglot-c-py. With
// ACP_V04_MATRIX_BROWSER_NODE it tests only the OpenHands row, using a cold Git
// origin seeded from the pinned original task and a browser against real HTTP.
// No real provider credential is read in either mode.
func TestHarborThreeAgentsThroughExperimentAPI(t *testing.T) {
	root, image, tools := os.Getenv("ACP_V04_MATRIX_ROOT"), os.Getenv("ACP_V04_EXECUTOR_IMAGE"), os.Getenv("ACP_V04_TOOLS_IMAGE")
	if root == "" {
		t.Skip("requires the isolated three-agent Docker fixture")
	}
	pool, _ := testutil.Database(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(platform.Migrate(ctx, pool))
	browserNode := os.Getenv("ACP_V04_MATRIX_BROWSER_NODE")
	if browserNode != "" {
		root = coldMatrixRoot(t, ctx, root, image)
	}
	st := store.New(pool)
	dep := os.Getenv("ACP_V04_MATRIX_DEPLOYMENT")
	if dep == "" {
		dep = "v04-matrix"
	}
	const token = "matrix-fixture-only"
	const account = "ACP_FIXTURE_API_KEY"
	addr := os.Getenv("ACP_METER_GATE_BIND")
	python := "/opt/acp/venv/bin/python"
	if browserNode != "" {
		python = "python3"
	}
	received := filepath.Join(t.TempDir(), "received.jsonl")
	portFile := filepath.Join(filepath.Dir(received), "listen-port")
	upstream := exec.CommandContext(ctx, python, "../../testdata/vnext/task07/transport_stub.py", "matrix", received, portFile)
	check(upstream.Start())
	defer func() { upstream.Process.Kill(); upstream.Wait() }()
	var port []byte
	var err error
	for range 100 {
		port, err = os.ReadFile(portFile)
		if err == nil && len(port) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	check(err)
	certdir := filepath.Join(t.TempDir(), "tls")
	if out, err := exec.CommandContext(ctx, python, "../../scripts/prepare_meter_tls.py", certdir, addr).CombinedOutput(); err != nil {
		t.Fatalf("test CA: %v %s", err, out)
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(certdir, "tls.crt"), filepath.Join(certdir, "tls.key"))
	check(err)
	ca, err := os.ReadFile(filepath.Join(certdir, "ca.pem"))
	check(err)
	proxy := &meter.Proxy{Ledger: st, Record: func(ctx context.Context, id string, e store.UsageEvidence) error {
		return store.RecordUsage(ctx, pool, id, e)
	}, Transport: http.DefaultTransport, Deployment: dep, Provider: "fixture", Account: account, Key: "synthetic-selected", Upstream: "http://127.0.0.1:" + string(port), CertificateChain: []string{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}}
	listener, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
	check(err)
	upstreamMeter := httptest.NewUnstartedServer(proxy)
	upstreamMeter.Listener.Close()
	upstreamMeter.Listener = listener
	upstreamMeter.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	upstreamMeter.StartTLS()
	defer upstreamMeter.Close()
	health := httptest.NewServer(proxy)
	defer health.Close()
	backend := service.New(config.Config{DataRoot: root, DeploymentID: dep, APIToken: token, MeterURL: upstreamMeter.URL, V2SubmissionsEnabled: true, RealRunsEnabled: true, HarborImage: image, HarborToolsImage: tools}, pool)
	bridge, err := backend.StartCatalogWorker(ctx, "127.0.0.1:0", token)
	check(err)
	defer bridge()
	h, err := runner.NewHarbor(root, root, dep, backend.GuardExecutionV2)
	check(err)
	h.RealRunsEnabled = true
	h.OperationCredential = backend.OperationCredential
	h.CollectLive = backend.CollectLiveEvidence
	h.CredentialAllowlist = map[string]bool{account: true}
	backend.Harbor = h
	check(backend.RestoreAdmission(ctx, 3, h, 1))
	jobs, err := queue.NewWorkerClient(pool, backend, 5, dep)
	check(err)
	backend.Queue = jobs
	httpAPI, err := api.NewServer(token, backend, func(context.Context) error { return nil })
	check(err)
	call := func(method, path string, in, out any) {
		t.Helper()
		body, err := json.Marshal(in)
		check(err)
		req := httptest.NewRequest(method, "/api/v2/"+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", fmt.Sprintf("matrix-%d", time.Now().UnixNano()))
		res := httptest.NewRecorder()
		httpAPI.Handler.ServeHTTP(res, req)
		if res.Code < 200 || res.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body.String())
		}
		check(json.Unmarshal(res.Body.Bytes(), out))
	}
	var adapter string
	for i := 0; i < 140; i++ {
		_ = pool.QueryRow(ctx, `select entry->>'adapter_sha256' from harbor_catalog_entries where name='openhands-sdk' and deployment=$1`, dep).Scan(&adapter)
		if adapter != "" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if adapter == "" {
		t.Fatal("Harbor factory cache missing")
	}
	raw, err := os.ReadFile("../../testdata/vnext/catalog/prepared-real.json")
	check(err)
	var fixture domain.CatalogRegistration
	check(json.Unmarshal(raw, &fixture))
	template := fixture.Profiles[0]
	catalog := domain.CatalogRegistration{SchemaVersion: domain.ProtocolV2}
	for _, kind := range []string{"codex", "patchloop", "openhands-sdk"} {
		p := template
		p.Name = "matrix-" + kind
		c := p.Config
		c.AgentKind = kind
		c.CredentialRef = account
		c.ExecutorImage = image
		c.Network = true
		c.ModelParameters.ReasoningEffort = "high"
		c.Budget.AgentMS = 60000
		c.Budget.VerifierMS = 120000
		c.Budget.HardMS = domain.MaxHardMS
		c.Budget.MaxCostUSD = "1.00"
		c.Metering = &domain.Metering{URL: upstreamMeter.URL, CAPEM: string(ca), IncludeUsage: true, Tariff: domain.Tariff{Revision: "fixture", Currency: "USD", Input: "1", Cached: "0.1", Output: "2", FX: "1", FXRevision: "fixture", Window: "all"}}
		switch kind {
		case "codex":
			c.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.169.0", Adapter: "acp-codex-swe-rebench-0.169.0-1"}
			c.PermissionMode = "codex_exec"
		case "patchloop":
			c.Versions = domain.Versions{Harbor: "0.25.0", Agent: "0.1.0", Adapter: "acp-patchloop-eval-a8ccc0667471-5"}
			c.PermissionMode = "sandboxed_benchmark_v1"
		default:
			c.Versions = domain.Versions{Harbor: "0.25.0", Agent: "1.63.0", Adapter: "harbor-installed-1"}
			c.PermissionMode = "harbor_unattended_v1"
			c.HarborAgent = &domain.NativeAgentBinding{Name: kind, AdapterSHA256: adapter, Wire: "chat", Options: json.RawMessage("{}")}
			c.ModelParameters.ReasoningEffort = ""
		}
		p.Config = c
		p.Preparation.State = "verified"
		p.Preparation.CheckedAt = time.Now().UTC().Truncate(time.Microsecond)
		p.Preparation.Evidence.Source = "scripted_endpoint"
		p.Preparation.Evidence.DatasetManifestSHA256s = []string{}
		p.Preparation.Evidence.Versions = c.Versions
		p.Preparation.Evidence.ProofSHA256 = domain.SHA256(raw)
		catalog.Profiles = append(catalog.Profiles, p)
	}
	check(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { _, err := store.New(tx).ImportCatalog(ctx, catalog); return err }))
	profiles, err := st.ProfilesV2(ctx)
	check(err)
	names := map[string]string{}
	for _, p := range profiles {
		names[p.Config.AgentKind] = p.ID
	}
	probe := service.WorkerReadinessProbe{DataRoot: root, MeterHealth: health.URL + "/ready", Deployment: dep, CredentialAllowlist: map[string]bool{account: true}}
	check(backend.RefreshReadiness(ctx, probe))
	readyCtx, stopReady := context.WithCancel(ctx)
	defer stopReady()
	go backend.RunReadiness(readyCtx, probe)
	check(jobs.Start(ctx))
	defer func() {
		// Attempt finalization can enqueue a rule grade. Let running workers
		// publish their result and release their Docker owner before dropping the test schema.
		drain, done := context.WithTimeout(context.Background(), 2*time.Minute)
		err := jobs.Stop(drain)
		done()
		if err != nil {
			t.Error(err)
			force, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if stopErr := jobs.StopAndCancel(force); stopErr != nil {
				t.Error(stopErr)
			}
		}
	}()
	selected := [][]string{{names["codex"], names["patchloop"]}, {names["openhands-sdk"]}}
	jobsByID := map[string]int{}
	expectedWorkspaces := 3
	if browserNode != "" {
		selected = selected[1:]
		expectedWorkspaces = 1
		jobsByID[submitColdMatrixInBrowser(t, ctx, backend, httpAPI.Handler, browserNode, root, dep, token)] = 0
	} else {
		for i, ids := range selected {
			var preview service.HarborPreview
			call("POST", "preparations/preview", service.HarborSelection{Source: "fixture", Name: "terminal", Version: "2", CaseIDs: []string{"polyglot-c-py"}, Profiles: ids}, &preview)
			var prep service.PreparationAccepted
			call("POST", "preparations", service.PreparationConfirm{PlanSHA: preview.PlanSHA, Draft: &service.PreparationDraft{Name: "matrix", RepeatCount: 1}}, &prep)
			jobsByID[prep.ID] = i
			t.Logf("preparation %s, %d profiles", prep.ID, len(ids))
		}
	}
	evidence := map[string]any{}
	profileProofs := map[string]any{}
	var failures []string
	workspaces := map[string]bool{}
	ledgerCount := 0
	for id, pos := range jobsByID {
		var prep service.PreparationView
		for ctx.Err() == nil {
			call("GET", "preparations/"+id, nil, &prep)
			if prep.State == "ready" || prep.State == "failed" {
				break
			}
			time.Sleep(2 * time.Second)
		}
		check(ctx.Err())
		if prep.State != "ready" {
			failures = append(failures, fmt.Sprintf("preparation %d: %s", pos, prep.Reason))
			continue
		}
		if browserNode != "" {
			var experiments, preparations int
			check(pool.QueryRow(ctx, `SELECT count(*) FROM experiments`).Scan(&experiments))
			check(pool.QueryRow(ctx, `SELECT count(*) FROM harbor_preparations WHERE deployment=$1`, dep).Scan(&preparations))
			cached, err := filepath.Glob(filepath.Join(root, "harbor-resources", "tasks", "*", "source"))
			check(err)
			if experiments != 1 || preparations != 2 || len(cached) != 1 || len(prep.Items) != 1 ||
				prep.Items[0].DownloadedTaskBytes == nil || *prep.Items[0].DownloadedTaskBytes != 0 {
				t.Fatalf("expected one cold materialization, one reassessment of consent and one experiment, got %+v, %d cases, %d preparations, %d experiments",
					prep.Items, len(cached), preparations, experiments)
			}
			var downloaded int64
			check(filepath.WalkDir(cached[0], func(_ string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil || !entry.Type().IsRegular() {
					return walkErr
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				downloaded += info.Size()
				return nil
			}))
			if downloaded <= 0 {
				t.Fatal("cold downloader did not publish any task content")
			}
			evidence["downloaded_task_bytes"] = downloaded
			evidence["experiment_count"] = experiments
			evidence["browser"] = true
		}
		var samplePage service.SamplePage
		for ctx.Err() == nil {
			call("GET", "experiments/"+prep.ExperimentID+"/samples", nil, &samplePage)
			done := len(samplePage.Items) == len(selected[pos])
			for _, s := range samplePage.Items {
				done = done && len(s.Attempts) == 1 && s.Attempts[0].FinishedAt != nil
			}
			if done {
				break
			}
			time.Sleep(2 * time.Second)
		}
		check(ctx.Err())
		for _, sample := range samplePage.Items {
			a := sample.Attempts[0]
			kind := ""
			for name, profile := range names {
				if a.ProfileID == profile {
					kind = name
				}
			}
			usage, err := backend.AttemptUsage(ctx, a.ID, time.Time{}, 0, 100)
			check(err)
			var rewards json.RawMessage
			artifact, err := st.VerifierArtifactID(ctx, "attempt", a.ID)
			if err == nil && artifact != "" {
				file, openErr := backend.ArtifactV2(ctx, artifact)
				err = openErr
				if err == nil {
					var record struct {
						Rewards json.RawMessage `json:"rewards"`
					}
					err = json.NewDecoder(file).Decode(&record)
					file.Close()
					rewards = record.Rewards
				}
			}
			workspace, rootErr := trace.OwnerRoot(root, dep, domain.Owner{Kind: "attempt", ID: a.ID})
			check(rootErr)
			_, rootErr = os.Stat(workspace)
			check(rootErr)
			if workspaces[workspace] {
				t.Fatal("duplicate execution workspace", workspace)
			}
			workspaces[workspace] = true
			ledgerCount += len(usage.Items)
			stopped := a.ResourcesStopped != nil && *a.ResourcesStopped
			settled := usage.Estimated > 0 && usage.Estimated == int64(len(usage.Items))
			if err != nil || len(rewards) == 0 || string(rewards) == "null" ||
				a.State != domain.Succeeded || a.TraceCompleteness != "complete" || !settled || !stopped {
				failures = append(failures, fmt.Sprintf("%s: state=%s category=%v trace=%s reward=%s ledger=%d database=%v", kind, a.State, a.ErrorCategory, a.TraceCompleteness, rewards, usage.Estimated, err))
			}
			evidence[kind] = map[string]any{"attempt": a.ID, "dataset": prep.DatasetID, "experiment": prep.ExperimentID, "state": a.State, "trace": a.TraceCompleteness, "reward": rewards, "requests": len(usage.Items), "estimated_receipts": usage.Estimated, "config_sha256": a.ConfigSHA256, "workspace": workspace, "resources_stopped": a.ResourcesStopped}
			profileProofs[a.ConfigSHA256] = map[string]any{"unattended": true, "metered_requests": usage.Estimated, "resources_stopped": a.ResourcesStopped, "rewards": rewards}
		}
	}
	providerCount := 0
	if f, err := os.Open(received); err == nil {
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			var r struct {
				Model    string
				Tools    int  `json:"tool_count"`
				Selected bool `json:"selected_credential"`
			}
			check(json.Unmarshal(scanner.Bytes(), &r))
			if !r.Selected || r.Model != "fixture-model" || r.Tools < 1 {
				failures = append(failures, "unexpected provider wire")
			}
			providerCount++
		}
		check(scanner.Err())
		f.Close()
	}
	if providerCount != ledgerCount || len(workspaces) != expectedWorkspaces {
		failures = append(failures, fmt.Sprintf("provider %d ledger %d independent workspaces %d", providerCount, ledgerCount, len(workspaces)))
	}
	evidence["provider_received"] = providerCount
	evidence["source"] = "scripted_endpoint"
	evidence["real_model"] = false
	evidence["state"] = "failed"
	if len(failures) == 0 {
		evidence["state"] = "passed"
		evidence["profiles"] = profileProofs
	}
	data, _ := json.MarshalIndent(evidence, "", "  ")
	check(os.WriteFile(filepath.Join(root, "matrix-evidence.json"), data, 0644))
	if len(failures) > 0 {
		t.Fatal(failures)
	}
}

func coldMatrixRoot(t *testing.T, ctx context.Context, fixture, image string) string {
	t.Helper()
	root, err := os.MkdirTemp(fixture, "browser-matrix-")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(root, 0775); err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(root, "origin")
	// Create the repository under the same UID as the Harbor downloader so
	// Git's ownership verification still applies to the isolated fixture.
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none", "--pull=never", "--user", "0:0",
		"--mount", "type=bind,source="+root+",target="+root,
		"--mount", "type=bind,source="+filepath.Join(fixture, "polyglot-c-py")+",target=/fixture,readonly",
		"--entrypoint", "sh", image, "-ec", `
origin="$1"
mkdir -p "$origin/polyglot-c-py"
cp -a /fixture/. "$origin/polyglot-c-py/"
git -C "$origin" init --quiet
git -C "$origin" add polyglot-c-py
git -C "$origin" -c user.name="ACP Fixture" -c user.email=fixture@example.invalid commit --quiet -m "Freeze the supplied Terminal-Bench task"
git -C "$origin" rev-parse HEAD
`, "stage-origin", origin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stage cold Git origin: %v: %s", err, out)
	}
	commit := strings.TrimSpace(string(out))
	gitURL := (&url.URL{Scheme: "file", Path: origin}).String()
	registry := []map[string]any{{
		"name": "terminal", "version": "2-cold", "description": "Pinned Terminal-Bench 2 task",
		"tasks":   []map[string]string{{"name": "polyglot-c-py", "git_url": gitURL, "git_commit_id": commit, "path": "polyglot-c-py"}},
		"metrics": []map[string]string{{"type": "mean"}},
	}}
	body, err := json.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "registry.json"), body, 0644); err != nil {
		t.Fatal(err)
	}
	cfg := `{"registries":{"fixture":{"registry_path":"registry.json"}},"binary_datasets":["fixture/terminal@2-cold"]}`
	if err = os.WriteFile(filepath.Join(root, "harbor-sources.json"), []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	return root
}

func submitColdMatrixInBrowser(t *testing.T, ctx context.Context, backend *service.Service, handler http.Handler, node, root, deployment, token string) string {
	t.Helper()
	readyCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for readyCtx.Err() == nil {
		var ready bool
		err := backend.Pool.QueryRow(readyCtx, `SELECT EXISTS(SELECT 1 FROM harbor_catalog_entries WHERE deployment=$1 AND source='fixture' AND name='terminal' AND version='2-cold')`, deployment).Scan(&ready)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if readyCtx.Err() != nil {
		t.Fatal("the cold registry version did not appear")
	}
	web, err := filepath.Abs("../../web")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.WithWeb(handler, filepath.Join(web, "dist")))
	defer server.Close()
	cmd := exec.CommandContext(ctx, node, "node_modules/@playwright/test/cli.js", "test", "harbor-cold-matrix.spec.ts", "--reporter=list", "--output="+filepath.Join(root, "browser"))
	cmd.Dir = web
	cmd.Env = append(os.Environ(), "ACP_BROWSER_URL="+server.URL, "ACP_V04_MATRIX_BROWSER_TOKEN="+token)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cold browser flow: %v\n%s", err, out)
	}
	var id string
	err = backend.Pool.QueryRow(ctx, `SELECT id FROM harbor_preparations WHERE deployment=$1 AND draft->>'name'='matrix cold browser' AND state='ready'`, deployment).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
