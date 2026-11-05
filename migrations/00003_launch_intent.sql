-- +goose Up
ALTER TABLE attempts ADD COLUMN launch_requested_at timestamptz;
-- +goose StatementBegin
CREATE FUNCTION acp_launch_intent_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.launch_requested_at IS NOT NULL AND NEW.launch_requested_at IS DISTINCT FROM OLD.launch_requested_at THEN
        RAISE EXCEPTION 'launch intent cannot be erased or reset' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER immutable_launch_intent BEFORE UPDATE OF launch_requested_at ON attempts
    FOR EACH ROW EXECUTE FUNCTION acp_launch_intent_immutable();

-- +goose Down
DROP TRIGGER immutable_launch_intent ON attempts;
DROP FUNCTION acp_launch_intent_immutable();
ALTER TABLE attempts DROP COLUMN launch_requested_at;
