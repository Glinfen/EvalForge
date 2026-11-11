-- +goose Up
CREATE TABLE attempt_interventions (
 id uuid PRIMARY KEY, attempt_id uuid NOT NULL REFERENCES attempts(id),
 annotation jsonb NOT NULL, annotation_bytes bytea NOT NULL, annotation_sha256 text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(attempt_id,annotation_sha256),
 CHECK((jsonb_typeof(annotation)='object' AND annotation->>'source'='human_declaration'
  AND annotation->>'kind' IN ('manual_code_change','manual_approval','resume')
  AND length(annotation->>'reason') BETWEEN 1 AND 1000
  AND jsonb_typeof(annotation->'evidence')='array' AND jsonb_array_length(annotation->'evidence') BETWEEN 1 AND 20
  AND convert_from(annotation_bytes,'UTF8')::jsonb=annotation
  AND encode(sha256(annotation_bytes),'hex')=annotation_sha256) IS TRUE)
);
CREATE TRIGGER immutable_evidence BEFORE UPDATE OR DELETE ON attempt_interventions FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

ALTER TABLE assessments ADD COLUMN manifest_bytes bytea, ADD COLUMN report_bytes bytea;
ALTER TABLE assessments ADD CONSTRAINT assessment_bytes_binding CHECK (
 (manifest_bytes IS NULL AND report_bytes IS NULL) OR
 (manifest_bytes IS NOT NULL AND report_bytes IS NOT NULL
  AND convert_from(manifest_bytes,'UTF8')::jsonb=manifest
  AND encode(sha256(manifest_bytes),'hex')=manifest_sha256
  AND convert_from(report_bytes,'UTF8')::jsonb->'manifest'=manifest
  AND convert_from(report_bytes,'UTF8')::jsonb->>'id'=id::text
  AND convert_from(report_bytes,'UTF8')::jsonb->>'manifest_sha256'=manifest_sha256
  AND manifest->>'experiment_id'=experiment_id::text
  AND manifest->>'rules_version'=rules_version
  AND (manifest->>'cutoff')::timestamptz=cutoff
  AND (manifest->>'partial')::boolean=partial) IS TRUE);

