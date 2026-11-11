-- +goose Up
-- Queue delivery and the sealed result belong to the grading work, not attempt.
CREATE TABLE grade_work (
 grade_run_id uuid PRIMARY KEY REFERENCES grade_runs(id),
 river_job_id bigint NOT NULL UNIQUE,
 result jsonb CHECK(result IS NULL OR jsonb_typeof(result)='object')
);
CREATE UNIQUE INDEX grade_runs_rule_once ON grade_runs(attempt_id) WHERE trigger='rule';
-- +goose StatementBegin
CREATE FUNCTION acp_grade_work_frozen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN RAISE EXCEPTION 'grade work history immutable' USING ERRCODE='23514'; END IF;
 IF OLD.grade_run_id<>NEW.grade_run_id OR OLD.river_job_id<>NEW.river_job_id OR OLD.result IS NOT NULL
 OR NOT EXISTS(SELECT 1 FROM grade_runs WHERE id=NEW.grade_run_id AND state IN ('succeeded','failed','cancelled'))
 THEN RAISE EXCEPTION 'grade work result requires terminal publication' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER grade_work_frozen BEFORE UPDATE OR DELETE ON grade_work FOR EACH ROW EXECUTE FUNCTION acp_grade_work_frozen();
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acp_score_binding() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE g grade_runs; e jsonb;
BEGIN
 SELECT * INTO STRICT g FROM grade_runs WHERE id=NEW.grade_run_id FOR UPDATE;
 IF g.state<>'running' AND NOT (g.state='cleanup_required' AND EXISTS(SELECT 1 FROM execution_sessions s WHERE s.owner_kind=CASE WHEN g.trigger='initial' THEN 'attempt' ELSE 'grade' END AND s.owner_id=CASE WHEN g.trigger='initial' THEN g.attempt_id ELSE g.id END AND s.resources_stopped_at IS NOT NULL)) THEN RAISE EXCEPTION 'scores publish only in running grade transaction' USING ERRCODE='23514'; END IF;
 IF NEW.target_kind='attempt' THEN
  IF NEW.target_key<>g.attempt_id::text THEN RAISE EXCEPTION 'score attempt mismatch' USING ERRCODE='23514'; END IF;
 ELSE
  IF NOT EXISTS(SELECT 1 FROM trace_revisions r JOIN trace_nodes n ON n.trace_revision_id=r.id WHERE r.attempt_id=g.attempt_id AND r.id::text=NEW.target_ref->>'trace_revision_id' AND n.node_key=NEW.target_key AND n.target_kind=NEW.target_kind AND n.target_ref=NEW.target_ref) THEN RAISE EXCEPTION 'unknown stable trace target' USING ERRCODE='23514'; END IF;
 END IF;
 FOR e IN SELECT * FROM jsonb_array_elements(NEW.evidence) LOOP
  -- IS DISTINCT FROM also rejects absent keys and JSON null; an IF expression
  -- containing SQL NULL alone would otherwise silently accept the reference.
  IF jsonb_typeof(e) IS DISTINCT FROM 'object'
     OR jsonb_typeof(e->'kind') IS DISTINCT FROM 'string'
     OR jsonb_typeof(e->'id') IS DISTINCT FROM 'string'
     OR jsonb_typeof(e->'sha256') IS DISTINCT FROM 'string'
     OR e->>'id'=''
     OR e->>'kind' NOT IN ('artifact','event','input_manifest','error')
     OR e->>'sha256' !~ '^[0-9a-f]{64}$'
  THEN RAISE EXCEPTION 'invalid evidence reference' USING ERRCODE='23514'; END IF;
  IF e->>'kind'='artifact' AND NOT EXISTS(SELECT 1 FROM artifacts a JOIN execution_sessions s ON (a.owner_kind,a.owner_id)=(s.owner_kind,s.owner_id) WHERE a.id::text=e->>'id' AND a.sha256=e->>'sha256' AND a.state='published' AND s.attempt_id=g.attempt_id) THEN RAISE EXCEPTION 'unpublished or foreign artifact' USING ERRCODE='23514'; END IF;
  IF e->>'kind'='input_manifest' AND (e->>'id' IS DISTINCT FROM g.id::text OR e->>'sha256' IS DISTINCT FROM g.input_sha256) THEN RAISE EXCEPTION 'foreign input manifest' USING ERRCODE='23514'; END IF;
 END LOOP;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'grade downgrade requires restoring evidence backups'; END $$;
-- +goose StatementEnd
