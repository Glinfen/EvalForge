-- +goose Up
-- Schema 4 has already been applied. Tighten future writes without rewriting
-- historical scores or replacing the resource identity recorded by a session.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acp_score_binding() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE g grade_runs; e jsonb;
BEGIN
 SELECT * INTO STRICT g FROM grade_runs WHERE id=NEW.grade_run_id FOR UPDATE;
 IF g.state<>'running' THEN RAISE EXCEPTION 'scores publish only in running grade transaction' USING ERRCODE='23514'; END IF;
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
 END LOOP;
 RETURN NEW;
END; $$;
-- +goose StatementEnd

-- Removal changes state to 'removed'; retain both intent and observed identity.
CREATE TRIGGER preserve_history BEFORE DELETE ON execution_resources
 FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- +goose Down
-- Do not silently restore the weaker evidence/identity contract.
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'v2 downgrade requires restoring schema and artifact backups'; END $$;
-- +goose StatementEnd
