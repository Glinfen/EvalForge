-- +goose Up
-- Existing immutable events retain their JSONB and any schema-10 receipt.
-- New events carry the authenticated bytes on the indexed event row itself.
ALTER TABLE trace_events
 ADD COLUMN canonical_payload text,
 ALTER COLUMN payload DROP NOT NULL,
 ADD CONSTRAINT trace_event_one_payload CHECK ((payload IS NULL) <> (canonical_payload IS NULL)) NOT VALID,
 ADD CONSTRAINT trace_event_original_valid CHECK (
   octet_length(canonical_payload)<=16384 AND jsonb_typeof(canonical_payload::jsonb)='object'
   AND octet_length(canonical_payload::jsonb::text)<=16384
 ) NOT VALID;

-- Polling a source for missing originals only needs to inspect legacy keys.
CREATE INDEX trace_events_legacy_source_idx ON trace_events(attempt_id,source_id,source_seq)
 WHERE canonical_payload IS NULL;

CREATE VIEW trace_event_evidence AS
 SELECT e.attempt_id,e.source_id,e.source_seq,e.ingest_seq,e.sha256,e.payload AS legacy_payload,
        COALESCE(e.canonical_payload, (SELECT p.canonical_payload FROM trace_event_payloads p
            WHERE (p.attempt_id,p.source_id,p.source_seq)=(e.attempt_id,e.source_id,e.source_seq))) AS original
 FROM trace_events e;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'evidence downgrade requires restoring schema and artifact backups'; END $$;
-- +goose StatementEnd
