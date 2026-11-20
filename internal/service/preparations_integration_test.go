//go:build integration

package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"github.com/riverqueue/river"
)

// The external fixture counts physical requests, independently of database job
// counters. 30 different user intents share one cold case and install binding.
func TestHarborSharedPreparationAndRestart(t *testing.T) {
	e := newExecutionEnvV2(t)
	s, ctx := e.s, e.ctx
	st := store.New(s.Pool)
	datasets, err := st.DatasetsV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := st.ProfilesV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := datasets[0]
	sel := service.HarborSelection{Source: "registered", Name: d.ID, Version: d.Manifest.Revision, CaseIDs: []string{"tiny-fix"}, Profiles: []string{profiles[0].ID}}
	s.HarborImage = "sha256:" + strings.Repeat("b", 64)
	var hot atomic.Bool
	var downloads atomic.Int32
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
			return
		}
		var out any
		switch v["action"] {
		case "preview":
			m := v["resolved"].(map[string]any)
			state := "build"
			if hot.Load() {
				state = "cached"
			}
			out = map[string]any{"selection": v["selection"], "tasks": m["tasks"], "revision": m["revision"], "agents": v["agents"], "items": []any{map[string]any{"case_id": "tiny-fix", "kind": "image", "key": "fixed", "state": state}}, "platform": "amd64", "tools_image": ""}
		case "materialize":
			downloads.Add(1)
			time.Sleep(20 * time.Millisecond)
			hot.Store(true)
			out = map[string]any{"binding": map[string]string{"image": d.Manifest.Tasks[0].EnvironmentImage}, "downloaded_task_bytes": 64}
		case "register":
			out = map[string]string{"dataset_id": d.ID}
		default:
			t.Errorf("unexpected %v", v["action"])
			return
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer registry.Close()
	s.HarborBridge = func(ctx context.Context, in map[string]any, out any) error {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		req, _ := http.NewRequestWithContext(ctx, "POST", registry.URL, bytes.NewReader(b))
		res, err := registry.Client().Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		return json.NewDecoder(res.Body).Decode(out)
	}
	preview, err := s.PreviewHarbor(ctx, sel)
	if err != nil || downloads.Load() != 0 {
		t.Fatal(preview, err)
	}
	const n = 30
	ids := make([]string, n)
	errs := make([]error, n)
	var group sync.WaitGroup
	input := service.PreparationConfirm{PlanSHA: preview.PlanSHA}
	for i := range n {
		group.Add(1)
		go func() {
			defer group.Done()
			in := input
			if i == 0 {
				in.Draft = &service.PreparationDraft{Name: "single launch", RepeatCount: 1}
			}
			r, err := s.ConfirmPreparation(ctx, fmt.Sprintf("confirm-%d", i), in)
			ids[i], errs[i] = r.Body.ID, err
		}()
	}
	group.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if downloads.Load() != 0 {
		t.Fatal("confirmation consumed resources before the worker claimed them")
	}
	dup, err := s.ConfirmPreparation(ctx, "confirm-1", input)
	if err != nil || dup.Body.ID != ids[1] {
		t.Fatal("idempotency", dup, err)
	}
	for i := 23; i < n; i++ {
		if _, err := s.CancelPreparation(ctx, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		group.Add(1)
		go func() {
			defer group.Done()
			for ctx.Err() == nil {
				err := s.ExecutePreparation(ctx, ids[i], false)
				var retry *river.JobSnoozeError
				if errors.As(err, &retry) {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				errs[i] = err
				return
			}
			errs[i] = ctx.Err()
		}()
	}
	group.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if downloads.Load() != 1 {
		t.Fatalf("physical materializations %d", downloads.Load())
	}
	for i, id := range ids {
		j, err := s.Preparation(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if i >= 23 && j.State != "cancelled" || i < 23 && (j.State != "ready" || j.DatasetID != d.ID || j.Completed != 1) || (j.ExperimentID != "") != (i == 0) {
			t.Fatalf("job %d: %+v", i, j)
		}
	}
	var count int
	if err := s.Pool.QueryRow(ctx, `select count(*) from experiments where name='single launch'`).Scan(&count); err != nil || count != 1 {
		t.Fatal("experiment count", count, err)
	}
	// Reproduce a worker exit after CreateExperiment committed and before the job linked it.
	_, err = s.Pool.Exec(ctx, `UPDATE harbor_preparations SET state='starting',experiment_id=null WHERE id=$1`, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	// Keep one retryable job as a control and exhaust the queue runs for two others.
	_, err = s.Pool.Exec(ctx, `UPDATE harbor_preparations SET state='running' WHERE id IN ($1,$2)`, ids[1], ids[2])
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Pool.Exec(ctx, `UPDATE river_job SET state='discarded', finalized_at=now(), attempt=max_attempts
        WHERE id IN (SELECT river_job_id FROM harbor_preparations WHERE id IN ($1,$2))`, ids[0], ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ReconcilePreparations(ctx); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []string{"ready", "failed", "running"} {
		job, err := s.Preparation(ctx, ids[i])
		if err != nil || job.State != expected || (job.ExperimentID != "") != (i == 0) || i == 1 && job.Reason != "preparation_queue_discarded" {
			t.Fatalf("recovered preparation %d: %+v, %v", i, job, err)
		}
	}
	if err = s.Pool.QueryRow(ctx, `select count(*) from experiments where name='single launch'`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	warm, err := s.PreviewHarbor(ctx, sel)
	if err != nil || warm.Items[0].State != "cached" {
		t.Fatal(warm, err)
	}
	hot.Store(false)
	_, err = s.ConfirmPreparation(ctx, "evicted", service.PreparationConfirm{PlanSHA: warm.PlanSHA})
	var problem *service.Error
	if !errors.As(err, &problem) || problem.Status != 409 || downloads.Load() != 1 {
		t.Fatal("evicted entry expanded consent", err)
	}
}
