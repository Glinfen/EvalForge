//go:build integration

package trace_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/observability"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type readiness struct{}

func (readiness) HasCredential(string) bool                                   { return false }
func (readiness) CheckResources(context.Context, []string) (string, []string) { return "ready", nil }

type environment struct {
	pool     *pgxpool.Pool
	ctx      context.Context
	id, root string
	s        *service.Service
}

func setup(t *testing.T) environment {
	t.Helper()
	return setupEnv(t, testutil.New(t))
}

func setupEnv(t *testing.T, base *testutil.Env) environment {
	t.Helper()
	s, ctx := base.Service, base.Context
	raw, e := os.ReadFile("../../testdata/vnext/catalog/fake.json")
	if e != nil {
		t.Fatal(e)
	}
	var catalog domain.CatalogRegistration
	if e = domain.DecodeStrict(raw, &catalog); e != nil {
		t.Fatal(e)
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if _, e = store.New(tx).ImportCatalog(ctx, catalog); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if e = s.RefreshReadiness(ctx, readiness{}); e != nil {
		t.Fatal(e)
	}
	ds, e := store.New(s.Pool).DatasetsV2(ctx)
	if e != nil {
		t.Fatal(e)
	}
	ps, e := store.New(s.Pool).ProfilesV2(ctx)
	if e != nil {
		t.Fatal(e)
	}
	created, e := s.CreateExperiment(ctx, uuid.NewString(), service.ExperimentInput{PreflightInput: service.PreflightInput{DatasetVersionID: ds[0].ID, ProfileIDs: []string{ps[0].ID}, CaseIDs: []string{"tiny-fix"}}})
	if e != nil {
		t.Fatal(e)
	}
	var id string
	if e = s.Pool.QueryRow(ctx, `SELECT a.id FROM attempts a JOIN experiment_samples x ON x.task_id=a.task_id WHERE x.experiment_id=$1`, created.Body.ExperimentID).Scan(&id); e != nil {
		t.Fatal(e)
	}
	root := filepath.Join(base.Root, "mvp", "attempt", id)
	if e = os.MkdirAll(filepath.Join(root, "shared", "snapshots", "test"), 0750); e != nil {
		t.Fatal(e)
	}
	return environment{s.Pool, ctx, id, root, s}
}
func batch(id, source string, start, end int64, seqs ...int64) domain.TraceBatch {
	b := domain.TraceBatch{AttemptID: id, SourceID: source, Identity: source + "-file", StartOffset: start, EndOffset: end, PrefixSHA256: strings.Repeat("a", 64)}
	for _, seq := range seqs {
		raw, _ := domain.CanonicalJSON(map[string]any{"seq": seq})
		b.Events = append(b.Events, domain.TraceEvent{AttemptID: id, SourceID: source, SourceSeq: seq, Payload: raw, SHA256: domain.SHA256(raw)})
	}
	return b
}
func TestTraceAtomicReplayGapsAndConcurrentCursors(t *testing.T) {
	e := setup(t)
	original := observability.Default
	observability.Default = observability.New()
	defer func() { observability.Default = original }()
	b := batch(e.id, "native:one:epoch-1", 0, 2, 0, 2)
	out, err := store.AppendTraceBatch(e.ctx, e.pool, b)
	if err != nil || out.Inserted != 2 {
		t.Fatalf("%+v %v", out, err)
	}
	for n := 0; n < 3; n++ {
		r, err := store.AppendTraceBatch(e.ctx, e.pool, b)
		if err != nil || r.Inserted != 0 || r.Duplicates != 2 || r.NextCursor != 2 {
			t.Fatalf("replay %+v %v", r, err)
		}
	}
	page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
	if err != nil || len(page.MissingRanges) != 1 || page.MissingRanges[0].First != 1 {
		t.Fatalf("gap %+v %v", page, err)
	}
	conflict := batch(e.id, b.SourceID, 2, 3, 1, 0)
	conflict.Events[1].Payload = json.RawMessage(`{"different":true}`)
	conflict.Events[1].SHA256 = domain.SHA256(conflict.Events[1].Payload)
	if _, err = store.AppendTraceBatch(e.ctx, e.pool, conflict); !errors.Is(err, store.ErrTraceConflict) {
		t.Fatal(err)
	}
	// Fail at offset update, after the event INSERT, to prove atomic rollback.
	_, err = e.pool.Exec(e.ctx, `CREATE FUNCTION fail_offset() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected offset failure'; END $$; CREATE TRIGGER fail_offset BEFORE UPDATE ON trace_offsets FOR EACH ROW EXECUTE FUNCTION fail_offset()`)
	if err != nil {
		t.Fatal(err)
	}
	fill := batch(e.id, b.SourceID, 2, 3, 1)
	if _, err = store.AppendTraceBatch(e.ctx, e.pool, fill); err == nil {
		t.Fatal("injected transaction failure ignored")
	}
	offsets, err := store.New(e.pool).TraceOffsets(e.ctx, e.id)
	if err != nil || offsets[0].ByteOffset != 2 {
		t.Fatal(offsets, err)
	}
	page, err = e.s.TraceEvents(e.ctx, e.id, 0, 100)
	if err != nil || len(page.Items) != 2 {
		t.Fatal("rolled-back rows visible", err)
	}
	if _, err = e.pool.Exec(e.ctx, `DROP TRIGGER fail_offset ON trace_offsets`); err != nil {
		t.Fatal(err)
	}
	if _, err = store.AppendTraceBatch(e.ctx, e.pool, fill); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for n := 0; n < 16; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := store.AppendTraceBatch(e.ctx, e.pool, batch(e.id, fmt.Sprintf("parallel:%d:epoch-1", n), 0, 1, 0))
			errs <- err
		}(n)
	}
	// Read concurrently; after each page it is safe to discard the old cursor.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	after := int64(0)
	for {
		page, err = e.s.TraceEvents(e.ctx, e.id, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page.Items {
			if v.IngestSeq != after+1 {
				t.Fatal("cursor skipped an uncommitted row")
			}
			after = v.IngestSeq
		}
		select {
		case <-done:
			if after == 19 {
				goto complete
			}
		default:
		}
	}
complete:
	for n := 0; n < 16; n++ {
		if err = <-errs; err != nil {
			t.Fatal(err)
		}
	}
	metrics, err := observability.Default.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]float64{}
	for _, m := range metrics {
		if m.GetName() == "acp_trace_events_total" {
			for _, v := range m.Metric {
				values[v.Label[0].GetValue()] = v.Counter.GetValue()
			}
		}
	}
	if values["inserted"] != 19 || values["duplicate"] != 6 || values["conflict"] != 1 {
		t.Fatal(values)
	}
}

