-- +goose Up
ALTER TABLE assistant_runs ALTER COLUMN assessment_id DROP NOT NULL,
 ADD COLUMN mode text NOT NULL DEFAULT 'analysis' CHECK(mode IN ('analysis','adapt')),
 ADD CONSTRAINT assistant_mode_input CHECK((mode='analysis')=(assessment_id IS NOT NULL));
-- Replace the anonymous v21 report requirement only. Keep the original
-- immutability, accounting and terminal resource-stop constraints in force.
-- +goose StatementBegin
DO $$ DECLARE n text; BEGIN
 SELECT conname INTO STRICT n FROM pg_constraint WHERE conrelid='assistant_runs'::regclass
 AND contype='c' AND pg_get_constraintdef(oid) LIKE '%succeeded%report IS NOT NULL%';
 EXECUTE format('ALTER TABLE assistant_runs DROP CONSTRAINT %I',n);
END $$;
-- +goose StatementEnd
ALTER TABLE assistant_runs ADD CHECK ((mode='analysis' AND state='succeeded')=(report IS NOT NULL));
CREATE TRIGGER assistant_mode_frozen BEFORE UPDATE OF mode ON assistant_runs FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TABLE adapter_inputs (
 run_id uuid PRIMARY KEY REFERENCES assistant_runs, source_path text NOT NULL, target text NOT NULL,
 parent_id uuid, dataset_id uuid REFERENCES dataset_versions, case_id text NOT NULL
);
CREATE TRIGGER adapter_input_frozen BEFORE UPDATE OR DELETE ON adapter_inputs FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TABLE adapter_candidates (
 id uuid PRIMARY KEY, generation_id uuid NOT NULL REFERENCES adapter_inputs(run_id), parent_revision uuid REFERENCES adapter_candidates,
 base_profile uuid NOT NULL REFERENCES agent_profiles, verification_kind text NOT NULL DEFAULT 'scripted_endpoint' CHECK(verification_kind IN ('scripted_endpoint','live_smoke')),
 deployment text NOT NULL, target text NOT NULL,
 source_sha text NOT NULL, candidate_sha text NOT NULL, files jsonb NOT NULL, inventory jsonb NOT NULL,
 state text NOT NULL CHECK(state IN ('verifying','verified','needs_changes','unsupported','published')),
 reason text NOT NULL DEFAULT '', profile_config jsonb, config_sha text NOT NULL DEFAULT '',
 proof jsonb, proof_sha text NOT NULL DEFAULT '', experiment_id uuid UNIQUE REFERENCES experiments,
 attempt_id uuid UNIQUE REFERENCES attempts, verification_profile_id uuid UNIQUE REFERENCES agent_profiles, profile_id uuid REFERENCES agent_profiles, next_check_at timestamptz NOT NULL DEFAULT now(), created_at timestamptz NOT NULL DEFAULT now(),
 CHECK ((state IN ('verified','published'))=(proof IS NOT NULL AND proof_sha<>'')),
 CHECK ((state='published')=(profile_id IS NOT NULL))
);
ALTER TABLE adapter_inputs ADD FOREIGN KEY(parent_id) REFERENCES adapter_candidates(id);
CREATE INDEX adapter_pending ON adapter_candidates(deployment,created_at) WHERE state='verifying';
CREATE TRIGGER candidate_identity_frozen BEFORE UPDATE OF id,generation_id,parent_revision,base_profile,verification_kind,deployment,target,source_sha,candidate_sha,files,inventory,profile_config,config_sha ON adapter_candidates FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
-- +goose StatementBegin
CREATE FUNCTION protect_candidate_proof() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.state='published' OR (OLD.state='verified' AND (NEW.state<>'published' OR OLD.proof IS DISTINCT FROM NEW.proof OR OLD.proof_sha<>NEW.proof_sha))
 OR (OLD.state IN ('unsupported','needs_changes')) OR (OLD.experiment_id IS NOT NULL AND (NEW.experiment_id IS DISTINCT FROM OLD.experiment_id OR NEW.attempt_id IS DISTINCT FROM OLD.attempt_id OR NEW.verification_profile_id IS DISTINCT FROM OLD.verification_profile_id))
 THEN RAISE EXCEPTION 'sealed candidate revision'; END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER candidate_state_guard BEFORE UPDATE ON adapter_candidates FOR EACH ROW EXECUTE FUNCTION protect_candidate_proof();
ALTER TABLE experiments DROP CONSTRAINT experiments_purpose_check, DROP CONSTRAINT experiment_acceptance_identity,
 ADD CHECK(purpose IN ('normal','acceptance','candidate_verification','candidate_live_smoke')),
 ADD CHECK((purpose='normal' AND acceptance_manifest_sha256='') OR (purpose IN ('acceptance','candidate_verification','candidate_live_smoke') AND source_kind='real' AND acceptance_manifest_sha256 ~ '^[0-9a-f]{64}$'));
-- A one-case smoke binds exactly that case. Normal Harbor preparation may
-- independently bind more cases and still owns its original resource plans.
CREATE VIEW available_harbor_members AS
 SELECT deployment,dataset_id,case_id,profile_id,images FROM harbor_member_bindings
 UNION
 SELECT c.deployment,i.dataset_id,i.case_id,c.profile_id,
 array_remove(ARRAY[pi.result->'binding'->'verifier_binding'->>'image'],NULL)::text[]
 FROM adapter_candidates c JOIN adapter_inputs i ON i.run_id=c.generation_id
 LEFT JOIN harbor_member_bindings b ON b.deployment=c.deployment AND b.dataset_id=i.dataset_id AND b.case_id=i.case_id AND b.profile_id=c.base_profile
 LEFT JOIN harbor_preparation_items pi ON pi.deployment=b.deployment AND pi.plan_sha256=b.plan_sha256 AND pi.case_id=b.case_id
 WHERE c.state='published' AND NOT EXISTS(SELECT 1 FROM harbor_member_bindings p WHERE p.deployment=c.deployment AND p.dataset_id=i.dataset_id AND p.case_id=i.case_id AND p.profile_id=c.profile_id);
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'adapter candidate downgrade requires restoring a database backup'; END $$;
-- +goose StatementEnd
