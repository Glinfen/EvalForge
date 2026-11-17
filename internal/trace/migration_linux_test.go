//go:build integration

package trace_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"agentcontrolplane/internal/artifacts"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	traceingest "agentcontrolplane/internal/trace"
	"agentcontrolplane/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

func TestTraceSchemaUpgradeAndLegacyPayloadRecovery(t *testing.T) {
	pool, ctx := testutil.Database(t)
	river, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = river.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, 9); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	svc := &service.Service{Pool: pool, DataRoot: root}
	_, profile, task, attempt := testutil.HistoricalV2Attempt(t, pool, ctx)
	e := environment{pool: pool, ctx: ctx, id: attempt.ID, root: filepath.Join(root, "mvp", "attempt", attempt.ID), s: svc}
	if err := os.MkdirAll(filepath.Join(e.root, "shared", "snapshots", "test"), 0750); err != nil {
		t.Fatal(err)
	}
	// Schema 9 already bound trace artifacts to an execution session and its
	// initial grade. Populate those historical rows before exercising the upgrade.
	ev, grade := uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO evaluator_revisions(id,name,revision,code_sha256,image,config,requirements,metrics,timeout_ms)
		VALUES($1,'legacy','1',$2,$3,'{}','{}','["task.pass"]',1000)`, ev, task.InputSHA256, profile.Config.ExecutorImage); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO grade_runs(id,attempt_id,evaluator_revision_id,input_manifest,input_sha256,trigger,state)
		VALUES($1,$2,$3,'{}',$4,'initial','running')`, grade, e.id, ev, task.InputSHA256); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO execution_sessions(owner_kind,owner_id,attempt_id,initial_grade_id,deployment_id,supervisor_name,trial_id,input_sha256,executor_image,resource_plan,resource_plan_sha256)
		VALUES('attempt',$1,$1,$2,'mvp',$5,$5,$3,$4,'{}',$3)`, e.id, grade, task.InputSHA256, profile.Config.ExecutorImage, e.id); err != nil {
		t.Fatal(err)
	}
	source, path := "native:legacy:epoch-1", "shared/snapshots/test/legacy.jsonl"
	lines := [][]byte{}
	data := []byte{}
	for seq := int64(0); seq < 57; seq++ {
		number := "1e-7"
		if seq == 0 {
			number = "0.125"
		}
		line := []byte(strings.Replace(string(event(e.id, source, seq)), `{"content":"ok"}`, `{"metric":`+number+`}`, 1))
		lines = append(lines, line)
		data = append(data, line...)
	}
	write(t, e.root, path, data)
	info, err := os.Stat(filepath.Join(e.root, path))
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	identity := fmt.Sprintf("%s/%d:%d", source, stat.Dev, stat.Ino)
	prefix := []byte{}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `INSERT INTO trace_streams(attempt_id,next_ingest_seq) VALUES($1,56)`, e.id); err != nil {
		t.Fatal(err)
	}
	for n, line := range lines[:55] {
		canonical, err := domain.CanonicalJSON(json.RawMessage(line))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO trace_events(attempt_id,source_id,source_seq,ingest_seq,sha256,payload) VALUES($1,$2,$3,$4,$5,$6)`, e.id, source, n, n+1, domain.SHA256(canonical), canonical); err != nil {
			t.Fatal(err)
		}
		prefix = append(prefix, line...)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO trace_offsets(attempt_id,source_id,file_identity,byte_offset,prefix_sha256) VALUES($1,$2,$3,$4,$5)`, e.id, source, identity, len(prefix), domain.SHA256(prefix)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	c := candidate(t, e, "trace_manifest", []byte(`{"schema":"acp.collection/1","attempt_id":"`+e.id+`"}`))
	a := c.Artifact
	a.State = "published"
	if err = artifacts.Publish(e.root, c.SourcePath, a); err != nil {
		t.Fatal(err)
	}
	if err = store.RegisterArtifact(ctx, pool, a); err != nil {
		t.Fatal(err)
	}
	latest := ""
	for n, coverage := range []string{"gapped", "complete"} {
		latest = uuid.NewString()
		if _, err = pool.Exec(ctx, `INSERT INTO trace_revisions(id,attempt_id,native_manifest_sha256,converter_revision,atif_schema,artifact_id,artifact_sha256,coverage,created_at) VALUES($1,$2,$3,'legacy','unavailable',$4,$5,$6,'2026-01-01'::timestamptz + $7::int*interval '1 second')`, latest, e.id, strings.Repeat("a", 64), a.ID, a.SHA256, coverage, n); err != nil {
			t.Fatal(err)
		}
	}
	if err = store.New(pool).CollectionStatus(ctx, e.id, "complete", "complete", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	preserved, err := domain.CanonicalJSON(json.RawMessage(lines[2]))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO trace_event_payloads(attempt_id,source_id,source_seq,canonical_payload) VALUES($1,$2,2,$3)`, e.id, source, string(preserved)); err != nil {
		t.Fatal(err)
	}
	if err = platform.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err = platform.CheckSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var current string
	if err = pool.QueryRow(ctx, `SELECT trace_revision_id FROM trace_collections WHERE attempt_id=$1`, e.id).Scan(&current); err != nil || current != latest {
		t.Fatal("migration did not preserve latest revision", current, latest, err)
	}
	// Legacy JSONB which still authenticates is readable; lost spelling must
	// produce an explicit 409, never a payload accompanied by the wrong hash.
	if page, err := svc.TraceEvents(ctx, e.id, 0, 1); err != nil || len(page.Items) != 1 {
		t.Fatal(page, err)
	}
	_, err = svc.TraceEvents(ctx, e.id, 1, 1)
	var problem *service.Error
	if !errors.As(err, &problem) || problem.Status != 409 || problem.Code != "evidence_unavailable" {
		t.Fatal("legacy mismatch not explicit", err)
	}
	if page, err := svc.TraceEvents(ctx, e.id, 2, 1); err != nil || len(page.Items) != 1 || string(page.Items[0].Payload) != string(preserved) {
		t.Fatal("schema 13 receipt lost during upgrade", page, err)
	}
	i := traceingest.Importer{Pool: pool, Root: e.root}
	for n := 0; n < 2; n++ {
		src := domain.TraceSource{SourceID: source, Identity: source, Path: path}
		if err = i.Source(ctx, e.id, &src, false); err != nil {
			t.Fatal(err)
		}
		page, err := svc.TraceEvents(ctx, e.id, 0, 100)
		if err != nil || len(page.Items) != 57 || page.NextCursor != 57 || len(page.Sources) != 1 || page.Sources[0].ByteOffset != int64(len(data)) || page.Sources[0].SHA256 != domain.SHA256(data) {
			t.Fatal("legacy replay lost or duplicated events", page, err)
		}
		for n, ev := range page.Items {
			canonical, _ := domain.CanonicalJSON(json.RawMessage(lines[n]))
			if string(ev.Payload) != string(canonical) || ev.SHA256 != domain.SHA256(canonical) {
				t.Fatal("original event changed", ev)
			}
		}
	}
	var inline, legacy int
	if err := pool.QueryRow(ctx, `SELECT count(canonical_payload),(SELECT count(*) FROM trace_event_payloads WHERE attempt_id=$1) FROM trace_events WHERE attempt_id=$1`, e.id).Scan(&inline, &legacy); err != nil || inline != 2 || legacy != 55 {
		t.Fatal("unexpected evidence placement after replay", inline, legacy, err)
	}
	if missing, err := store.New(pool).TracePayloadsMissing(ctx, e.id, source); err != nil || missing {
		t.Fatal("evidence still missing after replay", missing, err)
	}
	for _, sql := range []string{`UPDATE trace_event_payloads SET canonical_payload='{}' WHERE attempt_id=$1`, `DELETE FROM trace_event_payloads WHERE attempt_id=$1`, `UPDATE trace_events SET canonical_payload='{}' WHERE attempt_id=$1 AND canonical_payload IS NOT NULL`, `DELETE FROM trace_events WHERE attempt_id=$1 AND canonical_payload IS NOT NULL`} {
		if _, err := pool.Exec(ctx, sql, e.id); err == nil {
			t.Fatal("canonical evidence is mutable")
		}
	}
}