func TestTraceBatchMixedReplayKeepsContiguousCursors(t *testing.T) {
	e := setup(t)
	source := "mixed-replay"
	appendBatch := func(b domain.TraceBatch) (domain.TraceAppend, error) {
		return store.AppendTraceBatch(e.ctx, e.pool, b)
	}
	if _, err := appendBatch(batch(e.id, source, 0, 2, 0, 1)); err != nil {
		t.Fatal(err)
	}
	// The new tail contains both a replay of an earlier batch and a duplicate
	// of a new event in this batch. Neither consumes a second ingest cursor.
	out, err := appendBatch(batch(e.id, source, 2, 6, 2, 0, 2, 3))
	if err != nil || out.Inserted != 2 || out.Duplicates != 2 || out.NextCursor != 4 {
		t.Fatalf("mixed replay: %+v %v", out, err)
	}
	conflict := batch(e.id, source, 6, 8, 4, 4)
	conflict.Events[1].Payload = json.RawMessage(`{"conflict":true}`)
	conflict.Events[1].SHA256 = domain.SHA256(conflict.Events[1].Payload)
	if _, err = appendBatch(conflict); !errors.Is(err, store.ErrTraceConflict) {
		t.Fatalf("same-batch conflict: %v", err)
	}
	if out, err = appendBatch(batch(e.id, source, 6, 8, 4, 5)); err != nil || out.Inserted != 2 || out.NextCursor != 6 {
		t.Fatalf("append after rollback: %+v %v", out, err)
	}
	page, err := e.s.TraceEvents(e.ctx, e.id, 0, 10)
	if err != nil || len(page.Items) != 6 {
		t.Fatal(page, err)
	}
	for i, item := range page.Items {
		if item.IngestSeq != int64(i+1) || item.SourceSeq != int64(i) || domain.SHA256(item.Payload) != item.SHA256 {
			t.Fatal("wrong cursor, source identity or payload", item)
		}
	}
}

