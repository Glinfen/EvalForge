package store

import "context"

type MemberKey = [3]string // dataset, profile, case
func (s *Store) MemberResourceImages(ctx context.Context, deployment string) (map[MemberKey][]string, error) {
	rows, err := s.db.Query(ctx, `SELECT dataset_id,profile_id,case_id,images FROM available_harbor_members WHERE deployment=$1`, deployment)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[MemberKey][]string{}
	for rows.Next() {
		var k MemberKey
		var images []string
		if err = rows.Scan(&k[0], &k[1], &k[2], &images); err != nil {
			return nil, err
		}
		out[k] = images
	}
	return out, rows.Err()
}
func (s *Store) HealthyMembers(ctx context.Context, deployment string, ttlSeconds float64) (map[MemberKey]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT dataset_id,profile_id,case_id FROM harbor_resource_readiness WHERE deployment=$1 AND ready AND checked_at>=now()-make_interval(secs=>$2)`, deployment, ttlSeconds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[MemberKey]bool{}
	for rows.Next() {
		var k MemberKey
		if err = rows.Scan(&k[0], &k[1], &k[2]); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}
func (s *Store) PutMemberHealth(ctx context.Context, deployment string, k MemberKey, ready bool) error {
	_, err := s.db.Exec(ctx, `INSERT INTO harbor_resource_readiness(deployment,dataset_id,profile_id,case_id,ready) VALUES($1,$2,$3,$4,$5) ON CONFLICT(deployment,dataset_id,profile_id,case_id) DO UPDATE SET ready=excluded.ready,checked_at=now()`, deployment, k[0], k[1], k[2], ready)
	return err
}
