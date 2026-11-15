package runner

import (
	"agentcontrolplane/internal/observability"
	"sync"
	"testing"
)

func TestAdmissionRestoresSharedOwnersAndNeverDoubleCharges(t *testing.T) {
	m := observability.New()
	a := NewAdmission(2, m)
	if ok, _ := a.Acquire("attempt:new"); ok {
		t.Fatal("consumed before inventory restore")
	}
	if err := a.Restore([]string{"attempt:v1"}, []string{"attempt:child-only"}); err != nil {
		t.Fatal(err)
	}
	if ok, fresh := a.Acquire("attempt:child-only"); !ok || fresh {
		t.Fatal("adoption charged twice")
	}
	if ok, _ := a.Acquire("grade:new"); ok {
		t.Fatal("grade bypassed shared occupancy")
	}
	a.MarkCleanup("attempt:child-only")
	if a.Count() != 2 {
		t.Fatal("cleanup lost reservation")
	}
	a.Release("attempt:v1")
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { a.Acquire("grade:new") })
	}
	wg.Wait()
	if a.Count() != 2 {
		t.Fatal("concurrent adoption changed owner count")
	}
	metrics, err := m.Registry.Gather()
	if err != nil {
		t.Fatal("invalid registry", err)
	}
	found := false
	for _, metric := range metrics {
		if metric.GetName() == "acp_execution_active_owners" {
			found = true
		}
	}
	if !found {
		t.Fatal("admission occupancy metric missing")
	}
}

func TestAdmissionGradeCapacityAndRestoredOccupancy(t *testing.T) {
	a := NewAdmission(3, observability.New())
	if err := a.SetGradeLimit(1); err != nil {
		t.Fatal(err)
	}
	if err := a.Restore([]string{"grade:old", "grade:older"}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, fresh := a.Acquire("grade:old"); !ok || fresh {
		t.Fatal("restored owner lost")
	}
	if ok, _ := a.Acquire("grade:new"); ok {
		t.Fatal("grade cap bypassed")
	}
	if ok, _ := a.Acquire("attempt:new"); !ok {
		t.Fatal("grade cap consumed free execution slot")
	}
	a.Release("grade:old")
	a.Release("grade:older")
	var wg sync.WaitGroup
	for _, id := range []string{"grade:a", "grade:b", "grade:c"} {
		wg.Go(func() { a.Acquire(id) })
	}
	wg.Wait()
	if a.Count() != 2 {
		t.Fatal("concurrent grading exceeded sublimit", a.Count())
	}
	if a.SetGradeLimit(2) == nil {
		t.Fatal("changed active limit")
	}
}