func event(id, source string, seq int64) []byte {
	raw, _ := domain.CanonicalJSON(map[string]any{"schema": "acp.trace/1", "attempt_id": id, "source_id": source, "source_seq": seq, "kind": "tool", "payload": map[string]any{"content": "ok"}})
	return append(raw, '\n')
}
func write(t *testing.T, root, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), data, 0600); err != nil {
		t.Fatal(err)
	}
}
func candidate(t *testing.T, e environment, role string, data []byte) traceingest.Candidate {
	t.Helper()
	id := uuid.NewString()
	path := "shared/snapshots/test/" + id
	write(t, e.root, path, data)
	return traceingest.Candidate{Artifact: domain.ArtifactV2{ID: id, Owner: domain.Owner{Kind: "attempt", ID: e.id}, Role: role, Path: "published/" + id, Size: int64(len(data)), SHA256: domain.SHA256(data), State: "staged", RedactionVersion: "test"}, SourcePath: path, Name: role}
}
func manifest(t *testing.T, e environment, src domain.TraceSource, c traceingest.Candidate, converter string) traceingest.Manifest {
	return traceingest.Manifest{Schema: "acp.collection/1", AttemptID: e.id, Converter: converter, ATIFSchema: "ATIF-v1.8", NativeDelivery: "terminal", Coverage: "complete", Reasons: []string{}, Sources: []domain.TraceSource{src}, Artifacts: []traceingest.Candidate{c}, TraceArtifactID: c.Artifact.ID, GuardrailEvents: []json.RawMessage{}}
}
func saveManifest(t *testing.T, e environment, m traceingest.Manifest, name string) {
	t.Helper()
	raw, _ := domain.CanonicalJSON(m)
	write(t, e.root, "shared/"+name, raw)
}
func TestTraceBarrierLateCompletionAndImmutableRevisions(t *testing.T) {
	e := setup(t)
	source := "native:test:epoch-1"
	path := "shared/snapshots/test/events.jsonl"
	first, second := event(e.id, source, 0), event(e.id, source, 1)
	partial := append(append([]byte{}, first...), second[:len(second)/2]...)
	write(t, e.root, path, partial)
	src := domain.TraceSource{SourceID: source, Path: path, Identity: source, FinalSeq: 1, ByteLength: int64(len(partial)), SHA256: domain.SHA256(partial)}
	atif := []byte(`{"schema_version":"ATIF-v1.8","trajectory_id":"t","agent":{"name":"fixture","version":"1"},"steps":[{"step_id":1,"source":"agent","message":"","llm_call_count":1,"tool_calls":[{"tool_call_id":"c","function_name":"read","arguments":{}}]}]}`)
	c := candidate(t, e, "atif", atif)
	m := manifest(t, e, src, c, "converter-1")
	saveManifest(t, e, m, "collection.json")
	importer := traceingest.Importer{Pool: e.pool, Root: e.root}
	_, coverage, err := importer.ImportClosed(e.ctx, e.id)
	if err != nil || coverage != "gapped" {
		t.Fatal(coverage, err)
	}
	revisions, err := e.s.TraceRevisions(e.ctx, e.id, "")
	if err != nil || len(revisions) != 1 {
		t.Fatal(revisions, err)
	}
	old := revisions[0].TraceRevision
	nodes, err := e.s.TraceNodes(e.ctx, old.ID, service.NodeQuery{Limit: 1})
	if err != nil || !nodes.HasMore || len(nodes.Items) != 1 {
		t.Fatal(nodes, err)
	}
	if _, err = e.s.TraceNodes(e.ctx, old.ID, service.NodeQuery{Limit: 1, Cursor: nodes.NextCursor, Kind: "tool_call"}); err == nil {
		t.Fatal("cross-filter cursor accepted")
	}
	next, err := e.s.TraceNodes(e.ctx, old.ID, service.NodeQuery{Limit: 1, Cursor: nodes.NextCursor})
	if err != nil || len(next.Items) != 1 {
		t.Fatal(next, err)
	}
	found, err := e.s.TraceNode(e.ctx, old.ID, next.Items[0].NodeKey)
	if err != nil || found.NodeOrder != next.Items[0].NodeOrder || found.NodeKey != next.Items[0].NodeKey {
		t.Fatal(found, err)
	}
	if _, err = e.s.TraceNode(e.ctx, uuid.NewString(), found.NodeKey); err == nil {
		t.Fatal("node resolved outside its revision")
	}
	// Use the existing score contract and DB binding, without implementing a
	// scorer. This fixed missing measurement must keep its old revision target.
	var gradeID string
	if err = e.pool.QueryRow(e.ctx, `UPDATE grade_runs SET state='running' WHERE attempt_id=$1 RETURNING id`, e.id).Scan(&gradeID); err != nil {
		t.Fatal(err)
	}
	scoreID := uuid.NewString()
	evidence, _ := domain.CanonicalJSON([]domain.EvidenceRef{{Kind: "artifact", ID: c.Artifact.ID, SHA256: c.Artifact.SHA256}})
	if _, err = e.pool.Exec(e.ctx, `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,target_ref,status,reason_code,value_type,value,source,producer_revision,evidence) VALUES($1,$2,'fixture.trace','1','step',$3,$4,'missing','fixture_missing_evidence','number','null','rule','fixture-1',$5)`, scoreID, gradeID, nodes.Items[0].NodeKey, nodes.Items[0].TargetRef, evidence); err != nil {
		t.Fatal(err)
	}
	complete := append(append([]byte{}, first...), second...)
	// Same file inode, same complete prefix; the previously unacknowledged tail is
	// completed, then an explicit new manifest seals a new revision.
	write(t, e.root, path, complete)
	src.ByteLength = int64(len(complete))
	src.SHA256 = domain.SHA256(complete)
	m.Sources = []domain.TraceSource{src}
	saveManifest(t, e, m, "completed.json")
	_, coverage, err = importer.ImportManifest(e.ctx, e.id, "shared/completed.json")
	if err != nil || coverage != "complete" {
		t.Fatal(coverage, err)
	}
	m.Converter = "converter-2"
	saveManifest(t, e, m, "converted.json")
	if _, _, err = importer.ImportManifest(e.ctx, e.id, "shared/converted.json"); err != nil {
		t.Fatal(err)
	}
	revisions, err = e.s.TraceRevisions(e.ctx, e.id, "")
	if err != nil || len(revisions) != 3 || revisions[0].TraceRevision != old {
		t.Fatal(revisions, err)
	}
	oldNodes, err := e.s.TraceNodes(e.ctx, old.ID, service.NodeQuery{Limit: 100})
	if err != nil || len(oldNodes.Items) != 3 || oldNodes.Items[0].NodeKey != nodes.Items[0].NodeKey {
		t.Fatal(oldNodes, err)
	}
	var savedRef json.RawMessage
	if err = e.pool.QueryRow(e.ctx, `SELECT target_ref FROM scores WHERE id=$1`, scoreID).Scan(&savedRef); err != nil {
		t.Fatal(err)
	}
	var saved domain.TargetRef
	if err = domain.DecodeStrict(savedRef, &saved); err != nil || saved.TraceRevisionID != old.ID {
		t.Fatal("score target changed", saved, err)
	}
	for _, node := range oldNodes.Items {
		var ref domain.TargetRef
		if err = domain.DecodeStrict(node.TargetRef, &ref); err != nil {
			t.Fatal("node differs from score contract", err)
		}
		score := domain.Score{ID: uuid.NewString(), GradeRunID: gradeID, MetricKey: "fixture.trace", MetricVersion: "1", TargetKind: node.TargetKind, TargetKey: node.NodeKey, TargetRef: &ref, Status: "missing", ReasonCode: "fixture_missing_evidence", ValueType: "number", Value: json.RawMessage(`null`), Source: "rule", ProducerRevision: "fixture-1", Evidence: []domain.EvidenceRef{{Kind: "artifact", ID: c.Artifact.ID, SHA256: c.Artifact.SHA256}}, CreatedAt: time.Now().UTC()}
		if err = score.Validate(); err != nil {
			t.Fatal(node.TargetKind, err)
		}
	}
	if _, err = e.pool.Exec(e.ctx, `UPDATE trace_nodes SET node_key='changed' WHERE trace_revision_id=$1`, old.ID); err == nil {
		t.Fatal("editable trace index accepted")
	}
	f, err := e.s.ArtifactV2(e.ctx, c.Artifact.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err = os.Chmod(filepath.Join(e.root, c.Artifact.Path), 0600); err != nil {
		t.Fatal(err)
	}
	write(t, e.root, c.Artifact.Path, []byte("bad"))
	if _, err = e.s.ArtifactV2(e.ctx, c.Artifact.ID); err == nil {
		t.Fatal("corrupted published artifact served")
	}
}

func TestTraceLiveTailReplacementAndNewEpoch(t *testing.T) {
	e := setup(t)
	importer := traceingest.Importer{Pool: e.pool, Root: e.root}
	path := "shared/snapshots/test/live.jsonl"
	source := "native:test:epoch-1"
	raw := event(e.id, source, 0)
	data := append(append([]byte{}, raw...), []byte(`{"tail":`)...)
	write(t, e.root, path, data)
	src := domain.TraceSource{SourceID: source, Path: path, Identity: source}
	if err := importer.Source(e.ctx, e.id, &src, false); err != nil {
		t.Fatal(err)
	}
	offsets, err := store.New(e.pool).TraceOffsets(e.ctx, e.id)
	if err != nil || offsets[0].ByteOffset != int64(len(raw)) || offsets[0].Problem != "" {
		t.Fatal(offsets, err)
	}
	if err = os.Rename(filepath.Join(e.root, path), filepath.Join(e.root, path+".old")); err != nil {
		t.Fatal(err)
	}
	write(t, e.root, path, raw)
	src = domain.TraceSource{SourceID: source, Path: path, Identity: source}
	if err = importer.Source(e.ctx, e.id, &src, false); err != nil {
		t.Fatal(err)
	}
	offsets, err = store.New(e.pool).TraceOffsets(e.ctx, e.id)
	if err != nil || offsets[0].Problem != "replaced" {
		t.Fatal(offsets, err)
	}
	source = "native:test:epoch-2"
	write(t, e.root, path, event(e.id, source, 0))
	src = domain.TraceSource{SourceID: source, Path: path, Identity: source}
	if err = importer.Source(e.ctx, e.id, &src, false); err != nil {
		t.Fatal(err)
	}
	page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
	if err != nil || len(page.Items) != 2 || page.Items[1].IngestSeq != 2 {
		t.Fatal(page, err)
	}
}

func TestTracePublishedOrphanRegistrationRetry(t *testing.T) {
	e := setup(t)
	c := candidate(t, e, "raw_trace", []byte("evidence"))
	a := c.Artifact
	a.State = "published"
	if err := artifacts.Publish(e.root, c.SourcePath, a); err != nil {
		t.Fatal(err)
	}
	// This is the crash boundary between fsync/link and the DB transaction.
	if _, _, err := store.New(e.pool).ArtifactV2(e.ctx, a.ID); err == nil {
		t.Fatal("file publication registered DB too early")
	}
	if err := artifacts.Publish(e.root, c.SourcePath, a); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterArtifact(e.ctx, e.pool, a); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterArtifact(e.ctx, e.pool, a); err != nil {
		t.Fatal(err)
	}
	a.SHA256 = strings.Repeat("b", 64)
	if err := store.RegisterArtifact(e.ctx, e.pool, a); !errors.Is(err, store.ErrConflict) {
		t.Fatal(err)
	}
}

func TestTraceGuardrailIndexWithoutInventedModelSteps(t *testing.T) {
	root := t.TempDir()
	raw := []byte(`{"schema":"acp.collection/1","attempt_id":"fixture","guardrail_events":[{"event_id":"7:approval.waiting","kind":"approval.waiting"}]}`)
	write(t, root, "manifest.json", raw)
	nodes, err := traceingest.Nodes(root, "manifest.json")
	if err != nil || len(nodes) != 1 || nodes[0].TargetKind != "guardrail_event" {
		t.Fatal(nodes, err)
	}
}

func TestTraceBatchLimits(t *testing.T) {
	b := batch(uuid.NewString(), "source:epoch-1", 0, 1, 0)
	bad := b
	bad.Events = append([]domain.TraceEvent{}, b.Events...)
	bad.Events[0].SHA256 = strings.Repeat("0", 64)
	if _, err := store.AppendTraceBatch(context.Background(), nil, bad); !errors.Is(err, store.ErrTraceBatch) {
		t.Fatal(err)
	}
	dense := json.RawMessage(`{"array":[` + strings.Repeat("0,", 5999) + `0]}`)
	bad = b
	bad.Events = append([]domain.TraceEvent{}, b.Events...)
	bad.Events[0].Payload = dense
	bad.Events[0].SHA256 = domain.SHA256(dense)
	if len(dense) >= domain.MaxTraceInlineBytes {
		t.Fatal("fixture must fit compact JSON")
	}
	if _, err := store.AppendTraceBatch(context.Background(), nil, bad); !errors.Is(err, store.ErrTraceBatch) {
		t.Fatal("expanded jsonb quota must reject before DB access", err)
	}
	bad = b
	for len(bad.Events) <= domain.MaxTraceBatchEvents {
		bad.Events = append(bad.Events, b.Events[0])
	}
	if _, err := store.AppendTraceBatch(context.Background(), nil, bad); !errors.Is(err, store.ErrTraceBatch) {
		t.Fatal(err)
	}
	bad = b
	raw, _ := domain.CanonicalJSON(map[string]string{"content": strings.Repeat("x", 15000)})
	bad.Events = nil
	for n := 0; n < 20; n++ {
		ev := b.Events[0]
		ev.SourceSeq = int64(n)
		ev.Payload = raw
		ev.SHA256 = domain.SHA256(raw)
		bad.Events = append(bad.Events, ev)
	}
	if _, err := store.AppendTraceBatch(context.Background(), nil, bad); !errors.Is(err, store.ErrTraceBatch) {
		t.Fatal(err)
	}
}

func TestTraceArtifactQuotaSerialized(t *testing.T) {
	e := setup(t)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := uuid.NewString()
			a := domain.ArtifactV2{ID: id, Owner: domain.Owner{Kind: "attempt", ID: e.id}, Role: "raw_trace", Path: "published/" + id, Size: 33 * 1024 * 1024, SHA256: strings.Repeat("a", 64), State: "published", RedactionVersion: "test"}
			errs <- store.RegisterArtifact(e.ctx, e.pool, a)
		}()
	}
	wg.Wait()
	passed, rejected := 0, 0
	for n := 0; n < 2; n++ {
		err := <-errs
		if err == nil {
			passed++
		} else if errors.Is(err, store.ErrConflict) {
			rejected++
		} else {
			t.Fatal(err)
		}
	}
	if passed != 1 || rejected != 1 {
		t.Fatal("concurrent raw quota exceeded", passed, rejected)
	}
}

