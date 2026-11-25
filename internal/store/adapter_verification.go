package store

import "context"

func (s *Store) PublishedCandidate(ctx context.Context, deployment, profile, digest string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM adapter_candidates WHERE deployment=$1 AND profile_id=$2 AND config_sha=$3 AND state='published')`, deployment, profile, digest).Scan(&ok)
	return ok, err
}

// Only the sealed, single-use experiment created in the candidate transaction
// can pass the execution gate. A matching name, route or config alone is insufficient.
func (s *Store) CandidateAttemptBase(ctx context.Context, deployment, sample, experiment, sha, dataset, caseID string) (string, error) {
	var base string
	err := s.db.QueryRow(ctx, `SELECT c.base_profile FROM adapter_candidates c JOIN adapter_inputs i ON i.run_id=c.generation_id
	JOIN experiments e ON e.id=c.experiment_id JOIN experiment_samples es ON es.experiment_id=e.id JOIN tasks t ON t.id=es.task_id
	JOIN attempts a ON a.id=c.attempt_id AND a.task_id=t.id JOIN agent_profiles p ON p.id=t.profile_id
	WHERE c.deployment=$1 AND a.deployment_id=$1 AND t.id=$2 AND e.id=$3 AND c.candidate_sha=$4 AND e.acceptance_manifest_sha256=$4 AND c.state='verifying' AND e.sealed
	AND e.purpose=CASE c.verification_kind WHEN 'live_smoke' THEN 'candidate_live_smoke' ELSE 'candidate_verification' END AND e.dataset_version_id=$5 AND i.dataset_id=$5 AND i.case_id=$6 AND t.case_id=$6 AND e.profile_ids=ARRAY[c.verification_profile_id] AND t.profile_id=c.verification_profile_id
	AND p.config_sha256=c.config_sha AND p.config_json=c.profile_config AND p.config_json->'candidate_cli'->>'candidate_sha256'=c.candidate_sha AND p.config_json->'candidate_cli'->>'source_sha256'=c.source_sha
	AND t.input_snapshot->>'config_sha256'=c.config_sha AND (SELECT count(*) FROM experiment_samples WHERE experiment_id=e.id)=1`, deployment, sample, experiment, sha, dataset, caseID).Scan(&base)
	return base, err
}