CREATE TABLE assessment_metric_selections (
 assessment_id uuid NOT NULL, task_id uuid NOT NULL, metric_key text NOT NULL,
 attempt_id uuid, grade_run_id uuid,
 materialized jsonb NOT NULL CHECK(jsonb_typeof(materialized)='object'),
 PRIMARY KEY(assessment_id,task_id,metric_key),
 FOREIGN KEY(assessment_id,task_id) REFERENCES assessment_items(assessment_id,task_id),
 FOREIGN KEY(task_id,attempt_id) REFERENCES attempts(task_id,id),
 FOREIGN KEY(attempt_id,grade_run_id) REFERENCES grade_runs(attempt_id,id),
 CHECK(grade_run_id IS NULL OR attempt_id IS NOT NULL),
 CHECK((materialized->>'metric'=metric_key AND materialized->>'grade_run_id'=COALESCE(grade_run_id::text,'')) IS TRUE)
);
CREATE TRIGGER immutable_evidence BEFORE UPDATE OR DELETE ON assessment_metric_selections FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acp_assessment_freeze() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE a assessments;
BEGIN
 IF TG_TABLE_NAME IN ('assessment_items','assessment_metric_selections') THEN
  SELECT * INTO STRICT a FROM assessments WHERE id=NEW.assessment_id FOR UPDATE;
  IF a.state<>'draft' THEN RAISE EXCEPTION 'sealed assessment membership frozen' USING ERRCODE='23514'; END IF;
  IF TG_TABLE_NAME='assessment_metric_selections' AND NOT EXISTS(SELECT 1 FROM assessment_items i WHERE i.assessment_id=NEW.assessment_id AND i.task_id=NEW.task_id AND i.attempt_id IS NOT DISTINCT FROM NEW.attempt_id) THEN RAISE EXCEPTION 'assessment metric attempt mismatch' USING ERRCODE='23514'; END IF;
 ELSIF TG_OP='INSERT' THEN
  IF NEW.state<>'draft' THEN RAISE EXCEPTION 'assessment must be assembled before sealing' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM experiments WHERE id=NEW.experiment_id AND sealed) THEN RAISE EXCEPTION 'experiment membership not sealed' USING ERRCODE='23514'; END IF;
  IF NEW.rules_version='acp-aggregate-1' AND (NEW.manifest_bytes IS NULL OR NEW.report_bytes IS NULL) THEN RAISE EXCEPTION 'assessment snapshot required' USING ERRCODE='23514'; END IF;
 ELSE
  IF OLD.state<>'draft' OR NEW.state<>'sealed' OR (to_jsonb(OLD)-'state') IS DISTINCT FROM (to_jsonb(NEW)-'state') THEN RAISE EXCEPTION 'assessment inputs frozen' USING ERRCODE='23514'; END IF;
  IF (SELECT count(*) FROM assessment_items WHERE assessment_id=NEW.id)<>(SELECT count(*) FROM experiment_samples WHERE experiment_id=NEW.experiment_id) THEN RAISE EXCEPTION 'assessment must materialize all planned members' USING ERRCODE='23514'; END IF;
  IF NEW.manifest_bytes IS NULL THEN
   -- Preserve the pre-existing schema's guard for legacy assessment rows.
   IF EXISTS(SELECT 1 FROM assessment_items i LEFT JOIN attempts t ON t.id=i.attempt_id LEFT JOIN grade_runs g ON g.id=i.grade_run_id LEFT JOIN execution_sessions s ON s.owner_kind='attempt' AND s.owner_id=t.id WHERE i.assessment_id=NEW.id AND (NOT NEW.partial AND (i.missing_state<>'' OR t.id IS NULL OR t.state NOT IN ('succeeded','failed','timed_out','cancelled') OR s.resources_stopped_at IS NULL OR g.id IS NULL OR g.state NOT IN ('succeeded','failed','cancelled')) OR NEW.partial AND (t.id IS NULL OR t.state NOT IN ('succeeded','failed','timed_out','cancelled') OR g.id IS NULL OR g.state NOT IN ('succeeded','failed','cancelled')) AND i.missing_state='')) THEN RAISE EXCEPTION 'assessment evidence not sealed/materialized' USING ERRCODE='23514'; END IF;
  ELSE
   IF jsonb_array_length(NEW.manifest->'items')<>(SELECT count(*) FROM assessment_items WHERE assessment_id=NEW.id)
    OR EXISTS(SELECT 1 FROM assessment_items i WHERE i.assessment_id=NEW.id AND (NOT EXISTS(SELECT 1 FROM jsonb_array_elements(NEW.manifest->'items') v WHERE v=i.materialized AND v->>'sample_id'=i.task_id::text) OR i.materialized->>'attempt_id' IS DISTINCT FROM COALESCE(i.attempt_id::text,'') OR i.materialized->>'missing_reason' IS DISTINCT FROM i.missing_state
     OR jsonb_array_length(i.materialized->'metrics')<>(SELECT count(*) FROM assessment_metric_selections m WHERE m.assessment_id=i.assessment_id AND m.task_id=i.task_id)))
    OR EXISTS(SELECT 1 FROM assessment_metric_selections m JOIN assessment_items i USING(assessment_id,task_id) WHERE m.assessment_id=NEW.id AND (NOT EXISTS(SELECT 1 FROM jsonb_array_elements(i.materialized->'metrics') v WHERE v=m.materialized) OR m.metric_key='task.pass' AND m.grade_run_id IS DISTINCT FROM i.grade_run_id))
   THEN RAISE EXCEPTION 'assessment materialized manifest mismatch' USING ERRCODE='23514'; END IF;
   IF EXISTS(SELECT 1 FROM assessment_items i LEFT JOIN attempts t ON t.id=i.attempt_id LEFT JOIN execution_sessions s ON s.owner_kind='attempt' AND s.owner_id=t.id WHERE i.assessment_id=NEW.id AND (t.id IS NULL AND i.missing_state='' OR t.id IS NOT NULL AND (t.state NOT IN ('succeeded','failed','timed_out','cancelled') OR s.resources_stopped_at IS NULL) AND (NOT NEW.partial OR i.missing_state='')))
    OR EXISTS(SELECT 1 FROM assessment_metric_selections m JOIN grade_runs g ON g.id=m.grade_run_id LEFT JOIN execution_sessions s ON s.owner_kind='grade' AND s.owner_id=g.id LEFT JOIN execution_sessions x ON x.owner_kind='attempt' AND x.owner_id=g.attempt_id WHERE m.assessment_id=NEW.id AND (g.state NOT IN ('succeeded','failed','timed_out','cancelled') OR NOT CASE WHEN s.owner_id IS NOT NULL THEN s.resources_stopped_at IS NOT NULL WHEN g.trigger='initial' THEN x.resources_stopped_at IS NOT NULL ELSE g.state='failed' AND NOT EXISTS(SELECT 1 FROM grade_work w WHERE w.grade_run_id=g.id) END) AND (NOT NEW.partial OR COALESCE(m.materialized->>'missing_reason','')=''))
   THEN RAISE EXCEPTION 'assessment selected work not stopped/materialized' USING ERRCODE='23514'; END IF;
  END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER assessment_metric_binding BEFORE INSERT ON assessment_metric_selections FOR EACH ROW EXECUTE FUNCTION acp_assessment_freeze();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'assessment downgrade requires restoring evidence backups'; END $$;
-- +goose StatementEnd