func TestTraceCrashWithoutManifestSealsPartial(t *testing.T) {
	for _, name := range []string{"unimported", "committed_prefix", "truncated_tail"} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			if err := os.Mkdir(filepath.Join(e.root, "control"), 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(e.root, "shared", "spool"), 0750); err != nil {
				t.Fatal(err)
			}
			importer := traceingest.Importer{Pool: e.pool, Root: e.root}
			source := "platform:agent:epoch-1"
			first, second := event(e.id, source, 0), event(e.id, source, 1)
			path := "shared/spool/agent.jsonl"
			write(t, e.root, path, first)
			if name == "committed_prefix" {
				if err := importer.PlatformSpool(e.ctx, e.id, false); err != nil {
					t.Fatal(err)
				}
			}
			complete := append(append([]byte{}, first...), second...)
			data := append([]byte{}, complete...)
			if name == "truncated_tail" {
				data = append(data, []byte(`{"unfinished":`)...)
			}
			write(t, e.root, path, data)
			for n := 0; n < 2; n++ {
				artifacts, coverage, err := importer.ImportClosed(e.ctx, e.id)
				if err != nil || coverage != "gapped" || len(artifacts) != 1 {
					t.Fatal(artifacts, coverage, err)
				}
				page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
				if err != nil || len(page.Items) != 2 || page.NextCursor != 2 || len(page.Sources) != 1 {
					t.Fatalf("durable prefix not recovered: %+v %v", page, err)
				}
				wantProblem := ""
				if name == "truncated_tail" {
					wantProblem = "truncated"
				}
				if page.Sources[0].ByteOffset != int64(len(complete)) || page.Sources[0].SHA256 != domain.SHA256(complete) || page.Sources[0].Problem != wantProblem {
					t.Fatalf("bad recovered boundary: %+v", page.Sources)
				}
			}
			revisions, err := e.s.TraceRevisions(e.ctx, e.id, "")
			if err != nil || len(revisions) != 1 || revisions[0].ATIFSchema != "unavailable" {
				t.Fatal(revisions, err)
			}
			write(t, e.root, "shared/collection.json", []byte(`{"broken":true}`))
			if _, _, err = importer.ImportClosed(e.ctx, e.id); !errors.Is(err, store.ErrTraceBatch) {
				t.Fatal("bad collection must be a permanent collection error", err)
			}
		})
	}
}

