-- +goose Up
ALTER TABLE experiments ADD COLUMN name text NOT NULL DEFAULT '' CHECK(char_length(name)<=120);
ALTER TABLE experiments ADD COLUMN purpose text NOT NULL DEFAULT 'normal' CHECK(purpose IN ('normal','acceptance'));
ALTER TABLE experiments ADD COLUMN acceptance_manifest_sha256 text NOT NULL DEFAULT '';
ALTER TABLE experiments ADD CONSTRAINT experiment_acceptance_identity CHECK(
 (purpose='normal' AND acceptance_manifest_sha256='') OR
 (purpose='acceptance' AND source_kind='real' AND acceptance_manifest_sha256 ~ '^[0-9a-f]{64}$'));
-- The existing freeze trigger compares all columns except sealed, including
-- these added fields; legacy schema-6 plans retain their normal purpose.
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'experiment downgrade requires restoring schema and evidence backups'; END $$;
-- +goose StatementEnd
