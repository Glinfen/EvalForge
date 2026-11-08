-- +goose Up
-- One observation time has one meaning. Do not pick arbitrary evidence by UUID.
ALTER TABLE profile_preparations ADD CONSTRAINT preparations_observation_unique UNIQUE(profile_id,checked_at);
ALTER TABLE deployment_readiness ADD COLUMN preparation_sha256 text NOT NULL DEFAULT '' CHECK(preparation_sha256='' OR preparation_sha256 ~ '^[0-9a-f]{64}$');
-- +goose StatementBegin
CREATE FUNCTION acp_catalog_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM agent_profiles WHERE id=NEW.profile_id AND protocol_major=2 AND config_sha256=NEW.config_sha256 AND runner_image_id=NEW.executor_image AND config_json->'versions'->>'adapter'=NEW.adapter_version) THEN
  RAISE EXCEPTION 'catalog observation identity mismatch' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER preparation_binding BEFORE INSERT ON profile_preparations FOR EACH ROW EXECUTE FUNCTION acp_catalog_binding();
CREATE TRIGGER readiness_binding BEFORE INSERT ON deployment_readiness FOR EACH ROW EXECUTE FUNCTION acp_catalog_binding();
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'catalog downgrade requires restoring schema and evidence backups'; END $$;
-- +goose StatementEnd