func TestTraceInvalidEventPreservesPrefix(t *testing.T) {
	for _, name := range []string{"malformed_json", "wrong_identity", "oversized_line", "nul_value", "nul_key", "dense_jsonb", "numeric_jsonb", "database_retry", "numeric_database_retry"} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			source := "native:invalid:epoch-1"
			path := "shared/snapshots/test/invalid.jsonl"
			// Escaped literal text must remain valid even though an actual NUL cannot
			// be represented in PostgreSQL JSONB.
			first := []byte(strings.Replace(string(event(e.id, source, 0)), `{"content":"ok"}`, `{"content":"literal \\u0000"}`, 1))
			bad := []byte("{broken}\n")
			switch name {
			case "wrong_identity":
				bad = event(uuid.NewString(), source, 1)
			case "oversized_line":
				bad = append([]byte(strings.Repeat("x", domain.MaxTraceInlineBytes+10)), '\n')
			case "nul_value", "nul_key", "dense_jsonb", "numeric_jsonb", "numeric_database_retry":
				payload := `{"content":"binary\u0000output"}`
				if name == "nul_key" {
					payload = `{"bad\u0000key":"value"}`
				}
				if name == "dense_jsonb" {
					payload = `{"array":[` + strings.Repeat("0,", 5999) + `0]}`
				}
				if strings.HasPrefix(name, "numeric_") {
					payload = `{"array":[` + strings.Repeat("1e100,", 199) + `1e100]}`
				}
				bad = []byte(strings.Replace(string(event(e.id, source, 1)), `{"content":"ok"}`, payload, 1))
			}
			data := append(append(append([]byte{}, first...), bad...), event(e.id, source, 2)...)
			write(t, e.root, path, data)
			importer := traceingest.Importer{Pool: e.pool, Root: e.root}
			if name == "database_retry" || name == "numeric_database_retry" {
				_, err := e.pool.Exec(e.ctx, `CREATE FUNCTION fail_prefix_offset() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected prefix failure'; END $$; CREATE TRIGGER fail_prefix_offset BEFORE INSERT ON trace_offsets FOR EACH ROW EXECUTE FUNCTION fail_prefix_offset()`)
				if err != nil {
					t.Fatal(err)
				}
				src := domain.TraceSource{SourceID: source, Identity: source, Path: path}
				if err = importer.Source(e.ctx, e.id, &src, false); err == nil || errors.Is(err, store.ErrTraceBatch) {
					t.Fatal("database fault must remain retryable", err)
				}
				page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
				if err != nil || len(page.Items) != 0 || len(page.Sources) != 0 {
					t.Fatal(page, err)
				}
				if _, err = e.pool.Exec(e.ctx, `DROP TRIGGER fail_prefix_offset ON trace_offsets`); err != nil {
					t.Fatal(err)
				}
			}
			for n := 0; n < 2; n++ {
				src := domain.TraceSource{SourceID: source, Identity: source, Path: path}
				if err := importer.Source(e.ctx, e.id, &src, false); err != nil {
					t.Fatal("bad data escaped as a transient database error", err)
				}
				page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
				if err != nil || len(page.Items) != 1 || page.Items[0].SourceSeq != 0 || len(page.Sources) != 1 {
					t.Fatalf("valid prefix discarded or invalid suffix imported: %+v %v", page, err)
				}
				offset := page.Sources[0]
				if offset.Problem != "invalid_event" || offset.ByteOffset != int64(len(first)) || offset.SHA256 != domain.SHA256(first) {
					t.Fatal(offset)
				}
			}
		})
	}
}

