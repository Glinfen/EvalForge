//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"agentcontrolplane/internal/api"
	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
	"github.com/google/uuid"
)

func call(t *testing.T, s *api.Server, method, path string, input any, key string, status int, out any) *httptest.ResponseRecorder {
	t.Helper()
	body := ""
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = string(data)
	}
	w := request(s, method, path, body, "Bearer "+testToken, key, false)
	if w.Code != status {
		t.Fatalf("%s %s: expected %d, got %d %s", method, path, status, w.Code, w.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return w
}
func awaitTerminal(t *testing.T, e *testutil.Env, id string) {
	t.Helper()
	testutil.Await(t, func() bool {
		a, err := store.New(e.Service.Pool).Attempt(e.Context, id)
		return err == nil && a.State.Terminal()
	})
}

func TestHTTPConcurrentIdempotencyAndLifecycle(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	input := e.Input(0)
	raw, _ := json.Marshal(input)
	var wg sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 8)
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			responses <- request(s, "POST", "/api/v1/tasks", string(raw), "Bearer "+testToken, "same-key", false)
		}()
	}
	close(start)
	wg.Wait()
	close(responses)
	var original string
	var created service.Created
	for response := range responses {
		if response.Code != 202 {
			t.Fatalf("concurrent submit: %d %s", response.Code, response.Body.String())
		}
		if original == "" {
			original = response.Body.String()
			if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
		}
		if response.Body.String() != original {
			t.Fatal("same key returned different response")
		}
	}
	for _, table := range []string{"tasks", "attempts", "river_job", "api_idempotency"} {
		var count int
		if err := e.Service.Pool.QueryRow(e.Context, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s: count=%d err=%v", table, count, err)
		}
	}
	call(t, s, "POST", "/api/v1/tasks", e.Input(1), "same-key", 409, nil)
	// Hash the parsed, normalized input, not JSON field order or UUID casing.
	normalized := fmt.Sprintf(`{ "profile_id":%q,"case_id":%q,"dataset_version_id":%q }`, strings.ToUpper(input.ProfileID), input.CaseID, strings.ToUpper(input.DatasetVersionID))
	replay := request(s, "POST", "/api/v1/tasks", normalized, "Bearer "+testToken, "same-key", false)
	if replay.Code != 202 || replay.Body.String() != original {
		t.Fatal("semantic input normalization changed replay")
	}
	client := e.Start(t, nil)
	awaitTerminal(t, e, created.AttemptID)
	var task service.TaskView
	call(t, s, "GET", "/api/v1/tasks/"+created.TaskID, nil, "", 200, &task)
	if task.SourceKind != "fake" || len(task.Attempts) != 1 || task.LatestAttempt.State != domain.Succeeded {
		t.Fatalf("invalid task view: %+v", task)
	}
	var attempt service.AttemptView
	call(t, s, "GET", "/api/v1/attempts/"+created.AttemptID, nil, "", 200, &attempt)
	if attempt.Result == nil || attempt.Result.CostUSD != nil || attempt.Result.CostStatus != "unknown" || len(attempt.Artifacts) != 4 || attempt.SourceKind != "fake" {
		t.Fatalf("invalid attempt result: %+v", attempt)
	}
	if replay := call(t, s, "POST", "/api/v1/tasks", input, "same-key", 202, nil); replay.Body.String() != original {
		t.Fatal("completion changed original successful response")
	}
	var terminal service.AttemptSummary
	call(t, s, "POST", "/api/v1/attempts/"+created.AttemptID+"/cancel", nil, "", 200, &terminal)
	if terminal.State != domain.Succeeded {
		t.Fatal("terminal cancel changed successful state")
	}
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Stop(stop); err != nil {
		t.Fatal(err)
	}
	var retry service.Created
	call(t, s, "POST", "/api/v1/tasks/"+created.TaskID+"/retry", nil, "same-key", 202, &retry)
	if retry.TaskID != created.TaskID || retry.AttemptID == created.AttemptID {
		t.Fatal("user retry did not create a new attempt")
	}
	call(t, s, "POST", "/api/v1/tasks/"+created.TaskID+"/retry", nil, "different-key", 409, nil)
	var cancelled service.AttemptSummary
	call(t, s, "POST", "/api/v1/attempts/"+retry.AttemptID+"/cancel", nil, "", 202, &cancelled)
	if cancelled.State != domain.Cancelled || cancelled.CancelRequestedAt == nil {
		t.Fatal("queued cancellation missing")
	}
	call(t, s, "POST", "/api/v1/attempts/"+retry.AttemptID+"/cancel", nil, "", 200, nil)
	var after service.TaskView
	call(t, s, "GET", "/api/v1/tasks/"+created.TaskID, nil, "", 200, &after)
	if after.InputSHA256 != task.InputSHA256 || len(after.Attempts) != 2 || after.LatestAttempt.Ordinal != 2 || after.Attempts[1].State != domain.Succeeded {
		t.Fatal("retry changed input or historical attempt")
	}
	var replayRetry service.Created
	call(t, s, "POST", "/api/v1/tasks/"+strings.ToUpper(created.TaskID)+"/retry", &struct{}{}, "same-key", 202, &replayRetry)
	if replayRetry != retry {
		t.Fatal("retry operation path was not normalized or replay was not original")
	}
}

