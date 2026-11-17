//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/platform"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"agentcontrolplane/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func mustSQL(t *testing.T, p *pgxpool.Pool, ctx context.Context, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}
func rejectSQL(t *testing.T, p *pgxpool.Pool, ctx context.Context, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(ctx, sql, args...); err == nil {
		t.Fatalf("invalid mutation accepted: %s", sql)
	}
}
func readV2(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/vnext/protocol/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func v2Catalog(t *testing.T, p *pgxpool.Pool, ctx context.Context) (domain.DatasetV2, domain.ProfileV2) {
	t.Helper()
	st := store.New(p)
	parsed, err := domain.ParseDataset(readV2(t, "dataset.json"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := st.SeedDatasetV2(ctx, parsed.(domain.ManifestV2), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err = domain.ParseProfile(readV2(t, "profile.json"), "fake")
	if err != nil {
		t.Fatal(err)
	}
	profile, err := st.SeedProfileV2(ctx, domain.ProfileV2{Name: "fake-v2", Revision: "1", Config: parsed.(domain.ProfileConfigV2), SourceKind: "fake", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return d, profile
}
func v2TaskAttempt(t *testing.T, p *pgxpool.Pool, ctx context.Context, d domain.DatasetV2, profile domain.ProfileV2) (domain.Task, domain.Attempt) {
	t.Helper()
	task, err := store.New(p).CreateTaskV2(ctx, d.ID, d.Manifest.Tasks[0].ID, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	a, err := store.CreateAttempt(ctx, tx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return task, a
}
func newEvaluator(t *testing.T, p *pgxpool.Pool, ctx context.Context) string {
	id := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO evaluator_revisions(id,name,revision,code_sha256,image,config,requirements,metrics,timeout_ms) VALUES($1,'fixture',$4,$2,$3,'{}','{}','["task.pass"]',1000)`, id, strings.Repeat("a", 64), "sha256:"+strings.Repeat("a", 64), id)
	return id
}
func newGrade(t *testing.T, p *pgxpool.Pool, ctx context.Context, attempt, evaluator, trigger string, parent *string) string {
	id := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO grade_runs(id,attempt_id,evaluator_revision_id,input_manifest,input_sha256,trigger,parent_id,state) VALUES($1,$2,$3,'{}',$4,$5,$6,'running')`, id, attempt, evaluator, strings.Repeat("a", 64), trigger, parent)
	return id
}
func session(t *testing.T, p *pgxpool.Pool, ctx context.Context, a, grade string) {
	mustSQL(t, p, ctx, `INSERT INTO execution_sessions(owner_kind,owner_id,attempt_id,initial_grade_id,deployment_id,supervisor_name,trial_id,input_sha256,executor_image,resource_plan,resource_plan_sha256) VALUES('attempt',$1,$1,$2,'mvp',$5,$5,$3,$4,'{}',$3)`, a, grade, strings.Repeat("a", 64), "sha256:"+strings.Repeat("a", 64), a)
}
func publishScore(t *testing.T, p *pgxpool.Pool, ctx context.Context, attempt, grade string) string {
	id := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,status,value_type,value,source,producer_revision,evidence) VALUES($1,$2,'task.pass','1','attempt',$3,'valid','boolean','true','verifier','fixture',$4)`, id, grade, attempt, `[{"kind":"input_manifest","id":"fixture","sha256":"`+strings.Repeat("a", 64)+`","pointer":""}]`)
	return id
}

func TestVNextMigratePopulatedV1(t *testing.T) {
	p, ctx := integrationPool(t)
	historical := fstest.MapFS{}
	for _, name := range []string{"00001_mvp.sql", "00002_execution_deployment.sql", "00003_launch_intent.sql"} {
		raw, err := migrations.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		historical[name] = &fstest.MapFile{Data: raw}
	}
	db := stdlib.OpenDBFromPool(p)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, historical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	d, profile, task, attempt := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	hash := strings.Repeat("a", 64)
	mustSQL(t, p, ctx, `INSERT INTO dataset_versions(id,name,version,manifest_sha256,source_sha256,manifest_json) VALUES($1,'old','1',$2,$2,'{}')`, d, hash)
	mustSQL(t, p, ctx, `INSERT INTO agent_profiles(id,name,revision,config_json,config_sha256,runner_image_id,source_kind) VALUES($1,'old','1','{}',$2,$3,'fake')`, profile, hash, "sha256:"+hash)
	mustSQL(t, p, ctx, `INSERT INTO tasks(id,dataset_version_id,case_id,profile_id,input_snapshot,input_sha256) VALUES($1,$2,'old',$3,'{}',$4)`, task, d, profile, hash)
	mustSQL(t, p, ctx, `INSERT INTO attempts(id,task_id,ordinal,state,verdict,finished_at,result_json) VALUES($1,$2,1,'succeeded','passed',now(),'{"cost_usd":"0.10"}')`, attempt, task)
	var before, after string
	if err = p.QueryRow(ctx, `SELECT (to_jsonb(a))::text FROM attempts a WHERE id=$1`, attempt).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = platform.Migrate(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err = platform.CheckSchema(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `SELECT (to_jsonb(a)-'protocol_major')::text FROM attempts a WHERE id=$1`, attempt).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("historical evidence changed")
	}
	a, err := store.New(p).Attempt(ctx, attempt)
	if err != nil || a.ProtocolMajor != 1 || a.Verdict != domain.Passed {
		t.Fatalf("legacy read: %+v %v", a, err)
	}
	rejectSQL(t, p, ctx, `INSERT INTO attempts(id,task_id,ordinal,state,finished_at) VALUES($1,$2,2,'succeeded',now())`, uuid.NewString(), task)
	rejectSQL(t, p, ctx, `UPDATE attempts SET verdict='failed' WHERE id=$1`, attempt)
	var count int
	if err = p.QueryRow(ctx, `SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied`, migrations.Version).Scan(&count); err != nil || count != 1 {
		t.Fatalf("non-idempotent migration: %d %v", count, err)
	}
	// Downgrade fails atomically, retaining the new schema and all old records.
	full, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = full.Down(ctx); err == nil {
		t.Fatal("destructive v2 down accepted")
	}
	if err = platform.CheckSchema(ctx, p); err != nil {
		t.Fatal(err)
	}
}

func TestVNextIndependentExecutionAndScores(t *testing.T) {
	p, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, profile := v2Catalog(t, p, ctx)
	st := store.New(p)
	evaluator := newEvaluator(t, p, ctx)
	for _, state := range []domain.State{domain.Succeeded, domain.TimedOut, domain.Cancelled} {
		t.Run(string(state), func(t *testing.T) {
			task, a := v2TaskAttempt(t, p, ctx, d, profile)
			grade := newGrade(t, p, ctx, a.ID, evaluator, "initial", nil)
			session(t, p, ctx, a.ID, grade)
			if a.ProtocolMajor != 2 {
				t.Fatal("attempt did not inherit version")
			}
			if _, err := runner.NewExecution(task, a); err == nil {
				t.Fatal("v2 entered v1 runtime")
			}
			rejectSQL(t, p, ctx, `UPDATE attempts SET protocol_major=1 WHERE id=$1`, a.ID)
			rejectSQL(t, p, ctx, `UPDATE attempts SET state='succeeded',verdict='passed',finished_at=now() WHERE id=$1`, a.ID)
			if state == domain.Cancelled {
				if err := st.RequestCancellation(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
				rejectSQL(t, p, ctx, `UPDATE attempts SET state='succeeded',finished_at=now() WHERE id=$1`, a.ID)
			}
			mustSQL(t, p, ctx, `UPDATE execution_sessions SET launch_requested_at=now(),deadline=now()+interval '3 seconds',resources_stopped_at=now() WHERE owner_id=$1`, a.ID)
			rejectSQL(t, p, ctx, `UPDATE execution_sessions SET deadline=deadline+interval '1 second' WHERE owner_id=$1`, a.ID)
			if err := st.Finish(ctx, a.ID, state, domain.NotRun, nil, json.RawMessage(`{"protocol_version":"2.0"}`), json.RawMessage(`[]`)); err != nil {
				t.Fatal(err)
			}
			score := publishScore(t, p, ctx, a.ID, grade)
			rejectSQL(t, p, ctx, `UPDATE scores SET value='false' WHERE id=$1`, score)
			rejectSQL(t, p, ctx, `DELETE FROM scores WHERE id=$1`, score)
			rejectSQL(t, p, ctx, `INSERT INTO scores SELECT $2,grade_run_id,metric_key,metric_version,target_kind,target_key,target_ref,status,reason_code,value_type,value,unit,source,producer_revision,evidence,explanation,created_at FROM scores WHERE id=$1`, score, uuid.NewString())
			mustSQL(t, p, ctx, `UPDATE grade_runs SET state='succeeded',finished_at=now() WHERE id=$1`, grade)
			rejectSQL(t, p, ctx, `UPDATE grade_runs SET input_manifest='{"changed":true}' WHERE id=$1`, grade)
			rejectSQL(t, p, ctx, `UPDATE attempts SET state='failed',error_category='changed' WHERE id=$1`, a.ID)
			var pass bool
			var verdict string
			if err := p.QueryRow(ctx, `SELECT (s.value#>>'{}')::boolean,a.verdict FROM scores s JOIN grade_runs g ON g.id=s.grade_run_id JOIN attempts a ON a.id=g.attempt_id WHERE s.id=$1`, score).Scan(&pass, &verdict); err != nil || !pass || verdict != "not_run" {
				t.Fatalf("execution/score coupling: %v", err)
			}
			// A failed independent regrade leaves both execution and first score intact.
			next := newGrade(t, p, ctx, a.ID, evaluator, "regrade", &grade)
			mustSQL(t, p, ctx, `INSERT INTO execution_sessions(owner_kind,owner_id,attempt_id,grade_run_id,deployment_id,supervisor_name,trial_id,input_sha256,executor_image,resource_plan,resource_plan_sha256) VALUES('grade',$1,$2,$1,'mvp',$5,$5,$3,$4,'{}',$3)`, next, a.ID, strings.Repeat("a", 64), profile.Config.ExecutorImage, next)
			mustSQL(t, p, ctx, `UPDATE execution_sessions SET resources_stopped_at=now() WHERE owner_kind='grade' AND owner_id=$1`, next)
			mustSQL(t, p, ctx, `UPDATE grade_runs SET state='failed',error_category='verifier_error',finished_at=now() WHERE id=$1`, next)
			var n int
			p.QueryRow(ctx, `SELECT count(*) FROM attempts WHERE task_id=$1`, task.ID).Scan(&n)
			if n != 1 {
				t.Fatal("regrade created attempt")
			}
		})
	}
	// The initial verifier can fail even if agent completed successfully.
	_, a := v2TaskAttempt(t, p, ctx, d, profile)
	g := newGrade(t, p, ctx, a.ID, evaluator, "initial", nil)
	session(t, p, ctx, a.ID, g)
	rejectSQL(t, p, ctx, `UPDATE attempts SET state='succeeded',finished_at=now() WHERE id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE execution_sessions SET resources_stopped_at=now() WHERE owner_id=$1`, a.ID)
	if err := st.Finish(ctx, a.ID, domain.Succeeded, domain.NotRun, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	mustSQL(t, p, ctx, `UPDATE grade_runs SET state='failed',error_category='verifier_error',finished_at=now() WHERE id=$1`, g)
	rejectSQL(t, p, ctx, `UPDATE grade_runs SET state='running',finished_at=NULL WHERE id=$1`, g)
	// v1 catalog and HTTP service boundaries never reinterpret the v2 profile.
	if _, err := st.Profile(ctx, profile.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("v2 leaked into v1 profile")
	}
	if _, err := st.Dataset(ctx, d.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("v2 leaked into v1 dataset")
	}
	svc := service.Service{Pool: p}
	if _, err := svc.Cancel(ctx, a.ID); err == nil {
		t.Fatal("v1 cancellation accepted v2")
	}
	if _, err := svc.Attempt(ctx, a.ID); err == nil {
		t.Fatal("v1 attempt view accepted v2")
	}
}

func TestVNextConcurrentAttemptAndTraceConstraints(t *testing.T) {
	p, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, profile := v2Catalog(t, p, ctx)
	task, err := store.New(p).CreateTaskV2(ctx, d.ID, d.Manifest.Tasks[0].ID, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	out := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tx, err := p.Begin(ctx)
			if err != nil {
				out <- err
				return
			}
			defer tx.Rollback(ctx)
			_, err = store.CreateAttempt(ctx, tx, task.ID)
			if err == nil {
				err = tx.Commit(ctx)
			}
			out <- err
		}()
	}
	close(start)
	wg.Wait()
	close(out)
	success, conflict := 0, 0
	for err := range out {
		if err == nil {
			success++
		} else if errors.Is(err, store.ErrConflict) {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("concurrency: %d %d", success, conflict)
	}
	attempts, err := store.New(p).Attempts(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := attempts[0]
	mustSQL(t, p, ctx, `UPDATE attempts SET state='running' WHERE id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE attempts SET state='cleanup_required' WHERE id=$1`, a.ID)
	rejectSQL(t, p, ctx, `INSERT INTO attempts(id,task_id,ordinal,protocol_major) VALUES($1,$2,2,2)`, uuid.NewString(), task.ID)
	rejectSQL(t, p, ctx, `UPDATE attempts SET state='running' WHERE id=$1`, a.ID)
	mustSQL(t, p, ctx, `INSERT INTO trace_streams(attempt_id) VALUES($1)`, a.ID)
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO trace_events(attempt_id,source_id,source_seq,ingest_seq,sha256,payload) VALUES($1,'stdout',1,1,$2,'{}')`, a.ID, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO trace_offsets(attempt_id,source_id,file_identity,byte_offset) VALUES($1,'stdout','inode-1',42)`, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx.Rollback(ctx)
	var n int
	p.QueryRow(ctx, `SELECT (SELECT count(*) FROM trace_events)+(SELECT count(*) FROM trace_offsets)`).Scan(&n)
	if n != 0 {
		t.Fatal("trace offset/event rollback split")
	}
	mustSQL(t, p, ctx, `INSERT INTO trace_events(attempt_id,source_id,source_seq,ingest_seq,sha256,payload) VALUES($1,'stdout',1,1,$2,'{}')`, a.ID, strings.Repeat("a", 64))
	rejectSQL(t, p, ctx, `INSERT INTO trace_events(attempt_id,source_id,source_seq,ingest_seq,sha256,payload) VALUES($1,'stdout',1,2,$2,'{}')`, a.ID, strings.Repeat("b", 64))
	rejectSQL(t, p, ctx, `INSERT INTO trace_events(attempt_id,source_id,source_seq,ingest_seq,sha256,payload) VALUES($1,'other',1,1,$2,'{}')`, a.ID, strings.Repeat("a", 64))
	rejectSQL(t, p, ctx, `UPDATE trace_events SET payload='{"edited":true}' WHERE attempt_id=$1`, a.ID)
}

func TestVNextFrozenMembershipAndEvidence(t *testing.T) {
	p, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, profile := v2Catalog(t, p, ctx)
	task, a := v2TaskAttempt(t, p, ctx, d, profile)
	g := newGrade(t, p, ctx, a.ID, newEvaluator(t, p, ctx), "initial", nil)
	session(t, p, ctx, a.ID, g)
	exp := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO experiments(id,dataset_version_id,profile_ids,evaluation_protocol,source_kind,plan) VALUES($1,$2,$3,'{}','fake','{}')`, exp, d.ID, []string{profile.ID})
	mustSQL(t, p, ctx, `INSERT INTO experiment_samples(experiment_id,task_id,case_id,profile_id) VALUES($1,$2,$3,$4)`, exp, task.ID, task.CaseID, profile.ID)
	rejectSQL(t, p, ctx, `UPDATE experiment_samples SET repeat_index=2 WHERE experiment_id=$1`, exp)
	mustSQL(t, p, ctx, `UPDATE experiments SET sealed=true WHERE id=$1`, exp)
	rejectSQL(t, p, ctx, `UPDATE experiments SET plan='{"changed":true}' WHERE id=$1`, exp)
	rejectSQL(t, p, ctx, `INSERT INTO experiment_samples(experiment_id,task_id,case_id,profile_id) VALUES($1,$2,$3,$4)`, exp, uuid.NewString(), task.CaseID, profile.ID)
	artifact := uuid.NewString()
	hash := strings.Repeat("a", 64)
	mustSQL(t, p, ctx, `INSERT INTO artifacts(id,owner_kind,owner_id,role,relative_path,size,sha256,state,redaction_version) VALUES($1,'attempt',$2,'raw_trace','published/trace.json',2,$3,'staged','1')`, artifact, a.ID, hash)
	evidence := `[{"kind":"artifact","id":"` + artifact + `","sha256":"` + hash + `","pointer":""}]`
	sql := `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,status,value_type,value,source,producer_revision,evidence) VALUES($1,$2,'task.pass','1','attempt',$3,'valid','boolean','true','verifier','1',$4)`
	rejectSQL(t, p, ctx, sql, uuid.NewString(), g, a.ID, evidence)
	mustSQL(t, p, ctx, `UPDATE artifacts SET state='published' WHERE id=$1`, artifact)
	mustSQL(t, p, ctx, sql, uuid.NewString(), g, a.ID, evidence)
	rejectSQL(t, p, ctx, `UPDATE artifacts SET sha256=$2 WHERE id=$1`, artifact, strings.Repeat("b", 64))
	rejectSQL(t, p, ctx, `UPDATE artifacts SET state='staged' WHERE id=$1`, artifact)
	mustSQL(t, p, ctx, `INSERT INTO execution_resources(owner_kind,owner_id,resource_key,kind,compose_project,role,expected_labels) VALUES('attempt',$1,'agent','container','fixed-project','agent','{}')`, a.ID)
	rejectSQL(t, p, ctx, `UPDATE execution_resources SET actual_id='unverified',state='created' WHERE owner_id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE execution_resources SET actual_id='verified-container',validated_at=now(),state='created' WHERE owner_id=$1`, a.ID)
	rejectSQL(t, p, ctx, `UPDATE execution_resources SET actual_id='replacement' WHERE owner_id=$1`, a.ID)
	rejectSQL(t, p, ctx, `DELETE FROM execution_resources WHERE owner_id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE execution_resources SET state='stopped' WHERE owner_id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE execution_resources SET state='removed' WHERE owner_id=$1`, a.ID)
	rejectSQL(t, p, ctx, `DELETE FROM execution_resources WHERE owner_id=$1`, a.ID)
	report := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO assessments(id,experiment_id,rules_version,cutoff,manifest,manifest_sha256,partial) VALUES($1,$2,'1',now(),'{}',$3,false)`, report, exp, hash)
	mustSQL(t, p, ctx, `INSERT INTO assessment_items(assessment_id,experiment_id,task_id,attempt_id,grade_run_id,materialized) VALUES($1,$2,$3,$4,$5,'{}')`, report, exp, task.ID, a.ID, g)
	rejectSQL(t, p, ctx, `UPDATE assessments SET state='sealed' WHERE id=$1`, report)
	mustSQL(t, p, ctx, `UPDATE execution_sessions SET resources_stopped_at=now() WHERE owner_id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE attempts SET state='succeeded',finished_at=now() WHERE id=$1`, a.ID)
	mustSQL(t, p, ctx, `UPDATE grade_runs SET state='succeeded',finished_at=now() WHERE id=$1`, g)
	mustSQL(t, p, ctx, `UPDATE assessments SET state='sealed' WHERE id=$1`, report)
	rejectSQL(t, p, ctx, `UPDATE assessments SET manifest='{"changed":true}' WHERE id=$1`, report)
	rejectSQL(t, p, ctx, `UPDATE assessment_items SET materialized='{"changed":true}' WHERE assessment_id=$1`, report)
	rejectSQL(t, p, ctx, `INSERT INTO assessments(id,experiment_id,rules_version,cutoff,manifest,manifest_sha256,partial,state) VALUES($1,$2,'1',now(),'{}',$3,false,'sealed')`, uuid.NewString(), exp, hash)
	bad, revision := uuid.NewString(), uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO bad_cases(id,task_id,status) VALUES($1,$2,'open')`, bad, task.ID)
	mustSQL(t, p, ctx, `INSERT INTO bad_case_revisions(id,bad_case_id,assessment_id,attempt_id,evidence,annotation) VALUES($1,$2,$3,$4,$5,'{}')`, revision, bad, report, a.ID, evidence)
	mustSQL(t, p, ctx, `UPDATE bad_cases SET status='triaged',current_revision_id=$2 WHERE id=$1`, bad, revision)
	rejectSQL(t, p, ctx, `UPDATE bad_case_revisions SET annotation='{"changed":true}' WHERE id=$1`, revision)
}

func TestRepeatMigrationPreservesSingleRunAssessment(t *testing.T) {
	p, ctx := integrationPool(t)
	db := stdlib.OpenDBFromPool(p)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, 14); err != nil {
		t.Fatal(err)
	}
	d, profile, task, _ := testutil.HistoricalV2Attempt(t, p, ctx)
	id := uuid.NewString()
	mustSQL(t, p, ctx, `INSERT INTO experiments(id,dataset_version_id,profile_ids,evaluation_protocol,source_kind,plan)
		VALUES($1,$2,$3,'{}','fake','{"repeat_count":1}')`, id, d.ID, []string{profile.ID})
	mustSQL(t, p, ctx, `INSERT INTO experiment_samples(experiment_id,task_id,case_id,profile_id) VALUES($1,$2,$3,$4)`, id, task.ID, task.CaseID, profile.ID)
	mustSQL(t, p, ctx, `UPDATE experiments SET sealed=true WHERE id=$1`, id)
	s := &service.Service{Pool: p}
	fixed, err := s.CreateAssessment(ctx, "single-run", service.AssessmentInput{ExperimentID: id, Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.Assessment(ctx, fixed.Body.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := s.Assessment(ctx, fixed.Body.ID)
	if err != nil || !reflect.DeepEqual(before, after) || after.Manifest.RulesVersion != "acp-aggregate-1" || after.Summaries[profile.ID].Repeats != nil {
		t.Fatal("schema 14 assessment changed", err)
	}
	file, err := s.AssessmentExport(ctx, fixed.Body.ID, "json")
	if err != nil || !strings.Contains(string(file.Data), `"dataset_role": "unrecorded"`) || !strings.Contains(string(file.Data), before.ManifestSHA256) {
		t.Fatal("historical export lost its frozen digest or inferred a dataset role", err)
	}
	plan, err := s.Experiment(ctx, id)
	if err != nil || plan.Plan.RepeatCount != 1 || plan.Plan.RepeatPolicy != nil {
		t.Fatal("historical repeat plan changed", err)
	}
	samples, err := store.New(p).AssessmentSamples(ctx, id)
	if err != nil || len(samples) != 1 || samples[0].RepeatIndex != 1 || samples[0].Task.InputSHA256 != task.InputSHA256 {
		t.Fatal("historical membership changed", err)
	}
}

func TestVNextScoreEvidenceTypes(t *testing.T) {
	p, ctx := integrationPool(t)
	if err := platform.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, profile := v2Catalog(t, p, ctx)
	_, a := v2TaskAttempt(t, p, ctx, d, profile)
	g := newGrade(t, p, ctx, a.ID, newEvaluator(t, p, ctx), "initial", nil)
	hash := strings.Repeat("a", 64)
	for name, evidence := range map[string]string{
		"null_fields":   `[{"kind":null,"id":null,"sha256":null}]`,
		"missing_kind":  `[{"id":"fixture","sha256":"` + hash + `"}]`,
		"missing_id":    `[{"kind":"input_manifest","sha256":"` + hash + `"}]`,
		"missing_hash":  `[{"kind":"input_manifest","id":"fixture"}]`,
		"array_element": `[["kind","id","sha256"]]`,
		"null_element":  `[null]`,
		"number_id":     `[{"kind":"event","id":42,"sha256":"` + hash + `"}]`,
		"number_hash":   `[{"kind":"event","id":"fixture","sha256":` + strings.Repeat("9", 64) + `}]`,
		"empty_id":      `[{"kind":"error","id":"","sha256":"` + hash + `"}]`,
		"invalid_kind":  `[{"kind":"unknown","id":"fixture","sha256":"` + hash + `"}]`,
		"invalid_hash":  `[{"kind":"input_manifest","id":"fixture","sha256":"bad"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := p.Exec(ctx, `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,status,value_type,value,source,producer_revision,evidence) VALUES($1,$2,'task.pass','1','attempt',$3,'valid','boolean','true','verifier','fixture',$4)`, uuid.NewString(), g, a.ID, evidence)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.Message != "invalid evidence reference" {
				t.Fatalf("expected evidence rejection, got %v", err)
			}
		})
	}
	// The same row with a valid reference remains writable.
	publishScore(t, p, ctx, a.ID, g)
}

func TestVNextEvidenceGuardsUpgradeFromV4(t *testing.T) {
	p, ctx := integrationPool(t)
	historical := fstest.MapFS{}
	for _, name := range []string{"00001_mvp.sql", "00002_execution_deployment.sql", "00003_launch_intent.sql", "00004_vnext.sql"} {
		raw, err := migrations.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		historical[name] = &fstest.MapFile{Data: raw}
	}
	db := stdlib.OpenDBFromPool(p)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, historical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, _, a := testutil.HistoricalV2Attempt(t, p, ctx)
	g := newGrade(t, p, ctx, a.ID, newEvaluator(t, p, ctx), "initial", nil)
	session(t, p, ctx, a.ID, g)
	score := publishScore(t, p, ctx, a.ID, g)
	mustSQL(t, p, ctx, `INSERT INTO execution_resources(owner_kind,owner_id,resource_key,kind,compose_project,role,expected_labels,actual_id,validated_at,state) VALUES('attempt',$1,'agent','container','fixed-project','agent','{}','verified-container',now(),'created')`, a.ID)
	var before, after string
	snapshot := `SELECT jsonb_build_object('score',(SELECT to_jsonb(s) FROM scores s WHERE id=$1),'resource',(SELECT to_jsonb(r) FROM execution_resources r WHERE owner_id=$2))::text`
	if err = p.QueryRow(ctx, snapshot, score, a.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	// Reproduce both schema-4 loopholes, then roll back their effects.
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	insert := `INSERT INTO scores(id,grade_run_id,metric_key,metric_version,target_kind,target_key,status,value_type,value,source,producer_revision,evidence) VALUES($1,$2,'review.evidence','1','attempt',$3,'valid','boolean','true','verifier','fixture','[{"kind":null,"id":null,"sha256":null}]')`
	if _, err = tx.Exec(ctx, insert, uuid.NewString(), g, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM execution_resources WHERE owner_id=$1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = platform.Migrate(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err = platform.CheckSchema(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, snapshot, score, a.ID).Scan(&after); err != nil || before != after {
		t.Fatalf("migration changed existing evidence: %v", err)
	}
	for _, mutation := range []struct {
		query string
		args  []any
	}{
		{insert, []any{uuid.NewString(), g, a.ID}},
		{`DELETE FROM execution_resources WHERE owner_id=$1`, []any{a.ID}},
	} {
		_, err = p.Exec(ctx, mutation.query, mutation.args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("schema-4 loophole still open: %v", err)
		}
	}
}
