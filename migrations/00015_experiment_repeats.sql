-- +goose Up
ALTER TABLE experiment_samples DROP CONSTRAINT experiment_samples_repeat_index_check,
 ADD CONSTRAINT experiment_samples_repeat_index_check CHECK (repeat_index BETWEEN 1 AND 100);

-- Membership is already unique and bound to a selected profile. At seal time
-- check the other two axes and the cardinality so a missing run cannot vanish
-- from the assessment denominator. Plans predating repeat_count have one run.
-- +goose StatementBegin
CREATE FUNCTION acp_check_repeat_plan() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 repeats integer := COALESCE((NEW.plan->>'repeat_count')::integer, 1);
 expected integer;
BEGIN
 IF EXISTS (SELECT 1 FROM experiment_samples
            WHERE experiment_id=NEW.id AND repeat_index>repeats) THEN
  RAISE EXCEPTION 'sample exceeds planned repeat count' USING ERRCODE='23514';
 END IF;
 IF repeats<>1 THEN
  expected := jsonb_array_length(NEW.plan->'case_ids') * cardinality(NEW.profile_ids) * repeats;
  IF repeats NOT BETWEEN 3 AND 100 OR expected IS NULL OR expected NOT BETWEEN 1 AND 100
     OR (SELECT count(*) FROM experiment_samples WHERE experiment_id=NEW.id)<>expected
     OR EXISTS (SELECT 1 FROM experiment_samples
                WHERE experiment_id=NEW.id AND NOT ((NEW.plan->'case_ids') ? case_id)) THEN
   RAISE EXCEPTION 'incomplete or invalid experiment repeat plan' USING ERRCODE='23514';
  END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER experiment_repeat_plan BEFORE UPDATE OF sealed ON experiments
 FOR EACH ROW WHEN (NEW.sealed) EXECUTE FUNCTION acp_check_repeat_plan();

ALTER TABLE assessments ADD CONSTRAINT repeat_assessment_snapshot_required
 CHECK (rules_version<>'acp-aggregate-2' OR (manifest_bytes IS NOT NULL AND report_bytes IS NOT NULL));

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'repeat plans require restoring a compatible schema and evidence backup'; END $$;
-- +goose StatementEnd