func TestTraceConcurrentReadersResumeAdvancedOffset(t *testing.T) {
	e := setup(t)
	source := "platform:agent:epoch-1"
	path := "shared/snapshots/test/concurrent.jsonl"
	first, second := event(e.id, source, 0), event(e.id, source, 1)
	write(t, e.root, path, first)
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO trace_streams(attempt_id) VALUES($1)`, e.id); err != nil {
		t.Fatal(err)
	}
	// Force a live reader and a terminal reader to observe offset zero, with
	// the final writer append between their reads. No timing guesses.
	if _, err := e.pool.Exec(e.ctx, `CREATE FUNCTION block_trace_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(hashtext(TG_TABLE_SCHEMA)::bigint); RETURN NEW; END $$; CREATE TRIGGER block_trace_event BEFORE INSERT ON trace_events FOR EACH ROW EXECUTE FUNCTION block_trace_event()`); err != nil {
		t.Fatal(err)
	}
	lock, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if _, err = lock.Exec(e.ctx, `SELECT pg_advisory_lock(hashtext(current_schema())::bigint)`); err != nil {
		t.Fatal(err)
	}
	defer lock.Exec(e.ctx, `SELECT pg_advisory_unlock_all()`)
	waitForQuery := func(pattern string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var count int
			err := lock.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid<>pg_backend_pid() AND wait_event_type='Lock' AND query LIKE $1`, pattern).Scan(&count)
			if err != nil {
				t.Fatal(err)
			}
			if count > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("reader did not reach SQL barrier", pattern)
	}
	importer := traceingest.Importer{Pool: e.pool, Root: e.root}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() {
		src := domain.TraceSource{SourceID: source, Identity: source, Path: path}
		firstDone <- importer.Source(ctx, e.id, &src, false)
	}()
	waitForQuery("INSERT INTO trace_events%")
	f, err := os.OpenFile(filepath.Join(e.root, filepath.FromSlash(path)), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(second)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	complete := append(append([]byte{}, first...), second...)
	go func() {
		src := domain.TraceSource{SourceID: source, Identity: source, Path: path, FinalSeq: 1, ByteLength: int64(len(complete)), SHA256: domain.SHA256(complete)}
		secondDone <- importer.Source(ctx, e.id, &src, true)
	}()
	waitForQuery("SELECT next_ingest_seq FROM trace_streams%")
	if _, err = lock.Exec(e.ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
		t.Fatal(err)
	}
	if err = <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err = <-secondDone; err != nil {
		t.Fatal(err)
	}
	page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
	if err != nil || len(page.Items) != 2 || page.NextCursor != 2 || len(page.Sources) != 1 {
		t.Fatalf("concurrent import lost events: %+v %v", page, err)
	}
	if page.Sources[0].Problem != "" || page.Sources[0].ByteOffset != int64(len(complete)) || page.Sources[0].SHA256 != domain.SHA256(complete) {
		t.Fatalf("normal append poisoned source: %+v", page.Sources)
	}
}

