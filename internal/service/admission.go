package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"agentcontrolplane/internal/runner"
	"agentcontrolplane/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A session advisory lock enforces the documented single worker deployment.
// It is held on a dedicated connection, never in a long transaction. The
// caller must stop consuming on connection loss; old creators remain governed
// by their fixed identities, launch intents and watchdogs.
func (s *Service) ClaimWorker(ctx context.Context) (*pgxpool.Conn, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var ok bool
	err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('acp-worker:'||$1,0))`, s.deployment()).Scan(&ok)
	if err != nil || !ok {
		// A lost response may have acquired the session lock. Do not return
		// that possibly locked connection to the general pool.
		if err != nil {
			_ = conn.Conn().Close(context.Background())
		}
		conn.Release()
		return nil, errors.New("execution worker already claimed or database unavailable")
	}
	return conn, nil
}
func (s *Service) RestoreAdmission(ctx context.Context, limit int, h *runner.Harbor, gradeLimit ...int) error {
	owners, err := store.New(s.Pool).AdmissionOwners(ctx, s.deployment())
	if err != nil {
		return err
	}
	req, _ := json.Marshal(map[string]string{"action": "inventory", "deployment_id": s.deployment()})
	raw, err := h.Control(ctx, req)
	if err != nil {
		return errors.New("cannot restore Docker owner occupancy")
	}
	var inventory struct {
		Owners []string `json:"owners"`
	}
	if json.Unmarshal(raw, &inventory) != nil {
		return errors.New("invalid owner inventory")
	}
	known := map[string]bool{}
	for _, id := range owners {
		known[id] = true
	}
	orphans := []string{}
	for _, id := range inventory.Owners {
		if !known[id] {
			orphans = append(orphans, id)
		}
	}
	s.Admission = runner.NewAdmission(limit, nil)
	if len(gradeLimit) > 0 {
		if err := s.Admission.SetGradeLimit(gradeLimit[0]); err != nil {
			return err
		}
	}
	if err := s.Admission.Restore(owners, orphans); err != nil {
		return err
	}
	rows, err := s.Pool.Query(ctx, `SELECT 'attempt:'||id::text FROM attempts WHERE deployment_id=$1 AND state='cleanup_required'
 UNION SELECT 'grade:'||g.id::text FROM grade_runs g JOIN execution_sessions e ON e.owner_id=g.id AND e.owner_kind='grade' WHERE e.deployment_id=$1 AND g.state='cleanup_required'`, s.deployment())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		s.Admission.MarkCleanup(id)
	}
	return rows.Err()
}

// Terminal resources retained after a failed post-commit removal are retried.
// Unknown/foreign owners remain reserved until an explicit validated cleanup;
// observing an empty scan is not enough to erase an unknown create.
func (s *Service) CleanupCompletedV2(ctx context.Context, after string) (string, error) {
	if s.Harbor == nil {
		return "", nil
	}
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	}
	// A separate API process can finish an unlaunched owner without creating
	// any resource rows. Include current reservations, not the entire history,
	// so these terminal owners are reclaimed by the same bounded cursor.
	rows, err := s.Pool.Query(ctx, `SELECT s.owner_id::text,r.pending
 FROM execution_sessions s JOIN attempts a ON a.id=s.attempt_id
 CROSS JOIN LATERAL (SELECT EXISTS(SELECT 1 FROM execution_resources r WHERE r.owner_kind=s.owner_kind AND r.owner_id=s.owner_id AND r.state<>'removed') AS pending) r
 WHERE s.deployment_id=$1 AND s.owner_kind='attempt' AND s.owner_id>$2::uuid
 AND a.state IN ('succeeded','failed','timed_out','cancelled') AND s.resources_stopped_at IS NOT NULL
 AND (r.pending OR ('attempt:'||s.owner_id::text)=ANY($3::text[]))
 ORDER BY s.owner_id LIMIT 100`, s.deployment(), after, s.Admission.KnownOwners())
	if err != nil {
		return after, err
	}
	type completedOwner struct {
		id      string
		pending bool
	}
	owners := []completedOwner{}
	for rows.Next() {
		var owner completedOwner
		if err = rows.Scan(&owner.id, &owner.pending); err != nil {
			rows.Close()
			return after, err
		}
		owners = append(owners, owner)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return after, err
	}
	for _, owner := range owners {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		id := owner.id
		if !owner.pending {
			// The terminal row and immutable stopped proof came from the DB;
			// an empty Docker scan alone never authorizes this release.
			s.Admission.Release("attempt:" + id)
			after = id
			continue
		}
		st := store.New(s.Pool)
		a, err := st.Attempt(ctx, id)
		if err != nil {
			return after, err
		}
		e, _, err := st.ExecutionV2(ctx, a)
		if err != nil {
			return after, err
		}
		after = id
		if stopped, err := s.Harbor.Stop(ctx, e); err != nil || !stopped {
			continue
		}
		if err = s.Harbor.Remove(ctx, e); err == nil {
			s.Admission.Release("attempt:" + id)
		}
	}
	if len(owners) == 100 {
		return after, nil
	}
	return "", nil
}
func MonitorWorker(ctx context.Context, conn *pgxpool.Conn, stop context.CancelFunc) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := conn.Ping(check)
			cancel()
			if err != nil {
				stop()
				return
			}
		}
	}
}
