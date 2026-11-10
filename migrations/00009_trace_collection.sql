-- +goose Up
ALTER TABLE trace_offsets ADD COLUMN prefix_sha256 text NOT NULL DEFAULT '',
 ADD COLUMN problem text NOT NULL DEFAULT '' CHECK(problem IN ('','truncated','replaced','integrity_conflict','invalid_event','quota_exceeded','missing'));
ALTER TABLE trace_revisions ADD COLUMN source_manifest jsonb NOT NULL DEFAULT '{}' CHECK(jsonb_typeof(source_manifest)='object'),
 ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE trace_nodes ADD COLUMN step_id bigint NOT NULL DEFAULT 0,
 ADD COLUMN is_error boolean NOT NULL DEFAULT false;
CREATE INDEX trace_revision_history ON trace_revisions(attempt_id,created_at,id);
CREATE INDEX trace_node_filter ON trace_nodes(trace_revision_id,target_kind,node_order);
-- A sealed revision carries its own source boundary; closing a later revision
-- never mutates the manifest, nodes or score targets of an earlier revision.
CREATE TABLE trace_collections (
 attempt_id uuid PRIMARY KEY REFERENCES attempts(id),
 state text NOT NULL CHECK(state IN ('pending','complete','partial','error')),
 completeness text NOT NULL CHECK(completeness IN ('complete','gapped','unavailable')),
 reason text NOT NULL DEFAULT '', updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER preserve_history BEFORE DELETE ON trace_offsets FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'evidence downgrade requires restoring schema and artifact backups'; END $$;
-- +goose StatementEnd
