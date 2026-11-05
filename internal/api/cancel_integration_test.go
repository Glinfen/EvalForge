//go:build integration

package api_test

import (
	"testing"

	"agentcontrolplane/internal/domain"
	"agentcontrolplane/internal/service"
	"agentcontrolplane/internal/store"
	"agentcontrolplane/internal/testutil"
)

func TestHTTPCancelAfterQueueHistoryPruned(t *testing.T) {
	for _, state := range []domain.State{domain.Queued, domain.Running, domain.Cancelling, domain.CleanupRequired} {
		t.Run(string(state), func(t *testing.T) {
			e := testutil.New(t)
			s := server(t, e.Service)
			created, err := e.Service.Submit(e.Context, "pruned-history", e.Input(0))
			if err != nil {
				t.Fatal(err)
			}
			st := store.New(e.Service.Pool)
			a, err := st.Attempt(e.Context, created.Body.AttemptID)
			if err != nil {
				t.Fatal(err)
			}
			if state != domain.Queued {
				if err = st.MarkRunning(e.Context, a.ID); err != nil {
					t.Fatal(err)
				}
			}
			if state == domain.CleanupRequired {
				if err = st.MarkCleanupRequired(e.Context, a.ID); err != nil {
					t.Fatal(err)
				}
			} else if state == domain.Cancelling {
				if err = st.RequestCancellation(e.Context, a.ID); err != nil {
					t.Fatal(err)
				}
			}
			// Public River APIs retire and delete the delivery, leaving business data.
			if _, err = e.Service.Queue.JobCancel(e.Context, *a.RiverJobID); err != nil {
				t.Fatal(err)
			}
			if _, err = e.Service.Queue.JobDelete(e.Context, *a.RiverJobID); err != nil {
				t.Fatal(err)
			}
			want, repeatStatus := domain.Cancelling, 202
			if state == domain.Queued {
				want, repeatStatus = domain.Cancelled, 200
			} else if state == domain.CleanupRequired {
				want = domain.CleanupRequired
			}
			var response service.AttemptSummary
			path := "/api/v1/attempts/" + a.ID + "/cancel"
			call(t, s, "POST", path, nil, "", 202, &response)
			after, err := st.Attempt(e.Context, a.ID)
			if err != nil || after.State != want || after.CancelRequestedAt == nil || response.State != want || response.CancelRequestedAt == nil {
				t.Fatalf("cancellation not persisted: %+v %+v %v", after, response, err)
			}
			call(t, s, "POST", path, nil, "", repeatStatus, &response)
			if response.State != want || response.CancelRequestedAt == nil || !response.CancelRequestedAt.Equal(*after.CancelRequestedAt) {
				t.Fatal("repeated cancellation changed the intent or state")
			}
			if !want.Terminal() {
				call(t, s, "POST", "/api/v1/tasks/"+a.TaskID+"/retry", nil, "blocked", 409, nil)
			}
			var jobs int
			if err = e.Service.Pool.QueryRow(e.Context, "SELECT count(*) FROM river_job").Scan(&jobs); err != nil || jobs != 0 {
				t.Fatal("cancellation recreated queue history", jobs, err)
			}
		})
	}
}

func TestHTTPCancelQueueFailureRollsBack(t *testing.T) {
	e := testutil.New(t)
	s := server(t, e.Service)
	created, err := e.Service.Submit(e.Context, "queue-fault", e.Input(0))
	if err != nil {
		t.Fatal(err)
	}
	// Only missing history is tolerated; a real SQL error must remain atomic.
	_, err = e.Service.Pool.Exec(e.Context, `
		CREATE FUNCTION fail_cancel() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected queue cancellation failure'; END $$;
		CREATE TRIGGER fail_cancel BEFORE UPDATE ON river_job FOR EACH ROW EXECUTE FUNCTION fail_cancel();`)
	if err != nil {
		t.Fatal(err)
	}
	call(t, s, "POST", "/api/v1/attempts/"+created.Body.AttemptID+"/cancel", nil, "", 503, nil)
	a, err := store.New(e.Service.Pool).Attempt(e.Context, created.Body.AttemptID)
	if err != nil || a.CancelRequestedAt != nil || a.State != domain.Queued {
		t.Fatalf("queue failure did not roll back: %+v %v", a, err)
	}
}
