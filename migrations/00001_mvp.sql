-- +goose Up
CREATE TABLE dataset_versions (
    id uuid PRIMARY KEY,
    name text NOT NULL,
    version text NOT NULL,
    manifest_sha256 text NOT NULL CHECK (manifest_sha256 ~ '^[0-9a-f]{64}$'),
    source_sha256 text NOT NULL CHECK (source_sha256 ~ '^[0-9a-f]{64}$'),
    manifest_json jsonb NOT NULL CHECK (jsonb_typeof(manifest_json) = 'object'),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (name, version)
);
CREATE TABLE agent_profiles (
    id uuid PRIMARY KEY,
    name text NOT NULL,
    revision text NOT NULL,
    config_json jsonb NOT NULL CHECK (jsonb_typeof(config_json) = 'object'),
    config_sha256 text NOT NULL CHECK (config_sha256 ~ '^[0-9a-f]{64}$'),
    runner_image_id text NOT NULL CHECK (runner_image_id ~ '^(sha256:[0-9a-f]{64}|[^[:space:]]+@sha256:[0-9a-f]{64})$'),
    source_kind text NOT NULL CHECK (source_kind IN ('fake','real')),
    enabled boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (name, revision)
);
CREATE TABLE tasks (
    id uuid PRIMARY KEY,
    dataset_version_id uuid NOT NULL REFERENCES dataset_versions(id),
    case_id text NOT NULL,
    profile_id uuid NOT NULL REFERENCES agent_profiles(id),
    input_snapshot jsonb NOT NULL CHECK (jsonb_typeof(input_snapshot) = 'object'),
    input_sha256 text NOT NULL CHECK (input_sha256 ~ '^[0-9a-f]{64}$'),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE attempts (
    id uuid PRIMARY KEY,
    task_id uuid NOT NULL REFERENCES tasks(id),
    ordinal integer NOT NULL CHECK (ordinal > 0),
    river_job_id bigint,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','cancelling','cleanup_required','succeeded','failed','timed_out','cancelled')),
    verdict text NOT NULL DEFAULT 'not_run' CHECK (verdict IN ('passed','failed','error','not_run')),
    error_category text,
    cancel_requested_at timestamptz,
    started_at timestamptz,
    finished_at timestamptz,
    result_json jsonb,
    artifact_manifest jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (task_id, ordinal),
    UNIQUE (task_id, id),
    CHECK ((state IN ('succeeded','failed','timed_out','cancelled')) = (finished_at IS NOT NULL)),
    CHECK (state <> 'failed' OR error_category IS NOT NULL),
    CHECK (state <> 'succeeded' OR verdict IN ('passed','failed')),
    CHECK (verdict <> 'passed' OR state = 'succeeded'),
    CHECK (state NOT IN ('queued','running','cancelling','cleanup_required','timed_out','cancelled') OR verdict = 'not_run')
);
CREATE UNIQUE INDEX attempts_one_active ON attempts(task_id)
    WHERE state IN ('queued','running','cancelling','cleanup_required');
CREATE INDEX tasks_created_id ON tasks(created_at DESC, id DESC);
CREATE INDEX attempts_reconcile ON attempts(created_at, id)
    WHERE state IN ('queued','running','cancelling','cleanup_required');
CREATE TABLE evaluation_batches (
    id uuid PRIMARY KEY,
    dataset_version_id uuid NOT NULL REFERENCES dataset_versions(id),
    profile_id uuid NOT NULL REFERENCES agent_profiles(id),
    selected_case_ids jsonb NOT NULL CHECK (jsonb_typeof(selected_case_ids) = 'array' AND jsonb_array_length(selected_case_ids) BETWEEN 1 AND 50),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE batch_items (
    batch_id uuid NOT NULL REFERENCES evaluation_batches(id),
    case_id text NOT NULL,
    task_id uuid NOT NULL REFERENCES tasks(id),
    attempt_id uuid NOT NULL,
    PRIMARY KEY (batch_id, case_id),
    FOREIGN KEY (task_id, attempt_id) REFERENCES attempts(task_id, id)
);
CREATE TABLE api_idempotency (
    operation text NOT NULL,
    key text NOT NULL,
    request_sha256 text NOT NULL CHECK (request_sha256 ~ '^[0-9a-f]{64}$'),
    response_status integer NOT NULL CHECK (response_status BETWEEN 200 AND 299),
    response_json jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (operation, key)
);

-- Immutable evidence must survive caller mistakes as well as process restarts.
-- +goose StatementBegin
CREATE FUNCTION acp_reject_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% records are immutable', TG_TABLE_NAME USING ERRCODE = '23514';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER immutable_dataset BEFORE UPDATE ON dataset_versions FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_profile BEFORE UPDATE OF id,name,revision,config_json,config_sha256,runner_image_id,source_kind ON agent_profiles FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_task BEFORE UPDATE ON tasks FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_batch BEFORE UPDATE ON evaluation_batches FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_batch_item BEFORE UPDATE ON batch_items FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_idempotency BEFORE UPDATE ON api_idempotency FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
-- +goose StatementBegin
CREATE FUNCTION acp_attempt_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.id,OLD.task_id,OLD.ordinal,OLD.created_at) IS DISTINCT FROM (NEW.id,NEW.task_id,NEW.ordinal,NEW.created_at) THEN
        RAISE EXCEPTION 'attempt identity is immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.state IN ('succeeded','failed','timed_out','cancelled') THEN
        RAISE EXCEPTION 'terminal attempt is immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.cancel_requested_at IS NOT NULL AND NEW.cancel_requested_at IS DISTINCT FROM OLD.cancel_requested_at THEN
        RAISE EXCEPTION 'cancellation is irreversible' USING ERRCODE = '23514';
    END IF;
    IF NEW.cancel_requested_at IS NOT NULL AND NEW.state IN ('succeeded','failed','timed_out') THEN
        RAISE EXCEPTION 'cancellation wins over completion' USING ERRCODE = '23514';
    END IF;
    IF OLD.state IN ('cancelling','cleanup_required') AND NEW.state IN ('queued','running') OR OLD.state = 'running' AND NEW.state = 'queued' THEN
        RAISE EXCEPTION 'attempt cannot move backwards' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER attempt_transition BEFORE UPDATE ON attempts FOR EACH ROW EXECUTE FUNCTION acp_attempt_transition();

-- +goose Down
DROP TABLE api_idempotency, batch_items, evaluation_batches, attempts, tasks, agent_profiles, dataset_versions;
DROP FUNCTION acp_reject_update();
DROP FUNCTION acp_attempt_transition();