func TestHTTPCatalogAndRegisteredInputRules(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	var datasets []service.DatasetView
	catalog := call(t, s, "GET", "/api/v1/datasets", nil, "", 200, &datasets)
	if len(datasets) != 1 || len(datasets[0].Cases) != 6 || strings.Contains(catalog.Body.String(), "fixture_dir") {
		t.Fatal("invalid dataset catalog")
	}
	call(t, s, "GET", "/api/v1/datasets/"+e.Dataset.ID, nil, "", 200, nil)
	st := store.New(e.Service.Pool)
	p := e.Profiles[0]
	p.Name = "real_test"
	p.SourceKind = "real"
	p.Config.Scenarios = nil
	p.Config.Provider = "test"
	p.Config.Model = "fixed-model"
	p.Config.CredentialEnv = "TEST_PROVIDER_API_KEY"
	p, err := st.SeedProfile(e.Context, p)
	if err != nil {
		t.Fatal(err)
	}
	var profiles []service.ProfileView
	profileResponse := call(t, s, "GET", "/api/v1/profiles", nil, "", 200, &profiles)
	if len(profiles) != 3 || strings.Contains(profileResponse.Body.String(), "TEST_PROVIDER_API_KEY") || strings.Contains(profileResponse.Body.String(), "credential_env") {
		t.Fatal("profile catalog leaked a credential reference")
	}
	input := e.Input(0)
	input.CaseID = "unregistered-case"
	call(t, s, "POST", "/api/v1/tasks", input, "bad-case", 422, nil)
	input = e.Input(0)
	input.ProfileID = uuid.NewString()
	call(t, s, "POST", "/api/v1/tasks", input, "missing-profile", 404, nil)
	input = e.Input(0)
	input.DatasetVersionID = uuid.NewString()
	call(t, s, "POST", "/api/v1/tasks", input, "missing-dataset", 404, nil)
	input = e.Input(0)
	input.ProfileID = p.ID
	realResponse := call(t, s, "POST", "/api/v1/tasks", input, "real-disabled", 409, nil)
	if !strings.Contains(realResponse.Body.String(), "real_runs_disabled") {
		t.Fatal("real gate did not explain rejection")
	}
	// A historical real task can exist while the switch is off; retry must also reject it.
	task, err := st.CreateTask(e.Context, e.Dataset.ID, input.CaseID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.Service.Pool.Begin(e.Context)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	a, err := store.CreateAttempt(e.Context, tx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	category := "infrastructure_error"
	if err = store.New(tx).Finish(e.Context, a.ID, domain.Failed, domain.NotRun, &category, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.Context); err != nil {
		t.Fatal(err)
	}
	call(t, s, "POST", "/api/v1/tasks/"+task.ID+"/retry", nil, "real-retry-disabled", 409, nil)
	if _, err = e.Service.Pool.Exec(e.Context, "UPDATE agent_profiles SET enabled=false WHERE id=$1", e.Profiles[0].ID); err != nil {
		t.Fatal(err)
	}
	call(t, s, "POST", "/api/v1/tasks", e.Input(0), "disabled-profile", 422, nil)
	for _, path := range []string{"/api/v1/tasks/", "/api/v1/attempts/", "/api/v1/datasets/"} {
		call(t, s, "GET", path+uuid.NewString(), nil, "", 404, nil)
	}
}

func TestHTTPCursorPaginationUsesLatestAttempt(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	var submissions []service.Created
	for i := 0; i < 3; i++ {
		var c service.Created
		call(t, s, "POST", "/api/v1/tasks", e.Input(0), fmt.Sprintf("page-%d", i), 202, &c)
		submissions = append(submissions, c)
	}
	// Cancel an old Attempt, then retry: filtering must use only the new Attempt.
	call(t, s, "POST", "/api/v1/attempts/"+submissions[0].AttemptID+"/cancel", nil, "", 202, nil)
	call(t, s, "POST", "/api/v1/tasks/"+submissions[0].TaskID+"/retry", nil, "retry", 202, nil)
	var cancelled service.TaskPage
	call(t, s, "GET", "/api/v1/tasks?state=cancelled", nil, "", 200, &cancelled)
	if len(cancelled.Items) != 0 {
		t.Fatal("state filter matched historical attempt")
	}
	var first service.TaskPage
	call(t, s, "GET", "/api/v1/tasks?state=queued&limit=2", nil, "", 200, &first)
	if len(first.Items) != 2 || first.NextCursor == "" {
		t.Fatal("first page missing cursor")
	}
	var second service.TaskPage
	call(t, s, "GET", "/api/v1/tasks?state=queued&limit=2&cursor="+url.QueryEscape(first.NextCursor), nil, "", 200, &second)
	if len(second.Items) != 1 || second.NextCursor != "" {
		t.Fatal("last page incorrect")
	}
	seen := map[string]bool{}
	var previous *service.TaskView
	for _, task := range append(first.Items, second.Items...) {
		if seen[task.ID] {
			t.Fatal("pagination repeated task")
		}
		seen[task.ID] = true
		if previous != nil && (task.CreatedAt.After(previous.CreatedAt) || (task.CreatedAt.Equal(previous.CreatedAt) && task.ID >= previous.ID)) {
			t.Fatal("pagination not in descending created_at/id order")
		}
		copy := task
		previous = &copy
	}
	call(t, s, "GET", "/api/v1/tasks?state=failed&cursor="+url.QueryEscape(first.NextCursor), nil, "", 400, nil)
	call(t, s, "GET", "/api/v1/tasks?cursor=broken", nil, "", 400, nil)
}
