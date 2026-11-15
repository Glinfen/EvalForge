package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

const batchSize = 50
const eventBytes = 1024
const artifactBytes = 16 << 20

type measurement struct {
	Attempt      string
	Source       string
	Count        int
	Milliseconds float64
	ConfirmedAt  time.Time
	DB           *dbTiming `json:"db_ms,omitempty"`
}

type sampleWindow struct {
	start, end time.Time
}

// Use acknowledgement time. A batch begun before the deadline can finish in drain.
func (w *sampleWindow) contains(at time.Time) bool {
	return w == nil || (!at.Before(w.start) && at.Before(w.end))
}

func batch(id, source string, first int64, count int, prefix hash.Hash) domain.TraceBatch {
	// Regenerating a batch must reproduce its bytes. Vary content per event
	// so repeated strings do not distort compression and payload deduplication.
	var content [762]byte
	b := domain.TraceBatch{AttemptID: id, SourceID: source, Identity: "synthetic-" + source, StartOffset: first * (eventBytes + 1), EndOffset: (first + int64(count)) * (eventBytes + 1)}
	for i := range count {
		seed := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", id, source, first+int64(i))))
		stream := rand.NewChaCha8(seed)
		stream.Read(content[:])
		payload := json.RawMessage(`{"data":"` + base64.RawStdEncoding.EncodeToString(content[:])[:eventBytes-11] + `"}`)
		prefix.Write(payload)
		prefix.Write([]byte{'\n'})
		b.Events = append(b.Events, domain.TraceEvent{AttemptID: id, SourceID: source, SourceSeq: first + int64(i), Payload: payload, SHA256: domain.SHA256(payload)})
	}
	b.PrefixSHA256 = hex.EncodeToString(prefix.Sum(nil))
	return b
}

