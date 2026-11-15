//go:build integration

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	traceingest "agentcontrolplane/internal/trace"
	"github.com/google/uuid"
)

type badCaseFixture struct {
	e         *executionEnvV2
	in        service.BadCaseInput
	partialID string
	trace     domain.TraceRevision
}

func newBadCaseFixture(t *testing.T) *badCaseFixture {
	t.Helper()
	e, result := gradeFixture(t, "succeeded", false)
	partialInput := assessmentInput(t, e)
	partialInput.Partial = true
	partial := assessmentReport(t, e, "case-partial", partialInput)
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	finishAssessmentRule(t, e, "0.10")
	assessment := assessmentReport(t, e, "case-assessment", assessmentInput(t, e))
	traces, err := e.s.TraceRevisions(e.ctx, e.e.Attempt.ID, "")
	if err != nil || len(traces) != 1 {
		t.Fatal(traces, err)
	}
	nodes, err := e.s.TraceNodes(e.ctx, traces[0].ID, service.NodeQuery{Limit: 10})
	if err != nil || len(nodes.Items) == 0 {
		t.Fatal(nodes, err)
	}
	grade, err := e.s.Grade(e.ctx, e.e.Run.InitialGradeID, "", 100)
	if err != nil || len(grade.Scores) != 1 {
		t.Fatal(grade, err)
	}
	in := service.BadCaseInput{AttemptID: e.e.Attempt.ID, AssessmentID: assessment.ID, TraceRevisionID: traces[0].ID, NodeKey: nodes.Items[0].NodeKey, ScoreID: grade.Scores[0].ID, Category: "agent_behavior", Notes: "观察到的工具行为需要人工确认"}
	return &badCaseFixture{e: e, in: in, partialID: partial.ID, trace: traces[0].TraceRevision}
}
func createBadCase(t *testing.T, f *badCaseFixture, key string) service.BadCaseCreated {
	t.Helper()
	v, err := f.e.s.CreateBadCase(f.e.ctx, key, f.in)
	if err != nil {
		t.Fatal(err)
	}
	return v.Body
}
func badCaseStatus(t *testing.T, err error, want int) {
	t.Helper()
	var v *service.Error
	if !errors.As(err, &v) || v.Status != want {
		t.Fatalf("want %d, got %v", want, err)
	}
}
func badCaseHTTP(t *testing.T, s *api.Server, method, path, key string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer case-fixture-token")
	if method == "POST" || method == "PATCH" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	return w
}

