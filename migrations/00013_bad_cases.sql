-- +goose Up
ALTER TABLE bad_case_revisions ADD COLUMN parent_revision_id uuid, ADD COLUMN node_key text;
ALTER TABLE bad_case_revisions ADD FOREIGN KEY(bad_case_id,parent_revision_id) REFERENCES bad_case_revisions(bad_case_id,id);
ALTER TABLE bad_case_revisions ADD FOREIGN KEY(trace_revision_id,node_key) REFERENCES trace_nodes(trace_revision_id,node_key);
ALTER TABLE bad_case_revisions ADD CHECK(node_key IS NULL OR trace_revision_id IS NOT NULL);
CREATE UNIQUE INDEX bad_case_revision_child ON bad_case_revisions(bad_case_id,parent_revision_id) WHERE parent_revision_id IS NOT NULL;
CREATE UNIQUE INDEX bad_case_first_revision ON bad_case_revisions(bad_case_id) WHERE parent_revision_id IS NULL AND annotation->>'schema_version'='acp.bad-case/1';
CREATE INDEX bad_case_revision_history ON bad_case_revisions(bad_case_id,created_at DESC,id DESC);
CREATE INDEX bad_case_revision_category ON bad_case_revisions((annotation->>'category'),id);
CREATE TRIGGER preserve_history BEFORE DELETE ON bad_cases FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acp_bad_case_binding() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE c bad_cases; p bad_case_revisions; e jsonb; selected_score scores;
BEGIN
 SELECT * INTO STRICT c FROM bad_cases WHERE id=NEW.bad_case_id FOR UPDATE;
 IF EXISTS(SELECT 1 FROM bad_case_revisions WHERE id=c.current_revision_id AND annotation->>'schema_version'='acp.bad-case/1') AND NEW.annotation->>'schema_version' IS DISTINCT FROM 'acp.bad-case/1' THEN RAISE EXCEPTION 'cannot downgrade case revision format' USING ERRCODE='23514'; END IF;
 IF NOT EXISTS(SELECT 1 FROM attempts WHERE id=NEW.attempt_id AND task_id=c.task_id) THEN RAISE EXCEPTION 'bad case source attempt mismatch' USING ERRCODE='23514'; END IF;
 IF NEW.score_id IS NOT NULL THEN
  SELECT s.* INTO STRICT selected_score FROM scores s JOIN grade_runs g ON s.grade_run_id=g.id WHERE s.id=NEW.score_id AND g.attempt_id=NEW.attempt_id;
 END IF;
 IF NEW.assessment_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM assessments a JOIN assessment_items i ON i.assessment_id=a.id WHERE a.id=NEW.assessment_id AND a.state='sealed' AND i.task_id=c.task_id AND i.attempt_id=NEW.attempt_id) THEN RAISE EXCEPTION 'bad case assessment mismatch' USING ERRCODE='23514'; END IF;
 IF NEW.annotation->>'schema_version'='acp.bad-case/1' THEN
  IF NEW.parent_revision_id IS DISTINCT FROM c.current_revision_id THEN RAISE EXCEPTION 'bad case revision conflict' USING ERRCODE='23514'; END IF;
  IF NEW.parent_revision_id IS NOT NULL THEN
   SELECT * INTO STRICT p FROM bad_case_revisions WHERE id=NEW.parent_revision_id AND bad_case_id=NEW.bad_case_id;
   IF ROW(NEW.assessment_id,NEW.attempt_id,NEW.trace_revision_id,NEW.node_key,NEW.score_id,NEW.evidence) IS DISTINCT FROM ROW(p.assessment_id,p.attempt_id,p.trace_revision_id,p.node_key,p.score_id,p.evidence) THEN RAISE EXCEPTION 'bad case source frozen' USING ERRCODE='23514'; END IF;
  END IF;
  IF (NEW.annotation->>'status' IN ('open','triaged','resolved') AND NEW.annotation->>'category' IN ('environment_integration','agent_behavior','tool','verifier','observation_missing','unknown') AND jsonb_typeof(NEW.annotation->'notes')='string' AND length(NEW.annotation->>'notes')<=4000) IS DISTINCT FROM true THEN RAISE EXCEPTION 'invalid bad case annotation' USING ERRCODE='23514'; END IF;
  IF NEW.score_id IS NOT NULL AND selected_score.target_kind<>'attempt' AND (NEW.node_key IS DISTINCT FROM selected_score.target_key OR NEW.trace_revision_id::text IS DISTINCT FROM selected_score.target_ref->>'trace_revision_id') THEN RAISE EXCEPTION 'bad case score target mismatch' USING ERRCODE='23514'; END IF;
  IF NEW.assessment_id IS NOT NULL AND NEW.score_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM assessment_metric_selections m WHERE m.assessment_id=NEW.assessment_id AND m.task_id=c.task_id AND m.materialized->'scores' @> jsonb_build_array(jsonb_build_object('score_id',NEW.score_id::text))) THEN RAISE EXCEPTION 'score absent from sealed assessment' USING ERRCODE='23514'; END IF;
  FOR e IN SELECT * FROM jsonb_array_elements(NEW.evidence) LOOP
   IF (jsonb_typeof(e)='object' AND jsonb_typeof(e->'kind')='string' AND jsonb_typeof(e->'id')='string' AND jsonb_typeof(e->'sha256')='string' AND e->>'sha256' ~ '^[0-9a-f]{64}$' AND jsonb_typeof(e->'pointer')='string' AND length(e->>'pointer')<=512) IS DISTINCT FROM true THEN RAISE EXCEPTION 'invalid bad case evidence' USING ERRCODE='23514'; END IF;
   IF e->>'kind'='artifact' THEN
    IF NOT EXISTS(SELECT 1 FROM artifacts a JOIN execution_sessions s ON (s.owner_kind,s.owner_id)=(a.owner_kind,a.owner_id) WHERE a.id::text=e->>'id' AND a.sha256=e->>'sha256' AND a.state IN ('published','missing','quarantined') AND s.attempt_id=NEW.attempt_id) THEN RAISE EXCEPTION 'foreign bad case artifact' USING ERRCODE='23514'; END IF;
   ELSIF e->>'kind'='input_manifest' THEN
    IF NOT EXISTS(SELECT 1 FROM grade_runs g WHERE g.id::text=e->>'id' AND g.attempt_id=NEW.attempt_id AND g.input_sha256=e->>'sha256') AND NOT EXISTS(SELECT 1 FROM execution_sessions s WHERE s.owner_kind='attempt' AND s.owner_id=NEW.attempt_id AND s.owner_id::text=e->>'id' AND s.input_sha256=e->>'sha256') THEN RAISE EXCEPTION 'foreign bad case input manifest' USING ERRCODE='23514'; END IF;
   ELSIF e->>'kind'='event' THEN
    IF NOT EXISTS(SELECT 1 FROM trace_events t WHERE t.attempt_id=NEW.attempt_id AND t.ingest_seq::text=e->>'id' AND t.sha256=e->>'sha256') THEN RAISE EXCEPTION 'foreign bad case event' USING ERRCODE='23514'; END IF;
   ELSIF e->>'kind'='error' THEN
    IF NEW.score_id IS NULL OR NOT (selected_score.evidence @> jsonb_build_array(e)) THEN RAISE EXCEPTION 'unbound bad case error' USING ERRCODE='23514'; END IF;
   ELSE RAISE EXCEPTION 'invalid bad case evidence kind' USING ERRCODE='23514';
   END IF;
  END LOOP;
 END IF;
 RETURN NEW;
