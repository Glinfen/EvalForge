-- +goose Up
ALTER TABLE dataset_versions
 ADD COLUMN dataset_role text NOT NULL DEFAULT 'registered'
   CHECK (dataset_role IN ('registered','independent_evaluation','development_source','development_regression')),
 ADD COLUMN regression_number integer NOT NULL DEFAULT 0,
 ADD COLUMN regression_parent_id uuid UNIQUE REFERENCES dataset_versions(id),
 ADD CHECK ((dataset_role='development_regression' AND protocol_major=2 AND regression_number>0
             AND (regression_number=1)=(regression_parent_id IS NULL))
         OR (dataset_role<>'development_regression' AND regression_number=0 AND regression_parent_id IS NULL));

CREATE TABLE regression_members (
 dataset_version_id uuid NOT NULL REFERENCES dataset_versions(id),
 case_id text NOT NULL,
 bad_case_id uuid NOT NULL,
 bad_case_revision_id uuid NOT NULL,
 task_dataset_version_id uuid NOT NULL REFERENCES dataset_versions(id),
 selection text NOT NULL CHECK (selection IN ('original','registered')),
 expected_behavior text NOT NULL CHECK (length(trim(expected_behavior)) BETWEEN 1 AND 4000),
 PRIMARY KEY(dataset_version_id,case_id), UNIQUE(dataset_version_id,bad_case_id),
 FOREIGN KEY(bad_case_id,bad_case_revision_id) REFERENCES bad_case_revisions(bad_case_id,id)
);
CREATE INDEX regression_members_by_case ON regression_members(bad_case_id,bad_case_revision_id);
CREATE INDEX sealed_report_history ON assessments(experiment_id,cutoff DESC,id DESC)
 WHERE state='sealed' AND report_bytes IS NOT NULL;
CREATE TRIGGER immutable_regression_member BEFORE UPDATE OR DELETE ON regression_members
 FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- Each member is an exact registered executable case. The deferred check
-- publishes a complete immutable manifest and all of its lineage in one commit.
-- +goose StatementBegin
CREATE FUNCTION acp_regression_member_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (
   SELECT 1 FROM dataset_versions d, dataset_versions origin, bad_case_revisions r,
    jsonb_array_elements(d.manifest_json->'tasks') member,
    jsonb_array_elements(origin.manifest_json->'tasks') original
   WHERE d.id=NEW.dataset_version_id AND d.dataset_role='development_regression'
     AND origin.id=NEW.task_dataset_version_id AND origin.protocol_major=2 AND origin.regression_number=0
     AND member->>'id'=NEW.case_id AND member=original
     AND r.id=NEW.bad_case_revision_id AND r.bad_case_id=NEW.bad_case_id
     AND r.annotation->>'schema_version'='acp.bad-case/1' AND r.annotation->>'status' IN ('triaged','resolved')
     AND EXISTS (SELECT 1 FROM evaluator_revisions e WHERE e.name||'@'||e.revision=member->>'verifier_revision'
                   AND NOT e.uses_model AND e.metrics ? 'task.pass')
     AND (NEW.selection='registered' OR EXISTS (
       SELECT 1 FROM bad_cases b JOIN tasks t ON t.id=b.task_id
         LEFT JOIN regression_members prior ON prior.dataset_version_id=t.dataset_version_id AND prior.case_id=t.case_id
       WHERE b.id=NEW.bad_case_id AND COALESCE(prior.task_dataset_version_id,t.dataset_version_id)=origin.id
         AND t.input_snapshot->'case'=member))) THEN
  RAISE EXCEPTION 'regression member must bind a reviewed case and exact executable input' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE FUNCTION acp_regression_complete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF (SELECT count(*) FROM regression_members WHERE dataset_version_id=NEW.id)<>jsonb_array_length(NEW.manifest_json->'tasks')
    OR (NEW.regression_parent_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM dataset_versions p WHERE p.id=NEW.regression_parent_id AND p.name=NEW.name
          AND p.dataset_role='development_regression' AND p.regression_number+1=NEW.regression_number)) THEN
  RAISE EXCEPTION 'incomplete regression version or invalid parent' USING ERRCODE='23514';
 END IF;
 RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER regression_member_binding BEFORE INSERT ON regression_members
 FOR EACH ROW EXECUTE FUNCTION acp_regression_member_binding();
CREATE CONSTRAINT TRIGGER regression_complete AFTER INSERT ON dataset_versions DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW WHEN (NEW.dataset_role='development_regression') EXECUTE FUNCTION acp_regression_complete();

CREATE VIEW catalog_datasets_v2 AS
 SELECT d.*, COALESCE((
   SELECT jsonb_object_agg(m.case_id,jsonb_build_object(
     'case_id',m.case_id,'bad_case_id',m.bad_case_id,'bad_case_revision_id',m.bad_case_revision_id,
     'original_attempt_id',r.attempt_id,'original_experiment_id',s.experiment_id,
     'task_dataset_version_id',o.id,'task_manifest_sha256',o.manifest_sha256,'source_sha256',o.source_sha256,
     'selection',m.selection,'expected_behavior',m.expected_behavior))
   FROM regression_members m JOIN dataset_versions o ON o.id=m.task_dataset_version_id
     JOIN bad_case_revisions r ON r.id=m.bad_case_revision_id JOIN bad_cases b ON b.id=m.bad_case_id
     JOIN experiment_samples s ON s.task_id=b.task_id WHERE m.dataset_version_id=d.id
 ),'{}'::jsonb) AS members
 FROM dataset_versions d WHERE d.protocol_major=2;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'restore a compatible schema and evidence backup to downgrade regression datasets'; END $$;
-- +goose StatementEnd