func confirm(ctx context.Context, pool *pgxpool.Pool, source string, ids []string, perTrace int) error {
	// Unique (attempt_id, source_id, source_seq) is enforced in the schema.
	var verified int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM (
   SELECT attempt_id FROM trace_events WHERE source_id=$1 AND attempt_id=ANY($2::uuid[])
   GROUP BY attempt_id HAVING count(*)=$3 AND min(source_seq)=0 AND max(source_seq)=$3-1
 ) e JOIN trace_offsets o USING(attempt_id) WHERE o.source_id=$1 AND o.byte_offset=$4`,
		source, ids, int64(perTrace), int64(perTrace*(eventBytes+1))).Scan(&verified)
	if err != nil {
		return err
	}
	if verified != len(ids) {
		return errors.New("committed sequences or offsets differ from producer acknowledgements")
	}
	return nil
}

func produce(ctx context.Context, pool *pgxpool.Pool, dir, source string, ids []string, perTrace int, window *sampleWindow) error {
	elapsed, err := writeBatches(ctx, pool, dir, source, ids, perTrace, window)
	if err != nil {
		return err
	}
	return summarizeWrites(ctx, pool, dir, source, ids, perTrace, window, elapsed)
}

func writeBatches(ctx context.Context, pool *pgxpool.Pool, dir, source string, ids []string, perTrace int, window *sampleWindow) (float64, error) {
	out, err := os.OpenFile(filepath.Join(dir, source+"-batches.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	var mu sync.Mutex
	enc := json.NewEncoder(out)
	start := time.Now()
	if window != nil {
		start = window.start
	}
	group, ctxWork := errgroup.WithContext(ctx)
	for _, id := range ids {
		group.Go(func() error {
			prefix := sha256.New()
			for first := 0; first < perTrace; first += batchSize {
				count := min(batchSize, perTrace-first)
				if window != nil {
					due := start.Add(time.Duration(first) * time.Second / 10)
					select {
					case <-ctxWork.Done():
						return ctxWork.Err()
					case <-time.After(time.Until(due)):
					}
				}
				b := batch(id, source, int64(first), count, prefix)
				var timing dbTiming
				callCtx := context.WithValue(ctxWork, timingKey{}, &timing)
				at := time.Now()
				result, err := store.AppendTraceBatch(callCtx, pool, b)
				confirmed := time.Now()
				ms := float64(confirmed.Sub(at)) / float64(time.Millisecond)
				if err != nil {
					return err
				}
				if result.Inserted != count || result.Duplicates != 0 {
					return errors.New("unexpected write acknowledgement")
				}
				mu.Lock()
				err = enc.Encode(measurement{Attempt: id, Source: source, Count: count, Milliseconds: ms, ConfirmedAt: confirmed.UTC(), DB: &timing})
				mu.Unlock()
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	err = errors.Join(group.Wait(), out.Close())
	return time.Since(start).Seconds(), err
}

func summarizeWrites(ctx context.Context, pool *pgxpool.Pool, dir, source string, ids []string, perTrace int, window *sampleWindow, elapsed float64) error {
	if err := confirm(ctx, pool, source, ids, perTrace); err != nil {
		return err
	}
	// The raw observations are also on disk. Aggregate only after the workload,
	// using PostgreSQL's continuous percentile over precisely those observations.
	raw, err := os.ReadFile(filepath.Join(dir, source+"-batches.jsonl"))
	if err != nil {
		return err
	}
	var samples []float64
	var inWindow int
	var last time.Time
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec measurement
		if err = json.Unmarshal([]byte(line), &rec); err != nil {
			return err
		}
		if rec.ConfirmedAt.After(last) {
			last = rec.ConfirmedAt
		}
		if window.contains(rec.ConfirmedAt) {
			inWindow += rec.Count
			samples = append(samples, rec.Milliseconds)
		}
	}
	var quantiles []float64
	if len(samples) != 0 {
		if err = pool.QueryRow(ctx, `SELECT percentile_cont(ARRAY[0.50,0.95,0.99]) WITHIN GROUP (ORDER BY ms) FROM unnest($1::float8[]) AS sample(ms)`, samples).Scan(&quantiles); err != nil {
			return err
		}
	}
	count := len(ids) * perTrace
	seconds := elapsed
	report := map[string]any{"source": source, "active_traces": len(ids), "generated": count, "confirmed": count, "elapsed_seconds": elapsed,
		"batch_ms_p50_p95_p99": quantiles, "write_p95_within_500ms": len(quantiles) == 3 && quantiles[1] <= 500, "batch_samples": len(samples)}
	if window != nil {
		seconds = window.end.Sub(window.start).Seconds()
		report["window_start"], report["window_end"] = window.start.UTC(), window.end.UTC()
		report["window_confirmed"], report["drain_confirmed"] = inWindow, count-inWindow
		report["drain_seconds"] = max(0, last.Sub(window.end).Seconds())
	}
	report["confirmed_per_second"] = float64(inWindow) / seconds
	return writeJSON(filepath.Join(dir, source+".json"), report)
}

func httpLoad(ctx context.Context, dir, name, url, token string, f fixture, ids []string, seconds int, clockURL string) error {
	raw, err := json.Marshal(f.input)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "k6", "run", "--quiet", "--log-format", "raw", "--console-output", filepath.Join(dir, name+"-pages.jsonl"), "scripts/load/vnext.js")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "K6_NO_USAGE_REPORT=true", "K6_NO_COLOR=true", "ACP_BENCH_URL=" + url, "ACP_BENCH_TOKEN=" + token, "ACP_BENCH_IDS=" + strings.Join(ids, ","), "ACP_BENCH_INPUT=" + string(raw), "ACP_BENCH_KEY=" + f.key, "ACP_BENCH_EXPERIMENT=" + f.experiment, "ACP_BENCH_ARTIFACT=" + f.artifact, "ACP_BENCH_SECONDS=" + fmt.Sprint(seconds), "ACP_BENCH_PHASE=" + name, "ACP_BENCH_RESULT=" + filepath.Join(dir, name+"-http.json")}
	cmd.Env = append(cmd.Env, "ACP_BENCH_CLOCK="+clockURL)
	logFile, err := os.Create(filepath.Join(dir, name+"-k6.log"))
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd.Stderr, cmd.Stdout = logFile, logFile
	return cmd.Run()
}

func measure(ctx context.Context, preload, observer *pgxpool.Pool, dir string, apiConns int) error {
	budget := preload.Config().MaxConns
	if apiConns < 0 || apiConns >= int(budget) {
		return fmt.Errorf("api-pool-conns must be between 0 and %d", budget-1)
	}
	var dbConfig json.RawMessage
	var schema string
	var version int
	if err := preload.QueryRow(ctx, `SELECT current_schema(),current_setting('server_version_num')::int,json_object_agg(name,setting) FROM pg_settings WHERE name IN ('server_version','max_connections','shared_buffers','work_mem','synchronous_commit','fsync','block_size','full_page_writes','max_wal_size','checkpoint_timeout','track_wal_io_timing','wal_sync_method')`).Scan(&schema, &version, &dbConfig); err != nil {
		return err
	}
	apiMax := int(budget)
	if apiConns > 0 {
		apiMax = apiConns
	}
	layout := map[string]any{"shared": apiConns == 0, "writer_max": int(budget) - apiConns, "api_max": apiMax}
	if err := writeJSON(filepath.Join(dir, "environment.json"), map[string]any{"go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "pool_max": budget, "workload_pools": layout, "postgres": dbConfig, "schema": schema, "execution_workers": 0, "spool": "direct AppendTraceBatch, no filesystem spool"}); err != nil {
		return err
	}
	f, err := setup(ctx, preload, dir, "testdata/vnext/catalog/fake.json", 100)
	if err != nil {
		return err
	}
	if err = f.publish(ctx, artifactBytes); err != nil {
		return err
	}
	if err = produce(ctx, preload, dir, "preload", f.ids, 10000, nil); err != nil {
		return err
	}
	pool, apiPool, err := mixedPools(ctx, preload, apiConns)
	if err != nil {
		return err
	}
	if apiPool != pool {
		defer pool.Close()
		defer apiPool.Close()
		f.service, err = fixtureService(apiPool, dir)
		if err != nil {
			return err
		}
	}
	token := uuid.NewString()
	app, err := api.NewServer(token, f.service, apiPool.Ping)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	server := http.Server{Handler: timedPages(app.Handler), ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(listener)
	defer server.Close()
	url := "http://" + listener.Addr().String()
	for _, active := range []int{10, 50, 100} {
		for _, phase := range []struct {
			name    string
			seconds int
		}{{"warmup", 60}, {"sample", 300}} {
			name := fmt.Sprintf("traces-%d-%s", active, phase.name)
			if err = mixedPhase(ctx, pool, observer, version, dir, name, url, token, f, f.ids[:active], phase.seconds); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	observability.Handler(observability.Default, token).ServeHTTP(w, r)
	if err = os.WriteFile(filepath.Join(dir, "producer.prom"), w.Body.Bytes(), 0600); err != nil {
		return err
	}
	var size int64
	if err = pool.QueryRow(ctx, `SELECT pg_total_relation_size('trace_events')+pg_total_relation_size('trace_event_payloads')`).Scan(&size); err != nil {
		return err
	}
	var plan json.RawMessage
	if err = pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+store.TraceEventPageSQL, f.ids[0], 0, 51).Scan(&plan); err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(dir, "database.json"), map[string]any{"event_tables_bytes": size, "cursor_query_plan": plan}); err != nil {
		return err
	}
	if err = httpLoad(ctx, dir, "artifact", url, token, f, f.ids[:1], 10, ""); err != nil {
		return err
	}
	return checkPublishedEvents(ctx, pool, dir, url, token, f.ids[0])
}

type phaseClock struct {
	ready  chan struct{}
	window sampleWindow
	err    error
}

func (c *phaseClock) wait(ctx context.Context) (sampleWindow, error) {
	select {
	case <-c.ready:
		return c.window, c.err
	case <-ctx.Done():
		return sampleWindow{}, ctx.Err()
	}
}

// k6 setup opens one window for all participants after the starting snapshot.
func samplingClock(token string, seconds int, before func() error) (*httptest.Server, *phaseClock) {
	clock := &phaseClock{ready: make(chan struct{})}
	openWindow := sync.OnceFunc(func() {
		if before != nil {
			clock.err = before()
		}
		start := time.Now().Truncate(time.Millisecond)
		clock.window = sampleWindow{start, start.Add(time.Duration(seconds) * time.Second)}
		close(clock.ready)
	})
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+token {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		openWindow()
		if clock.err != nil {
			http.Error(rw, "database sampling unavailable", http.StatusServiceUnavailable)
			return
		}
		w := clock.window
		_ = json.NewEncoder(rw).Encode(map[string]int64{"start": w.start.UnixMilli(), "end": w.end.UnixMilli()})
	}))
	return server, clock
}

func mixedPhase(ctx context.Context, pool, observer *pgxpool.Pool, version int, dir, name, url, token string, f fixture, ids []string, seconds int) error {
	group, phaseCtx := errgroup.WithContext(ctx)
	var before boundaryStats
	clockServer, clock := samplingClock(token, seconds, func() error {
		var err error
		before, err = boundarySnapshot(phaseCtx, observer, pool, f.service.Pool, version)
		return err
	})
	defer clockServer.Close()
	group.Go(func() error { return httpLoad(phaseCtx, dir, name, url, token, f, ids, seconds, clockServer.URL) })
	var elapsed float64
	group.Go(func() error {
		window, err := clock.wait(phaseCtx)
		if err != nil {
			return err
		}
		elapsed, err = writeBatches(phaseCtx, pool, dir, name, ids, seconds*10, &window)
		return err
	})
	group.Go(func() error {
		window, err := clock.wait(phaseCtx)
		if err != nil {
			return err
		}
		select {
		case <-phaseCtx.Done():
			return phaseCtx.Err()
		case <-time.After(time.Until(window.end)):
		}
		after, err := boundarySnapshot(phaseCtx, observer, pool, f.service.Pool, version)
		if err != nil {
			return err
		}
		return writeJSON(filepath.Join(dir, name+"-database.json"), map[string]any{
			"window_start": window.start.UTC(), "window_end": window.end.UTC(), "before": before, "after": after})
	})
	if err := group.Wait(); err != nil {
		return err
	}
	// Expensive count/offset checks and percentiles must not compete with the
	// last HTTP reads or enter the ending database snapshot.
	return summarizeWrites(ctx, pool, dir, name, ids, seconds*10, &clock.window, elapsed)
}

func main() {
	output := flag.String("output", "", "new directory for the fixed synthetic performance run")
	apiConns := flag.Int("api-pool-conns", 0, "reserve this many workload connections for the API; zero shares the original pool")
	flag.Parse()
	if *output == "" {
		log.Fatal("supply -output and ACP_TEST_DATABASE_URL")
	}
	if _, err := exec.LookPath("k6"); err != nil {
		log.Fatal("k6 is required")
	}
	dir, err := filepath.Abs(*output)
	if err != nil {
		log.Fatal(err)
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		log.Fatal(err)
	}
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, 3*time.Hour)
	defer cancel()
	if err = isolated(ctx, os.Getenv("ACP_TEST_DATABASE_URL"), func(pool, observer *pgxpool.Pool) error { return measure(ctx, pool, observer, dir, *apiConns) }); err != nil {
		log.Fatal(err)
	}
}