END; $$;
CREATE FUNCTION acp_bad_case_head() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r bad_case_revisions;
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.current_revision_id IS NOT NULL THEN RAISE EXCEPTION 'assemble bad case before head publication' USING ERRCODE='23514'; END IF;
 ELSE
  IF NEW.current_revision_id IS NULL THEN RAISE EXCEPTION 'cannot clear bad case revision' USING ERRCODE='23514'; END IF;
  SELECT * INTO STRICT r FROM bad_case_revisions WHERE id=NEW.current_revision_id AND bad_case_id=NEW.id;
  IF (r.annotation->>'schema_version'='acp.bad-case/1' OR EXISTS(SELECT 1 FROM bad_case_revisions WHERE id=OLD.current_revision_id AND annotation->>'schema_version'='acp.bad-case/1')) AND (r.annotation->>'schema_version' IS DISTINCT FROM 'acp.bad-case/1' OR r.parent_revision_id IS DISTINCT FROM OLD.current_revision_id OR NEW.current_revision_id IS NOT DISTINCT FROM OLD.current_revision_id OR NEW.status IS DISTINCT FROM r.annotation->>'status') THEN RAISE EXCEPTION 'bad case head must advance to matching revision' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
CREATE FUNCTION acp_bad_case_revision_published() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.annotation->>'schema_version'='acp.bad-case/1' AND NOT EXISTS(SELECT 1 FROM bad_cases WHERE id=NEW.bad_case_id AND current_revision_id=NEW.id) THEN RAISE EXCEPTION 'bad case revision must publish atomically' USING ERRCODE='23514'; END IF;
 RETURN NULL;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER bad_case_head BEFORE INSERT OR UPDATE ON bad_cases FOR EACH ROW EXECUTE FUNCTION acp_bad_case_head();
CREATE CONSTRAINT TRIGGER bad_case_revision_published AFTER INSERT ON bad_case_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION acp_bad_case_revision_published();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'bad case downgrade requires restoring evidence backups'; END $$;
-- +goose StatementEnd
