-- +goose Up
-- JSONB is an index projection: it does not retain the numeric spelling used
-- by the original event hash. Keep those canonical bytes as immutable evidence.
-- Existing events are not rewritten; a verified source replay can fill gaps.
CREATE TABLE trace_event_payloads (
 attempt_id uuid NOT NULL, source_id text NOT NULL, source_seq bigint NOT NULL,
 canonical_payload text NOT NULL CHECK(octet_length(canonical_payload)<=16384 AND jsonb_typeof(canonical_payload::jsonb)='object'),
 PRIMARY KEY(attempt_id,source_id,source_seq),
 FOREIGN KEY(attempt_id,source_id,source_seq) REFERENCES trace_events(attempt_id,source_id,source_seq)
);
CREATE TRIGGER immutable_evidence BEFORE UPDATE OR DELETE ON trace_event_payloads FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

ALTER TABLE trace_collections ADD COLUMN trace_revision_id uuid,
 ADD FOREIGN KEY(attempt_id,trace_revision_id) REFERENCES trace_revisions(attempt_id,id);
UPDATE trace_collections c SET trace_revision_id=r.id FROM (
 SELECT DISTINCT ON(attempt_id) attempt_id,id FROM trace_revisions ORDER BY attempt_id,created_at DESC,id DESC
) r WHERE r.attempt_id=c.attempt_id;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'evidence downgrade requires restoring schema and artifact backups'; END $$;
-- +goose StatementEnd