func TestBadCaseHTTPRevisionExportAndUnavailableEvidence(t *testing.T) {
	f := newBadCaseFixture(t)
	e := f.e
	srv, err := api.NewServer("case-fixture-token", e.s, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	f.in.Notes = "定位 src/main.go:12; token=PRIVATE_TOKEN; credential_ref=PRIVATE_REF; /data/private/owner; D:\\private\\run; case-fixture-token"
	w := badCaseHTTP(t, srv, "POST", "/api/v2/bad-cases", "save-case", f.in, 202)
	var created service.BadCaseCreated
	if err = json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	first := badCaseHTTP(t, srv, "GET", created.URL, "", nil, 200)
	var old service.BadCaseView
	if err = json.Unmarshal(first.Body.Bytes(), &old); err != nil {
		t.Fatal(err)
	}
	if old.Source.TraceRevisionID != f.trace.ID || old.Source.Target == nil || old.Source.Target.NodeKey != f.in.NodeKey || old.Source.AssessmentID != f.in.AssessmentID || old.Source.ScoreID != f.in.ScoreID || len(old.Evidence) < 2 {
		t.Fatal(old)
	}
	for _, ref := range old.Evidence {
		if ref.Availability != "available" || strings.Contains(ref.URL, "/data/") {
			t.Fatal(ref)
		}
	}
	for _, secret := range []string{"PRIVATE_TOKEN", "PRIVATE_REF", "/data/private", `D:\private`, "case-fixture-token", "credential_ref\""} {
		if strings.Contains(first.Body.String(), secret) {
			t.Fatal("private content in view", secret)
		}
	}
	var stored string
	if err = e.s.Pool.QueryRow(e.ctx, `SELECT annotation->>'notes' FROM bad_case_revisions WHERE id=$1`, created.RevisionID).Scan(&stored); err != nil || strings.Contains(stored, "PRIVATE_TOKEN") || strings.Contains(stored, "case-fixture-token") {
		t.Fatal("raw credential persisted", err)
	}
	status, category, notes := "triaged", "tool", "已确认参数处理问题，保留原评分"
	patch := service.BadCasePatch{ExpectedRevisionID: created.RevisionID, Status: &status, Category: &category, Notes: &notes}
	w = badCaseHTTP(t, srv, "PATCH", "/api/v2/bad-cases/"+created.ID, "confirm-case", patch, 202)
	var changed service.BadCaseCreated
	_ = json.Unmarshal(w.Body.Bytes(), &changed)
	if changed.RevisionID == created.RevisionID {
		t.Fatal("revision reused")
	}
	w = badCaseHTTP(t, srv, "PATCH", "/api/v2/bad-cases/"+created.ID, "stale", patch, 409)
	if !strings.Contains(w.Body.String(), "revision_conflict") {
		t.Fatal(w.Body.String())
	}
	replay := badCaseHTTP(t, srv, "PATCH", "/api/v2/bad-cases/"+created.ID, "confirm-case", patch, 202)
	if !strings.Contains(replay.Body.String(), changed.RevisionID) {
		t.Fatal("retry lost committed revision")
	}
	var oldAgain service.BadCaseView
	// Compare the same HTTP contract on both reads; pgx's local time.Location
	// and JSON's UTC location can differ while representing the same instant.
	err = json.Unmarshal(badCaseHTTP(t, srv, "GET", created.URL, "", nil, 200).Body.Bytes(), &oldAgain)
	if err != nil || !reflect.DeepEqual(old.Revision, oldAgain.Revision) || !reflect.DeepEqual(old.Source, oldAgain.Source) {
		t.Fatal("old revision drift", err)
	}
	resolved, empty := "resolved", ""
	patch = service.BadCasePatch{ExpectedRevisionID: changed.RevisionID, Status: &resolved, Notes: &empty}
	badCaseHTTP(t, srv, "PATCH", "/api/v2/bad-cases/"+created.ID, "resolve-case", patch, 202)
	exported := badCaseHTTP(t, srv, "GET", "/api/v2/bad-cases/"+created.ID+"/export?revision_id="+created.RevisionID, "", nil, 200)
	if !strings.Contains(exported.Header().Get("Content-Disposition"), created.ID+".json") || exported.Header().Get("Cache-Control") != "private, no-store" || exported.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(exported.Header())
	}
	for _, secret := range []string{"PRIVATE_TOKEN", "PRIVATE_REF", "/data/private", `D:\private`, "case-fixture-token", "credential_ref\"", "input_snapshot", "relative_path", "executor_image", "\"payload\""} {
		if strings.Contains(exported.Body.String(), secret) {
			t.Fatal("export included private content", secret)
		}
	}
	var document service.BadCaseExport
	if err = json.Unmarshal(exported.Body.Bytes(), &document); err != nil || document.SchemaVersion != domain.BadCaseSchema || document.Revision.ID != created.RevisionID || document.Revision.Annotation.Status != "open" {
		t.Fatal(document, err)
	}
	artifact, _, err := store.New(e.s.Pool).BadCaseArtifact(e.ctx, f.trace.ArtifactID, e.e.Attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	root, err := traceingest.OwnerRoot(e.s.DataRoot, e.e.Attempt.DeploymentID, artifact.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(root, filepath.FromSlash(artifact.Path))); err != nil {
		t.Fatal(err)
	}
	unavailable := badCaseHTTP(t, srv, "GET", "/api/v2/bad-cases/"+created.ID+"/export", "", nil, 200)
	_ = json.Unmarshal(unavailable.Body.Bytes(), &document)
	found := false
	for _, ref := range document.Evidence {
		if ref.ID == f.trace.ArtifactID {
			found = true
			if ref.Availability != "unavailable" || ref.SHA256 != f.trace.ArtifactSHA256 {
				t.Fatal(ref)
			}
		}
	}
	if !found {
		t.Fatal("lost evidence reference")
	}
	if document.Revision.Annotation.Status != "resolved" || document.Revision.Annotation.Notes != "" {
		t.Fatal(document.Revision)
	}
	// The original raw trace still exists; it must not replace missing published evidence.
	if _, err = os.Stat(filepath.Join(root, "shared", "snapshots", "grade", "trace.json")); err != nil {
		t.Fatal(err)
	}
	w = badCaseHTTP(t, srv, "POST", "/api/v2/bad-cases", "save-case", f.in, 202)
	if !strings.Contains(w.Body.String(), created.ID) {
		t.Fatal("retention changed idempotency")
	}
	grade, err := e.s.Grade(e.ctx, e.e.Run.InitialGradeID, "", 10)
	if err != nil || string(grade.Scores[0].Value) != "false" {
		t.Fatal("annotation changed score", err)
	}
}

func TestBadCaseConcurrentRevisionPublicationAndDatabaseGuards(t *testing.T) {
	f := newBadCaseFixture(t)
	e := f.e
	var wg sync.WaitGroup
	created := make(chan service.BadCaseCreatedResponse, 2)
	failures := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := e.s.CreateBadCase(e.ctx, "same-create", f.in)
			created <- v
			failures <- err
		}()
	}
	wg.Wait()
	close(created)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	var head service.BadCaseCreated
	for v := range created {
		if head.ID != "" && head != v.Body {
			t.Fatal("duplicate case")
		}
		head = v.Body
	}
	status := "triaged"
	in := service.BadCasePatch{ExpectedRevisionID: head.RevisionID, Status: &status}
	created = make(chan service.BadCaseCreatedResponse, 2)
	failures = make(chan error, 2)
	for _, key := range []string{"left", "right"} {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			v, err := e.s.ReviseBadCase(e.ctx, head.ID, key, in)
			created <- v
			failures <- err
		}(key)
	}
	wg.Wait()
	close(created)
	close(failures)
	conflicts, successes := 0, 0
	for err := range failures {
		if err == nil {
			successes++
		} else {
			badCaseStatus(t, err, 409)
			conflicts++
		}
	}
	if conflicts != 1 || successes != 1 {
		t.Fatal(successes, conflicts)
	}
	var next service.BadCaseCreated
	for v := range created {
		if v.Body.ID != "" {
			next = v.Body
		}
	}
	var count int
	if err := e.s.Pool.QueryRow(e.ctx, `SELECT count(*) FROM bad_case_revisions WHERE bad_case_id=$1`, head.ID).Scan(&count); err != nil || count != 2 {
		t.Fatal("orphan revision", count, err)
	}
	for _, q := range []string{`UPDATE bad_case_revisions SET annotation='{}' WHERE bad_case_id=$1`, `DELETE FROM bad_case_revisions WHERE bad_case_id=$1`, `DELETE FROM bad_cases WHERE id=$1`, `UPDATE bad_cases SET status='resolved' WHERE id=$1`, `UPDATE bad_cases SET current_revision_id=NULL WHERE id=$1`} {
		if _, err := e.s.Pool.Exec(e.ctx, q, head.ID); err == nil {
			t.Fatal("immutable guard", q)
		}
	}
	if _, err := e.s.Pool.Exec(e.ctx, `UPDATE bad_cases SET current_revision_id=$2 WHERE id=$1`, head.ID, head.RevisionID); err == nil {
		t.Fatal("head rewound")
	}
	tx, err := e.s.Pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(e.ctx, `INSERT INTO bad_case_revisions(id,bad_case_id,parent_revision_id,assessment_id,attempt_id,trace_revision_id,node_key,score_id,evidence,annotation) SELECT $2,bad_case_id,id,assessment_id,attempt_id,trace_revision_id,node_key,score_id,evidence,annotation FROM bad_case_revisions WHERE id=$1`, next.RevisionID, uuid.NewString())
	if err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(e.ctx); err == nil {
		t.Fatal("unpublished revision committed")
	}
	newNotes := "same retry"
	in = service.BadCasePatch{ExpectedRevisionID: next.RevisionID, Notes: &newNotes}
	created = make(chan service.BadCaseCreatedResponse, 2)
	failures = make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := e.s.ReviseBadCase(e.ctx, head.ID, "same-patch", in)
			created <- v
			failures <- err
		}()
	}
	wg.Wait()
	close(created)
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	revision := ""
	for v := range created {
		if revision != "" && revision != v.Body.RevisionID {
			t.Fatal("duplicate retry")
		}
		revision = v.Body.RevisionID
	}
	in.Notes = &status
	if _, err = e.s.ReviseBadCase(e.ctx, head.ID, "same-patch", in); err == nil {
		t.Fatal("same key different patch accepted")
	}
}

