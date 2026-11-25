-- +goose Up
CREATE TABLE assistant_runs (
 id uuid PRIMARY KEY, deployment_id text NOT NULL, assessment_id uuid NOT NULL REFERENCES assessments(id),
 manifest_sha256 text NOT NULL, question text NOT NULL, sample_ids jsonb NOT NULL,
 input_sha256 text NOT NULL, image text NOT NULL, profile_id uuid NOT NULL REFERENCES agent_profiles(id),
 profile_sha256 text NOT NULL, parent_id uuid REFERENCES assistant_runs(id),
 request_limit integer NOT NULL CHECK(request_limit BETWEEN 1 AND 128),
 requests_started integer NOT NULL DEFAULT 0 CHECK(requests_started BETWEEN 0 AND request_limit),
 state text NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','running','cancelling','cleanup_required','succeeded','failed','cancelled')),
 reason text NOT NULL DEFAULT '', river_job_id bigint NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(), deadline timestamptz,
 stop_requested_at timestamptz, resources_stopped_at timestamptz,
 bundle_sha256 text, launch_intent boolean NOT NULL DEFAULT false, start_intent boolean NOT NULL DEFAULT false,
 exit_code integer, report jsonb, report_sha256 text,
 CHECK((state='succeeded')=(report IS NOT NULL)), CHECK((report IS NULL)=(report_sha256 IS NULL)),
 CHECK ((state IN ('succeeded','failed','cancelled'))=(resources_stopped_at IS NOT NULL)),
 CHECK (jsonb_typeof(sample_ids)='array')
);
CREATE INDEX assistant_runs_assessment ON assistant_runs(deployment_id,assessment_id,created_at DESC,id DESC);
CREATE UNIQUE INDEX assistant_runs_active ON assistant_runs(deployment_id) WHERE state IN ('running','cancelling','cleanup_required');
-- +goose StatementBegin
CREATE FUNCTION protect_assistant_run() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.resources_stopped_at IS NOT NULL OR
    ROW(OLD.id,OLD.deployment_id,OLD.assessment_id,OLD.manifest_sha256,OLD.question,OLD.sample_ids,
        OLD.input_sha256,OLD.image,OLD.profile_id,OLD.profile_sha256,OLD.parent_id,OLD.request_limit,OLD.river_job_id,OLD.created_at)
    IS DISTINCT FROM
    ROW(NEW.id,NEW.deployment_id,NEW.assessment_id,NEW.manifest_sha256,NEW.question,NEW.sample_ids,
        NEW.input_sha256,NEW.image,NEW.profile_id,NEW.profile_sha256,NEW.parent_id,NEW.request_limit,NEW.river_job_id,NEW.created_at)
    OR (OLD.bundle_sha256 IS NOT NULL AND NEW.bundle_sha256 IS DISTINCT FROM OLD.bundle_sha256)
    OR (OLD.exit_code IS NOT NULL AND NEW.exit_code IS DISTINCT FROM OLD.exit_code) THEN
   RAISE EXCEPTION 'assistant input, evidence and terminal result are immutable';
 END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER assistant_runs_immutable BEFORE UPDATE ON assistant_runs
 FOR EACH ROW EXECUTE FUNCTION protect_assistant_run();
ALTER TABLE usage_sessions DROP CONSTRAINT usage_sessions_owner_kind_owner_id_fkey,
 ADD COLUMN execution_kind text GENERATED ALWAYS AS (CASE WHEN owner_kind IN ('attempt','grade') THEN owner_kind END) STORED,
 ADD COLUMN execution_id uuid GENERATED ALWAYS AS (CASE WHEN owner_kind IN ('attempt','grade') THEN owner_id END) STORED,
 ADD COLUMN assistant_id uuid GENERATED ALWAYS AS (CASE WHEN owner_kind='assistant' THEN owner_id END) STORED,
 ADD CHECK(owner_kind IN ('attempt','grade','assistant')),
 ADD FOREIGN KEY(execution_kind,execution_id) REFERENCES execution_sessions(owner_kind,owner_id) MATCH FULL,
 ADD FOREIGN KEY(assistant_id) REFERENCES assistant_runs(id);
CREATE VIEW metering_owners AS
 SELECT owner_kind,owner_id,deployment_id,deadline,stop_requested_at,resources_stopped_at FROM execution_sessions
 UNION ALL SELECT 'assistant',id,deployment_id,deadline,stop_requested_at,resources_stopped_at FROM assistant_runs;
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'assistant accounting downgrade requires restoring a database backup'; END $$;
-- +goose StatementEnd
