-- +goose Up
ALTER TABLE execution_sessions ADD COLUMN stop_requested_at timestamptz;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acp_execution_frozen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='execution_sessions' THEN
  IF (to_jsonb(OLD)-ARRAY['launch_requested_at','deadline','resources_stopped_at','stop_requested_at']) IS DISTINCT FROM (to_jsonb(NEW)-ARRAY['launch_requested_at','deadline','resources_stopped_at','stop_requested_at'])
   OR OLD.launch_requested_at IS NOT NULL AND (OLD.launch_requested_at,OLD.deadline) IS DISTINCT FROM (NEW.launch_requested_at,NEW.deadline)
   OR OLD.resources_stopped_at IS NOT NULL AND NEW.resources_stopped_at IS DISTINCT FROM OLD.resources_stopped_at
   OR OLD.stop_requested_at IS NOT NULL AND NEW.stop_requested_at IS DISTINCT FROM OLD.stop_requested_at
  THEN RAISE EXCEPTION 'session identity/deadline/seal frozen' USING ERRCODE='23514'; END IF;
 ELSE
  IF (to_jsonb(OLD)-ARRAY['actual_id','validated_at','state']) IS DISTINCT FROM (to_jsonb(NEW)-ARRAY['actual_id','validated_at','state'])
   OR OLD.actual_id IS NOT NULL AND (OLD.actual_id,OLD.validated_at) IS DISTINCT FROM (NEW.actual_id,NEW.validated_at)
   OR OLD.state='removed'
  THEN RAISE EXCEPTION 'resource identity frozen' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'execution seals require restoring a coordinated backup'; END $$;
-- +goose StatementEnd