func TestBadCaseSourceBindingsFiltersAndRevisionHistory(t *testing.T) {
	f := newBadCaseFixture(t)
	e := f.e
	created := createBadCase(t, f, "case")
	for name, change := range map[string]func(*service.BadCaseInput){
		"foreign_score":    func(in *service.BadCaseInput) { in.ScoreID = uuid.NewString() },
		"foreign_trace":    func(in *service.BadCaseInput) { in.TraceRevisionID = uuid.NewString() },
		"foreign_node":     func(in *service.BadCaseInput) { in.NodeKey = strings.Repeat("f", 64) },
		"unselected_score": func(in *service.BadCaseInput) { in.AssessmentID = f.partialID },
		"unbound_evidence": func(in *service.BadCaseInput) {
			in.Evidence = []domain.EvidenceRef{{Kind: "artifact", ID: f.trace.ArtifactID, SHA256: strings.Repeat("a", 64)}}
		},
		"invalid_status":   func(in *service.BadCaseInput) { in.Status = "archived" },
		"invalid_category": func(in *service.BadCaseInput) { in.Category = "other" },
		"oversize_notes":   func(in *service.BadCaseInput) { in.Notes = strings.Repeat("中", 4001) },
	} {
		t.Run(name, func(t *testing.T) {
			in := f.in
			change(&in)
			_, err := e.s.CreateBadCase(e.ctx, name, in)
			badCaseStatus(t, err, 422)
		})
	}
	other := f.in
	other.Category = "verifier"
	if _, err := e.s.CreateBadCase(e.ctx, "other", other); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"triaged", "resolved"} {
		v := status
		result, err := e.s.ReviseBadCase(e.ctx, created.ID, "state-"+status, service.BadCasePatch{ExpectedRevisionID: created.RevisionID, Status: &v})
		if err != nil {
			t.Fatal(err)
		}
		created = result.Body
	}
	page, err := e.s.BadCases(e.ctx, service.BadCaseQuery{Status: "resolved", Category: "agent_behavior", SourceKind: "fake", SampleID: e.e.Attempt.TaskID, Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != created.ID {
		t.Fatal(page, err)
	}
	page, err = e.s.BadCases(e.ctx, service.BadCaseQuery{SourceKind: "real", Limit: 10})
	if err != nil || len(page.Items) != 0 {
		t.Fatal(page, err)
	}
	page, err = e.s.BadCases(e.ctx, service.BadCaseQuery{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	second, err := e.s.BadCases(e.ctx, service.BadCaseQuery{Limit: 1, Cursor: page.NextCursor})
	if err != nil || len(second.Items) != 1 || second.Items[0].ID == page.Items[0].ID {
		t.Fatal(second, err)
	}
	_, err = e.s.BadCases(e.ctx, service.BadCaseQuery{Limit: 1, Cursor: page.NextCursor, Category: "tool"})
	badCaseStatus(t, err, 400)
	history, err := e.s.BadCaseRevisions(e.ctx, created.ID, service.PageInput{Limit: 1})
	if err != nil || len(history.Items) != 1 || history.Items[0].Annotation.Status != "resolved" || history.NextCursor == "" {
		t.Fatal(history, err)
	}
	history2, err := e.s.BadCaseRevisions(e.ctx, created.ID, service.PageInput{Limit: 1, Cursor: history.NextCursor})
	if err != nil || len(history2.Items) != 1 || history2.Items[0].Annotation.Status != "triaged" || history.Items[0].ParentID == nil || *history.Items[0].ParentID != history2.Items[0].ID {
		t.Fatal(history2, err)
	}
	_, err = e.s.BadCaseRevisions(e.ctx, uuid.NewString(), service.PageInput{Limit: 1, Cursor: history.NextCursor})
	badCaseStatus(t, err, 400)
	_, err = e.s.BadCase(e.ctx, created.ID, uuid.NewString())
	badCaseStatus(t, err, 404)
	// Saving a run without a trace remains evidence-based via its frozen input,
	// not by copying an unbound error message into the evidence list.
	bare := service.BadCaseInput{AttemptID: e.e.Attempt.ID, Category: "observation_missing"}
	v, err := e.s.CreateBadCase(e.ctx, "bare", bare)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := e.s.BadCase(e.ctx, v.Body.ID, "")
	if err != nil || len(detail.Evidence) != 1 || detail.Evidence[0].Kind != "input_manifest" || detail.Evidence[0].URL != "" {
		t.Fatal(detail, err)
	}
}

func TestBadCaseStepScoreAndCanonicalEventEvidence(t *testing.T) {
	e, result := gradeFixture(t, "succeeded", false)
	if err := e.s.FinalizeV2(e.ctx, e.e, result, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	g, execution, job := automaticGrade(t, e)
	node := execution.Run.Grading.Nodes[0]
	var target domain.TargetRef
	if err := json.Unmarshal(node.TargetRef, &target); err != nil {
		t.Fatal(err)
	}
	target.TraceRevisionID = execution.Run.Grading.Trace.ID
	e.s.Harbor = &controlLifecycleV2{ensure: func(ctx context.Context, work runner.ExecutionV2) (runner.ResultV2, error) {
		for _, action := range []runner.ControlAction{runner.ControlLaunch, runner.ControlStop} {
			if err := e.s.GuardExecutionV2(ctx, work, action, func(context.Context, runner.ExecutionV2) (runner.ObservationV2, error) {
				return runner.ObservationV2{State: map[runner.ControlAction]string{runner.ControlLaunch: "prepared", runner.ControlStop: "stopped"}[action]}, nil
			}); err != nil {
				return runner.ResultV2{}, err
			}
		}
		r := ruleResult(t, work)
		r.InitialEvaluation.Scores[0].TargetKind = node.TargetKind
		r.InitialEvaluation.Scores[0].TargetKey = node.NodeKey
		r.InitialEvaluation.Scores[0].TargetRef = &target
		return runner.SealResultV2(r, work.Run)
	}}
	if err := e.s.ExecuteGrade(e.ctx, g.ID, job, completeGradeNoop); err != nil {
		t.Fatal(err)
	}
	grade, err := e.s.Grade(e.ctx, g.ID, "", 10)
	if err != nil || len(grade.Scores) != 1 {
		t.Fatal(grade, err)
	}
	in := service.BadCaseInput{AttemptID: e.e.Attempt.ID, ScoreID: grade.Scores[0].ID, Category: "tool"}
	created, err := e.s.CreateBadCase(e.ctx, "step", in)
	if err != nil {
		t.Fatal(err)
	}
	view, err := e.s.BadCase(e.ctx, created.Body.ID, "")
	if err != nil || view.Source.Target == nil || view.Source.Target.NodeKey != node.NodeKey || view.Source.TraceRevisionID != target.TraceRevisionID {
		t.Fatal(view, err)
	}
	in.TraceRevisionID, in.NodeKey = target.TraceRevisionID, strings.Repeat("f", 64)
	_, err = e.s.CreateBadCase(e.ctx, "wrong-step", in)
	badCaseStatus(t, err, 422)
	// The original numeric spelling is part of the signed event evidence.
	payload := json.RawMessage(`{"n":1e+06,"type":"fixture"}`)
	hash := domain.SHA256(payload)
	appended, err := store.AppendTraceBatch(e.ctx, e.s.Pool, domain.TraceBatch{AttemptID: e.e.Attempt.ID, SourceID: "badcase:1", Identity: "fixed", EndOffset: int64(len(payload)), PrefixSHA256: hash, Events: []domain.TraceEvent{{AttemptID: e.e.Attempt.ID, SourceID: "badcase:1", SourceSeq: 1, SHA256: hash, Payload: payload}}})
	if err != nil {
		t.Fatal(err)
	}
	ref := domain.EvidenceRef{Kind: "event", ID: strconv.FormatInt(appended.NextCursor, 10), SHA256: hash, Pointer: "/token=PRIVATE_EVENT_POINTER"}
	in = service.BadCaseInput{AttemptID: e.e.Attempt.ID, Category: "observation_missing", Evidence: []domain.EvidenceRef{ref}}
	created, err = e.s.CreateBadCase(e.ctx, "event", in)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := e.s.ExportBadCase(e.ctx, created.Body.ID, "")
	if err != nil || len(exported.Evidence) != 1 || exported.Evidence[0].Availability != "available" || exported.Evidence[0].SHA256 != hash || !strings.Contains(exported.Evidence[0].URL, "/events?") {
		t.Fatal(exported, err)
	}
	raw, _ := json.Marshal(exported)
	if strings.Contains(string(raw), "PRIVATE_EVENT_POINTER") || strings.Contains(string(raw), "payload") {
		t.Fatal("event content or private pointer in export")
	}
	in.Evidence[0].Kind = "error"
	_, err = e.s.CreateBadCase(e.ctx, "unbound-error", in)
	badCaseStatus(t, err, 422)
}

func TestBadCaseLegacyHistoryDoesNotBorrowCurrentStatus(t *testing.T) {
	f := newBadCaseFixture(t)
	e := f.e
	st := store.New(e.s.Pool)
	ref, err := st.BadCaseInputEvidence(e.ctx, e.e.Attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacy := func(assessment string) domain.BadCaseRevision {
		r := domain.BadCaseRevision{ID: uuid.NewString(), BadCaseID: uuid.NewString(), AttemptID: f.in.AttemptID, AssessmentID: &assessment, ScoreID: &f.in.ScoreID, Evidence: []domain.EvidenceRef{ref}, Annotation: json.RawMessage(`{"notes":"token=PRIVATE_LEGACY"}`)}
		tx, err := e.s.Pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		s := store.New(tx)
		if err = s.InsertBadCase(e.ctx, r.BadCaseID, e.e.Attempt.TaskID, "open"); err != nil {
			t.Fatal(err)
		}
		if r, err = s.AppendBadCaseRevision(e.ctx, r, "open"); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := legacy(f.in.AssessmentID)
	before, err := e.s.BadCase(e.ctx, r.BadCaseID, r.ID)
	if err != nil || !before.Revision.Legacy || before.Revision.Annotation.Status != "unknown" || before.Revision.Annotation.Notes != "" {
		t.Fatal(before, err)
	}
	status := "triaged"
	_, err = e.s.ReviseBadCase(e.ctx, r.BadCaseID, "legacy-upgrade", service.BadCasePatch{ExpectedRevisionID: r.ID, Status: &status})
	if err != nil {
		t.Fatal(err)
	}
	after, err := e.s.BadCase(e.ctx, r.BadCaseID, r.ID)
	if err != nil || !reflect.DeepEqual(before.Revision, after.Revision) {
		t.Fatal("legacy history drift", err)
	}
	// Preexisting rows may refer to a score outside a partial assessment's cutoff.
	// Keep them readable, but do not certify that association in a new revision.
	r = legacy(f.partialID)
	if _, err = e.s.ExportBadCase(e.ctx, r.BadCaseID, ""); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.ReviseBadCase(e.ctx, r.BadCaseID, "legacy-invalid", service.BadCasePatch{ExpectedRevisionID: r.ID, Status: &status})
	badCaseStatus(t, err, 422)
}
