package store

import "context"

type ReconcileRow struct {
	ID       string
	JobState string
}

func (s *Store) ReconcilePage(ctx context.Context, deployment, after string) ([]ReconcileRow, error) {
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.db.Query(ctx, `SELECT a.id,COALESCE(j.state::text,'missing') FROM attempts a LEFT JOIN river_job j ON j.id=a.river_job_id WHERE a.deployment_id=$1 AND a.id>$2::uuid AND a.state IN ('queued','running','cancelling','cleanup_required') ORDER BY a.id LIMIT 100`, deployment, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReconcileRow{}
	for rows.Next() {
		var r ReconcileRow
		if err = rows.Scan(&r.ID, &r.JobState); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