func TestTraceEventHashSurvivesJSONBRoundTrip(t *testing.T) {
	e := setup(t)
	for n, payload := range []string{`{"metric":1e-7}`, `{"metric":1.0}`, `{"metric":0.125}`} {
		source := []string{"native:exponent:epoch-1", "native:decimal:epoch-1", "native:fraction:epoch-1"}[n]
		b := batch(e.id, source, 0, 1, 0)
		canonical, err := domain.CanonicalJSON(json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		b.Events[0].Payload = canonical
		b.Events[0].SHA256 = domain.SHA256(canonical)
		if _, err := store.AppendTraceBatch(e.ctx, e.pool, b); err != nil {
			t.Fatal(err)
		}
	}
	page, err := e.s.TraceEvents(e.ctx, e.id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range page.Items {
		canonical, err := domain.CanonicalJSON(ev.Payload)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("source=%s payload=%s stored_sha=%s canonical_sha=%s", ev.SourceID, ev.Payload, ev.SHA256, domain.SHA256(canonical))
		if domain.SHA256(canonical) != ev.SHA256 {
			t.Errorf("API event hash no longer authenticates its canonical payload")
		}
	}
}

func TestTraceOldRevisionReplayKeepsLatestCollection(t *testing.T) {
	e := setup(t)
	source := "native:revision:epoch-1"
	path := "shared/snapshots/test/revision.jsonl"
	data := event(e.id, source, 0)
	write(t, e.root, path, data)
	src := domain.TraceSource{SourceID: source, Identity: source, Path: path, FinalSeq: 0, ByteLength: int64(len(data)), SHA256: domain.SHA256(data)}
	atif := candidate(t, e, "atif", []byte(`{"schema_version":"ATIF-v1.8","trajectory_id":"t","session_id":"t","agent":{"name":"fixture","version":"1"},"steps":[{"step_id":1,"source":"agent","message":"ok"}]}`))
	old := manifest(t, e, src, atif, "converter-old")
	old.Coverage = "gapped"
	saveManifest(t, e, old, "collection.json")
	i := traceingest.Importer{Pool: e.pool, Root: e.root}
	if _, _, err := i.ImportClosed(e.ctx, e.id); err != nil {
		t.Fatal(err)
	}
	newer := old
	newer.Converter = "converter-new"
	newer.Coverage = "complete"
	saveManifest(t, e, newer, "converted.json")
	if _, coverage, err := i.ImportManifest(e.ctx, e.id, "shared/converted.json"); err != nil || coverage != "complete" {
		t.Fatal(coverage, err)
	}
	if _, _, err := i.ImportClosed(e.ctx, e.id); err != nil {
		t.Fatal(err)
	}
	revisions, err := e.s.TraceRevisions(e.ctx, e.id, "")
	if err != nil {
		t.Fatal(err)
	}
	state, coverage, err := store.New(e.pool).CollectionView(e.ctx, e.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("revision_count=%d latest_revision=%+v collection=%s/%s", len(revisions), revisions[len(revisions)-1], state, coverage)
	if len(revisions) != 2 || revisions[0].Current || !revisions[1].Current || revisions[1].Coverage != "complete" || state != "complete" || coverage != "complete" {
		t.Fatal("replaying old revision downgraded the latest collection view")
	}
	if err = store.New(e.pool).CollectionStatus(e.ctx, e.id, "error", "gapped", "temporary_error"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = i.ImportManifest(e.ctx, e.id, "shared/converted.json"); err != nil {
		t.Fatal(err)
	}
	state, coverage, err = store.New(e.pool).CollectionView(e.ctx, e.id)
	if err != nil || state != "complete" || coverage != "complete" {
		t.Fatal("current revision replay did not restore its view", state, coverage, err)
	}
	// The collection pointer and a pinned historical link must survive the list cap.
	_, err = e.pool.Exec(e.ctx, `INSERT INTO trace_revisions(id,attempt_id,native_manifest_sha256,converter_revision,atif_schema,artifact_id,artifact_sha256,coverage,source_manifest,created_at)
		SELECT gen_random_uuid(),attempt_id,native_manifest_sha256,'test-' || n,atif_schema,artifact_id,artifact_sha256,coverage,source_manifest,clock_timestamp()
		FROM trace_revisions CROSS JOIN generate_series(1,101) n WHERE id=$1`, revisions[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	history, err := e.s.TraceRevisions(e.ctx, e.id, revisions[0].ID)
	if err != nil || len(history) != 100 || history[0].ID != revisions[0].ID || history[1].ID != revisions[1].ID || !history[1].Current {
		t.Fatal("bounded history lost the pinned or current revision", err)
	}
}

func TestTraceNodeErrorsSeparateInvalidDataFromDatabaseFailure(t *testing.T) {
	for _, fault := range []string{"nul", "constraint", "database"} {
		t.Run(fault, func(t *testing.T) {
			e := setup(t)
			source := "native:node:epoch-1"
			path := "shared/snapshots/test/node.jsonl"
			data := event(e.id, source, 0)
			write(t, e.root, path, data)
			src := domain.TraceSource{SourceID: source, Identity: source, Path: path, FinalSeq: 0, ByteLength: int64(len(data)), SHA256: domain.SHA256(data)}
			call := "valid-id"
			if fault == "nul" {
				call = `bad\u0000id`
			}
			atif := candidate(t, e, "atif", []byte(`{"schema_version":"ATIF-v1.8","trajectory_id":"t","session_id":"t","agent":{"name":"fixture","version":"1"},"steps":[{"step_id":1,"source":"agent","message":"","tool_calls":[{"tool_call_id":"`+call+`","function_name":"read","arguments":{}}]}]}`))
			m := manifest(t, e, src, atif, "converter-1")
			saveManifest(t, e, m, "collection.json")
			if fault != "nul" {
				code := "P0001"
				if fault == "constraint" {
					code = "23514"
				}
				_, err := e.pool.Exec(e.ctx, `CREATE FUNCTION fail_node() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected node failure' USING ERRCODE='`+code+`'; END $$; CREATE TRIGGER fail_node BEFORE INSERT ON trace_nodes FOR EACH ROW EXECUTE FUNCTION fail_node()`)
				if err != nil {
					t.Fatal(err)
				}
			}
			i := traceingest.Importer{Pool: e.pool, Root: e.root}
			for n := 0; n < 2; n++ {
				_, _, err := i.ImportClosed(e.ctx, e.id)
				if err == nil || errors.Is(err, store.ErrTraceBatch) != (fault != "database") {
					t.Fatal("incorrect data/database error classification", err)
				}
				revisions, err := e.s.TraceRevisions(e.ctx, e.id, "")
				if err != nil || len(revisions) != 0 {
					t.Fatal("failed node transaction published a revision", revisions, err)
				}
			}
			if fault != "nul" {
				if _, err := e.pool.Exec(e.ctx, `DROP TRIGGER fail_node ON trace_nodes`); err != nil {
					t.Fatal(err)
				}
				if _, coverage, err := i.ImportClosed(e.ctx, e.id); err != nil || coverage != "complete" {
					t.Fatal(coverage, err)
				}
			}
		})
	}
}
