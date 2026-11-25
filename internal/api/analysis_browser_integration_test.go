//go:build integration

package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"agentcontrolplane/internal/analysis"
	"agentcontrolplane/internal/config"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/meter"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
)

// The browser exercises the actual API, River, SDK, and PostgreSQL meter.
// This test driver replaces Docker lifecycle calls with one local SDK process.
type browserAnalyst struct {
	mu                                               sync.Mutex
	python, source, root, gateway, state, run, token string
	labels                                           map[string]string
	rounds, exit                                     int
	stop                                             context.CancelFunc
	done                                             chan struct{}
}

func (d *browserAnalyst) Run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch args[0] {
	case "container":
		if d.state == "" {
			return nil, runner.ErrContainerMissing
		}
		return json.Marshal(map[string]any{"ID": strings.Repeat("b", 64), "State": d.state, "Exit": d.exit, "Image": d.labels["acp.image"], "Labels": d.labels})
	case "create":
		if d.state != "" || len(env) != 1 {
			return nil, fmt.Errorf("unexpected second container")
		}
		d.labels = map[string]string{}
		for j, arg := range args {
			if arg == "--label" {
				k, v, _ := strings.Cut(args[j+1], "=")
				d.labels[k] = v
			}
		}
		d.run = d.labels["acp.analysis_id"]
		d.token = strings.TrimPrefix(env[0], "ACP_OPERATION_TOKEN=")
		d.state = "created"
		d.rounds = 0
	case "start":
		if d.state != "created" {
			return nil, fmt.Errorf("unexpected duplicate start")
		}
		work, stop := context.WithCancel(context.Background())
		d.stop = stop
		d.done = make(chan struct{})
		dir := filepath.Join(d.root, d.labels["acp.deployment_id"], "assistant", d.run)
		cmd := exec.CommandContext(work, d.python, filepath.Join(d.source, "tests", "local_run.py"), dir, d.gateway)
		cmd.Env = []string{"PYTHONPATH=" + d.source, "PYTHONUTF8=1", "LITELLM_LOCAL_MODEL_COST_MAP=True", "OTEL_SDK_DISABLED=true", "DO_NOT_TRACK=1", "OPENHANDS_SUPPRESS_BANNER=1", "NO_PROXY=127.0.0.1,localhost", "OH_PERSISTENCE_DIR=" + filepath.Join(dir, "sdk"), "ACP_OPERATION_TOKEN=" + d.token}
		for _, k := range []string{"SystemRoot", "PATH", "TEMP", "TMP", "HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
			if v := os.Getenv(k); v != "" {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		log, err := os.Create(filepath.Join(dir, "sdk-test.log"))
		if err != nil {
			return nil, err
		}
		cmd.Stdout = log
		cmd.Stderr = log
		if err = cmd.Start(); err != nil {
			log.Close()
			return nil, err
		}
		d.state = "running"
		go func() {
			err := cmd.Wait()
			log.Close()
			d.mu.Lock()
			defer d.mu.Unlock()
			if err != nil {
				d.exit = 1
			}
			d.state = "exited"
			close(d.done)
		}()
	case "rm":
		if d.state == "running" {
			d.stop()
			return nil, nil
		}
		d.state = ""
	default:
		return nil, fmt.Errorf("unexpected lifecycle operation")
	}
	return nil, nil
}

func (d *browserAnalyst) respond(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rounds++
	if r.URL.Path != "/chat/completions" {
		http.NotFound(w, r)
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	var caseFact, detail analysis.Fact
	path := filepath.Join(d.root, d.labels["acp.deployment_id"], "assistant", d.run, "input", "facts.jsonl")
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "fixture evidence unavailable", 500)
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var v analysis.Fact
		if json.Unmarshal(sc.Bytes(), &v) != nil {
			continue
		}
		if caseFact.ID == "" && v.Kind == "case" && v.Attempt != "" {
			caseFact = v
		}
		if detail.ID == "" && v.Attempt == caseFact.Attempt && v.ID != caseFact.ID && slices.Contains([]string{"score", "coverage", "stage"}, v.Kind) {
			detail = v
		}
	}
	var tool string
	var args any
	switch d.rounds {
	case 1:
		tool = "compare_profiles"
		args = map[string]any{"query": "grading_coverage"}
	case 2:
		tool = "list_cases"
		args = map[string]any{"query": ""}
	case 3:
		tool = "read_evidence"
		args = map[string]any{"attempt_id": caseFact.Attempt, "evidence_type": detail.Kind}
	case 4:
		if detail.ID == "" || !strings.Contains(string(raw), detail.ID) {
			http.Error(w, "scripted result missing visible evidence", 500)
			return
		}
		tool = "submit_report"
		args = map[string]any{"findings": []map[string]any{{"status": "observed", "text": "封存记录可供核对", "next_check": "查看这次执行的来源记录", "citations": []string{detail.ID}}}, "case_analyses": []any{}}
	case 5:
		tool = "finish"
		args = map[string]string{"message": "完成"}
	default:
		http.Error(w, "unexpected model request", 500)
		return
	}
	data, _ := json.Marshal(args)
	msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": fmt.Sprintf("tool-%d", d.rounds), "type": "function", "function": map[string]string{"name": tool, "arguments": string(data)}}}}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"id": fmt.Sprintf("chat-%s-%d", d.run, d.rounds), "object": "chat.completion", "created": 1, "model": "fixture", "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": "tool_calls"}}, "usage": map[string]int{"prompt_tokens": 24, "prompt_cache_hit_tokens": 2, "prompt_cache_miss_tokens": 22, "completion_tokens": 8, "total_tokens": 32}})
}

