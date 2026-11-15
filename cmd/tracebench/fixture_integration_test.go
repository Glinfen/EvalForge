//go:build integration

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A single fixed batch exercises the benchmark's own fixture and production
// read/write contracts. This is a correctness check without a sustained load.
func TestSyntheticFixtureContract(t *testing.T) {
	db := os.Getenv("ACP_TEST_DATABASE_URL")
	if db == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := context.Background()
	err := isolated(ctx, db, func(pool, observer *pgxpool.Pool) error {
		dir := t.TempDir()
		f, err := setup(ctx, pool, dir, "../../testdata/vnext/catalog/fake.json", 1)
		if err != nil {
			return err
		}
		if err = produce(ctx, pool, dir, "contract", f.ids, 2, nil); err != nil {
			return err
		}
		rawBatch, err := os.ReadFile(filepath.Join(dir, "contract-batches.jsonl"))
		if err != nil {
			return err
		}
		var sample measurement
		if err = json.Unmarshal(rawBatch, &sample); err != nil {
			return err
		}
		if sample.DB == nil || sample.DB.Acquires != 1 || sample.DB.SQL <= 0 || sample.DB.Commit <= 0 ||
			sample.DB.CopyEvents <= 0 || sample.DB.CopyPayload != 0 {
			t.Fatalf("missing pgx batch timings: %+v", sample.DB)
		}
		b := batch(f.ids[0], "contract", 0, 2, sha256.New())
		replay, err := store.AppendTraceBatch(ctx, pool, b)
		if err != nil {
			return err
		}
		if replay.Duplicates != 2 || replay.Inserted != 0 || len(b.Events[0].Payload) != 1024 || b.Events[0].SHA256 == b.Events[1].SHA256 {
			t.Error("replay or payload size mismatch")
		}
		if err = f.publish(ctx, 256); err != nil {
			return err
		}
		app, err := api.NewServer("fixture-token", f.service, pool.Ping)
		if err != nil {
			return err
		}
		get := func(path string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("Authorization", "Bearer fixture-token")
			w := httptest.NewRecorder()
			app.Handler.ServeHTTP(w, req)
			if w.Code != 200 {
				t.Errorf("%s: %d", path, w.Code)
			}
			return w
		}
		var page domain.TracePage
		if err = json.Unmarshal(get("/api/v2/attempts/"+f.ids[0]+"/events?after=0&limit=2").Body.Bytes(), &page); err != nil {
			return err
		}
		if len(page.Items) != 2 || page.NextCursor != 2 || page.HasMore {
			t.Error("incorrect cursor page")
		}
		if get("/api/v2/artifacts/"+f.artifact).Body.Len() != 256 {
			t.Error("artifact size mismatch")
		}
		// Put one acknowledgement inside the window and one entirely in drain,
		// without starting a timed load. Both must remain durable.
		now := time.Now()
		for _, tc := range []struct {
			name  string
			start time.Time
			want  int
		}{{"in-window", now, 1}, {"drain-only", now.Add(-2 * time.Minute), 0}} {
			w := sampleWindow{tc.start, tc.start.Add(time.Minute)}
			if err := produce(ctx, pool, dir, tc.name, f.ids, 1, &w); err != nil {
				return err
			}
			raw, err := os.ReadFile(filepath.Join(dir, tc.name+".json"))
			if err != nil {
				return err
			}
			var result struct {
				Confirmed    int       `json:"confirmed"`
				Window       int       `json:"window_confirmed"`
				Drain        int       `json:"drain_confirmed"`
				DrainSeconds float64   `json:"drain_seconds"`
				Rate         float64   `json:"confirmed_per_second"`
				Quantiles    []float64 `json:"batch_ms_p50_p95_p99"`
			}
			if err = json.Unmarshal(raw, &result); err != nil {
				return err
			}
			if result.Confirmed != 1 || result.Window != tc.want || result.Drain != 1-tc.want ||
				(result.DrainSeconds > 0) != (tc.want == 0) || result.Rate != float64(tc.want)/60 || len(result.Quantiles) != 3*tc.want {
				t.Fatal(tc.name, result)
			}
		}
		server := httptest.NewServer(app.Handler)
		defer server.Close()
		if err := checkPublishedEvents(ctx, pool, dir, server.URL, "fixture-token", f.ids[0]); err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(dir, "correctness.json"))
		if err != nil {
			return err
		}
		var counts struct {
			Workload int `json:"workload_events"`
			Extra    int `json:"probe_extra_events"`
		}
		if err = json.Unmarshal(raw, &counts); err != nil {
			return err
		}
		if counts.Workload != 4 || counts.Extra != 2 {
			t.Fatalf("unexpected workload and post-measurement counts: %+v", counts)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// One k6 iteration against each public route validates the load script and
// summary format without running any timed performance stages.
func TestK6FixtureContract(t *testing.T) {
	if os.Getenv("ACP_K6_CONTRACT") != "1" {
		t.Skip("requires an installed k6 and an isolated test database")
	}
	t.Chdir("../..")
	ctx := t.Context()
	err := isolated(ctx, os.Getenv("ACP_TEST_DATABASE_URL"), func(pool, observer *pgxpool.Pool) error {
		dir := t.TempDir()
		f, err := setup(ctx, pool, dir, "testdata/vnext/catalog/fake.json", 1)
		if err != nil {
			return err
		}
		if err = produce(ctx, pool, dir, "contract", f.ids, 50, nil); err != nil {
			return err
		}
		if err = f.publish(ctx, artifactBytes); err != nil {
			return err
		}
		app, err := api.NewServer("fixture-token", f.service, pool.Ping)
		if err != nil {
			return err
		}
		server := httptest.NewServer(timedPages(app.Handler))
		defer server.Close()
		clockServer, clock := samplingClock("fixture-token", 60, nil)
		defer clockServer.Close()
		for _, phase := range []struct {
			name     string
			requests int
			clockURL string
		}{{"query", 3, clockServer.URL}, {"artifact", 1, ""}} {
			if err = httpLoad(ctx, dir, phase.name, server.URL, "fixture-token", f, f.ids, 0, phase.clockURL); err != nil {
				raw, _ := os.ReadFile(filepath.Join(dir, phase.name+"-k6.log"))
				t.Log(string(raw))
				return err
			}
			raw, err := os.ReadFile(filepath.Join(dir, phase.name+"-http.json"))
			if err != nil {
				return err
			}
			var metrics map[string]struct{ Values map[string]float64 }
			if err = json.Unmarshal(raw, &metrics); err != nil {
				return err
			}
			if metrics["checks"].Values["rate"] != 1 || metrics["http_reqs"].Values["count"] != float64(phase.requests) {
				t.Errorf("unexpected %s request or check count", phase.name)
			}
			if phase.name == "query" {
				if _, ok := metrics["first_page_ms"].Values["p(95)"]; !ok || metrics["first_page_ms"].Values["count"] != 1 || metrics["returned_event_rows"].Values["count"] != 50 {
					t.Error("missing k6 page measurements")
				}
				var report struct {
					Window struct{ Start, End time.Time } `json:"sample_window"`
				}
				if err := json.Unmarshal(raw, &report); err != nil {
					t.Fatal(err)
				}
				var times struct {
					At      time.Time `json:"confirmed_at"`
					Acquire float64   `json:"acquire_ms"`
					SQL     float64   `json:"sql_ms"`
				}
				rawPage, err := os.ReadFile(filepath.Join(dir, phase.name+"-pages.jsonl"))
				if err != nil {
					return err
				}
				if err = json.Unmarshal(rawPage, &times); err != nil || times.At.IsZero() || times.Acquire <= 0 || times.SQL <= 0 {
					t.Fatalf("missing paired page timings: %s (%v)", rawPage, err)
				}
				select {
				case <-clock.ready:
					window := clock.window
					if !window.start.Equal(report.Window.Start) || !window.end.Equal(report.Window.End) {
						t.Fatal("k6 reported a different sampling window")
					}
				default:
					t.Fatal("k6 did not open the producer window")
				}
			}
		}
		// Reserve the API's capacity while holding the only writer connection.
		budget := pool.Config().MaxConns
		writer, reads, err := mixedPools(ctx, pool, int(budget)-1)
		if err != nil {
			return err
		}
		defer writer.Close()
		defer reads.Close()
		if reads == writer || writer.Config().MaxConns != 1 || reads.Config().MaxConns+writer.Config().MaxConns != budget {
			t.Fatal("split changed total capacity")
		}
		f.service, err = fixtureService(reads, dir)
		if err != nil {
			return err
		}
		conn, err := writer.Acquire(ctx)
		if err != nil {
			return err
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		page, readErr := f.service.TraceEvents(readCtx, f.ids[0], 0, 50)
		cancel()
		conn.Release()
		if readErr != nil || len(page.Items) != 50 {
			t.Fatalf("reserved API connection unavailable: %v", readErr)
		}
		var version int
		if err = observer.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version); err != nil {
			return err
		}
		app, err = api.NewServer("fixture-token", f.service, reads.Ping)
		if err != nil {
			return err
		}
		split := httptest.NewServer(timedPages(app.Handler))
		defer split.Close()
		if err = mixedPhase(ctx, writer, observer, version, dir, "mixed-contract", split.URL, "fixture-token", f, f.ids, 1); err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(dir, "mixed-contract-database.json"))
		if err != nil {
			return err
		}
		var bounds struct {
			Start         time.Time `json:"window_start"`
			End           time.Time `json:"window_end"`
			Before, After boundaryStats
		}
		if err = json.Unmarshal(raw, &bounds); err != nil {
			return err
		}
		if bounds.Before.Received.After(bounds.Start.Add(time.Millisecond)) || bounds.After.Requested.Before(bounds.End) ||
			bounds.After.Pools["writer"] == nil || bounds.After.Pools["api"] == nil || len(bounds.After.Postgres) == 0 {
			t.Fatalf("incorrect mixed window snapshots: %s", raw)
		}
		// Exercise the acceptance reader on the actual output from Go and k6.
		const review = `
import json, sys
from pathlib import Path
sys.path.insert(0, "scripts")
from verify_vnext_performance import stage_summary, diagnostic_summary
folder = Path(sys.argv[1])
name = "mixed-contract"
plan = json.loads(Path("testdata/vnext/acceptance/performance.json").read_text())
write = json.loads((folder / (name + ".json")).read_text())
http = json.loads((folder / (name + "-http.json")).read_text())
stage = stage_summary(write, http, plan)
print(json.dumps(diagnostic_summary(folder, name, stage, plan)))
`
		summary, err := exec.CommandContext(ctx, "python3", "-c", review, dir).CombinedOutput()
		if err != nil {
			t.Fatalf("paired evidence report: %s (%v)", summary, err)
		}
		var diagnostics struct {
			Writes   struct{ Samples int }
			Pages    struct{ Samples int } `json:"first_pages"`
			Postgres struct {
				WALIO struct {
					Write *float64 `json:"write_ms"`
					Sync  *float64 `json:"sync_ms"`
				} `json:"wal_io"`
			} `json:"postgres_delta"`
		}
		if err = json.Unmarshal(summary, &diagnostics); err != nil || diagnostics.Writes.Samples != 1 || diagnostics.Pages.Samples == 0 {
			t.Fatalf("incomplete paired evidence: %s (%v)", summary, err)
		}
		var walTiming bool
		if err = observer.QueryRow(ctx, "SELECT current_setting('track_wal_io_timing')::boolean").Scan(&walTiming); err != nil {
			return err
		}
		io := diagnostics.Postgres.WALIO
		if (io.Write != nil) != walTiming || (io.Sync != nil) != walTiming {
			t.Fatalf("WAL timers differ from the database setting: %s", summary)
		}
		t.Logf("mixed contract: %d write batch and %d paired first pages", diagnostics.Writes.Samples, diagnostics.Pages.Samples)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
