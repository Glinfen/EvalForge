-- +goose Up
-- Existing installations belong to the original single deployment, mvp.
ALTER TABLE attempts ADD COLUMN deployment_id text NOT NULL DEFAULT 'mvp'
    CHECK (deployment_id ~ '^[a-z0-9][a-z0-9-]{0,47}$');
CREATE INDEX attempts_deployment_reconcile ON attempts(deployment_id,id)
    WHERE state IN ('queued','running','cancelling','cleanup_required');
CREATE TRIGGER immutable_attempt_deployment BEFORE UPDATE OF deployment_id ON attempts
    FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- +goose Down
DROP TRIGGER immutable_attempt_deployment ON attempts;
DROP INDEX attempts_deployment_reconcile;
ALTER TABLE attempts DROP COLUMN deployment_id;
