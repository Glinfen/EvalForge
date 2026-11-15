package runner

import (
	"errors"
	"strings"
	"sync"

	"agentcontrolplane/internal/observability"
)

// Owner reservations survive delivery retries. Only confirmed cleanup/finalize
// releases them; a cancelled Go context is never a release signal.
type Admission struct {
	mu         sync.Mutex
	limit      int
	gradeLimit int
	ready      bool
	owners     map[string]bool
	cleanup    map[string]bool
	orphans    map[string]bool
	metrics    *observability.Metrics
}

func NewAdmission(limit int, m *observability.Metrics) *Admission {
	if m == nil {
		m = observability.Default
	}
	return &Admission{limit: limit, gradeLimit: limit, owners: map[string]bool{}, cleanup: map[string]bool{}, orphans: map[string]bool{}, metrics: m}
}

// Configure before Restore; recovered owners always keep their reservations.
func (a *Admission) SetGradeLimit(limit int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ready || limit < 1 || limit > a.limit {
		return errors.New("invalid grading capacity")
	}
	a.gradeLimit = limit
	return nil
}
func (a *Admission) Restore(owners, orphans []string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ready || a.limit < 1 {
		return errors.New("invalid admission restoration")
	}
	for _, id := range owners {
		a.owners[id] = true
	}
	for _, id := range orphans {
		a.owners[id] = true
		a.orphans[id] = true
	}
	a.ready = true
	a.metrics.Adoptions.Add(float64(len(a.owners)))
	a.update()
	return nil
}
func (a *Admission) Acquire(id string) (ok, fresh bool) {
	if a == nil {
		return true, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready {
		return false, false
	}
	if a.owners[id] {
		return true, false
	}
	if len(a.owners) >= a.limit {
		return false, false
	}
	if strings.HasPrefix(id, "grade:") {
		count := 0
		for owner := range a.owners {
			if strings.HasPrefix(owner, "grade:") {
				count++
			}
		}
		if count >= a.gradeLimit {
			return false, false
		}
	}
	a.owners[id] = true
	a.update()
	return true, true
}
func (a *Admission) Release(id string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.owners, id)
	delete(a.cleanup, id)
	delete(a.orphans, id)
	a.update()
}
func (a *Admission) MarkCleanup(id string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.owners[id] = true
	a.cleanup[id] = true
	a.update()
}

// KnownOwners excludes unexplained Docker owners. Those require a validated
// resource cleanup, even if a matching business row has already terminated.
func (a *Admission) KnownOwners() []string {
	owners := []string{}
	if a == nil {
		return owners
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id := range a.owners {
		if !a.orphans[id] {
			owners = append(owners, id)
		}
	}
	return owners
}

func (a *Admission) Count() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.owners) }
func (a *Admission) update() {
	a.metrics.ActiveOwners.Set(float64(len(a.owners)))
	a.metrics.CleanupRequired.Set(float64(len(a.cleanup)))
	a.metrics.Orphans.Set(float64(len(a.orphans)))
}
