package service

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"agentcontrolplane/internal/domain"
	"github.com/google/uuid"
)

type HarborBridge func(context.Context, map[string]any, any) error

func remoteHarborBridge(url, token string) HarborBridge {
	return func(ctx context.Context, in map[string]any, out any) error {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(url, "/")+"/inspect", bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		client := http.Client{Timeout: 75 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			return problem(503, "catalog_worker_unavailable", "目录 worker 暂不可用")
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return problem(503, "catalog_worker_unavailable", "目录 worker 未就绪")
		}
		return decodeBridge(res.Body, out)
	}
}

func decodeBridge(input io.Reader, out any) error {
	var result struct {
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	const limit = 16 << 20
	b, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, &result) != nil {
		return problem(503, "harbor_protocol_error", "Harbor 返回的元数据无效")
	}
	if result.Error != "" {
		if result.Error == "plan_changed" {
			return problem(409, "plan_changed", "资源指纹或下载范围已变化，请重新预览并确认")
		}
		return problem(422, "harbor_resolution_failed", result.Error)
	}
	return json.Unmarshal(result.Result, out)
}

func (s *Service) localHarborBridge(ctx context.Context, in map[string]any, out any) error {
	if s.HarborImage == "" {
		return problem(503, "harbor_image_missing", "请配置固定 Harbor executor 镜像")
	}
	action, _ := in["action"].(string)
	mutate := domain.OneOf(action, "materialize", "register")
	name := "acp-catalog-" + uuid.NewString()
	access := ",readonly"
	if mutate {
		access = ""
	}
	args := []string{"run", "--rm", "--pull=never", "--name", name, "-i", "--user", "0:0", "--mount", "type=bind,source=" + s.DataRoot + ",target=" + s.DataRoot + access}
	if mutate || action == "preview" {
		args = append(args, "--mount", "type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock")
	}
	if domain.OneOf(action, "agents", "sources", "register", "metrics") || action == "preview" && in["approved_images"] != nil {
		args = append(args, "--network", "none")
	}
	args = append(args, "--entrypoint", "python", s.HarborImage, "-m", "acp_executor.harbor_catalog", s.DataRoot)
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/tmp", "DOCKER_HOST=unix:///var/run/docker.sock"}
	cmd.Stdin = bytes.NewReader(b)
	cmd.Stderr = io.Discard
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	decodeErr := decodeBridge(pipe, out)
	pipe.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		c, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = exec.CommandContext(c, "docker", "rm", "-f", name).Run()
		return ctx.Err()
	}
	if err != nil {
		return problem(503, "harbor_bridge_failed", "固定镜像中的 Harbor 操作失败")
	}
	return decodeErr
}

// The private worker endpoint only performs inspection. Materialization is a River job.
func (s *Service) StartCatalogWorker(ctx context.Context, addr, token string) (func(), error) {
	s.HarborBridge = s.localHarborBridge
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /inspect", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(401)
			return
		}
		var in map[string]any
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&in) != nil {
			w.WriteHeader(400)
			return
		}
		a, _ := in["action"].(string)
		if !domain.OneOf(a, "preview", "resolve", "metrics") {
			w.WriteHeader(400)
			return
		}
		c, cancel := context.WithTimeout(r.Context(), 65*time.Second)
		defer cancel()
		var out json.RawMessage
		err := s.localHarborBridge(c, in, &out)
		if err != nil {
			v := "worker_inspection_failed"
			var app *Error
			if errors.As(err, &app) {
				v = app.Message
			}
			json.NewEncoder(w).Encode(map[string]string{"error": v})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"result": out})
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(l)
	done := make(chan struct{})
	refresh, stop := context.WithCancel(ctx)
	go func() {
		defer close(done)
		t := time.NewTicker(30 * time.Minute)
		defer t.Stop()
		for {
			if err := s.RefreshHarborCatalog(refresh); err != nil && refresh.Err() == nil {
				slog.Warn("Harbor metadata refresh incomplete", "error", err)
			}
			select {
			case <-refresh.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() { stop(); server.Close(); <-done }, nil
}