func enableBrowserAnalysis(t *testing.T, e *experimentEnv, python string) {
	t.Helper()
	base, err := store.New(e.backend.Pool).ProfilesV2(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := base[0].Config
	c.AgentKind, c.Provider, c.Model, c.CredentialRef, c.PermissionMode = "patchloop", "mock", "fixture", "MOCK_API_KEY", "autonomous"
	c.ModelParameters.ReasoningEffort = "none"
	c.Metering = &domain.Metering{URL: "https://meter", Tariff: domain.Tariff{Revision: "test", Currency: "USD", Input: "1", Output: "2", Cached: "0.1", FX: "1", FXRevision: "fixture", Window: "all"}, IncludeUsage: true}
	p, err := store.New(e.backend.Pool).SeedProfileV2(e.ctx, domain.ProfileV2{Name: "sdk-browser", Revision: "1", SourceKind: "real", Enabled: true, Config: c})
	if err != nil {
		t.Fatal(err)
	}
	source, err := filepath.Abs("../../assistant")
	if err != nil {
		t.Fatal(err)
	}
	d := &browserAnalyst{python: python, source: source, root: t.TempDir()}
	up := httptest.NewServer(http.HandlerFunc(d.respond))
	t.Cleanup(up.Close)
	pool := e.backend.Pool
	proxy := httptest.NewServer(&meter.Proxy{Ledger: store.New(pool), Record: func(ctx context.Context, id string, v store.UsageEvidence) error {
		return store.RecordUsage(ctx, pool, id, v)
	}, Transport: http.DefaultTransport, Deployment: e.backend.DeploymentID, Provider: "mock", Account: "MOCK_API_KEY", Key: "upstream-fixture", Upstream: up.URL})
	t.Cleanup(proxy.Close)
	d.gateway = proxy.URL + "/v1"
	s := service.New(config.Config{DeploymentID: e.backend.DeploymentID, APIToken: testToken, DataRoot: d.root, AssistantProfileID: p.ID, AssistantImage: "sha256:" + strings.Repeat("b", 64), MeterURL: c.Metering.URL, MeterProvider: c.Provider, MeterAccount: c.CredentialRef, V2SubmissionsEnabled: true}, pool)
	s.Queue = e.backend.Queue
	s.AssistantCLI = d
	*e.backend = *s
	t.Cleanup(func() {
		d.mu.Lock()
		if d.stop != nil {
			d.stop()
		}
		done := d.done
		d.mu.Unlock()
		if done != nil {
			<-done
		}
	})
}
