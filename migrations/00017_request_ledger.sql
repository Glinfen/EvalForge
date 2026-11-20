-- +goose Up
CREATE TABLE usage_sessions (
 owner_kind text NOT NULL, owner_id uuid NOT NULL, token_hash text NOT NULL UNIQUE,
 provider text NOT NULL, account_ref text NOT NULL, model text NOT NULL, effort text NOT NULL,
 wire text NOT NULL CHECK(wire IN ('responses','chat')), route jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(owner_kind,owner_id), FOREIGN KEY(owner_kind,owner_id) REFERENCES execution_sessions
);
CREATE TABLE usage_requests (
 id uuid PRIMARY KEY, owner_kind text NOT NULL, owner_id uuid NOT NULL, path text NOT NULL,
 client_request_id text NOT NULL, logical_request_id text NOT NULL, retry_ordinal int CHECK(retry_ordinal>=0),
 started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(owner_kind,owner_id) REFERENCES usage_sessions
);
CREATE INDEX usage_requests_owner ON usage_requests(owner_kind,owner_id,started_at,id);
CREATE TABLE usage_revisions (
 revision bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, request_id uuid NOT NULL REFERENCES usage_requests,
 fingerprint text NOT NULL, observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 state text NOT NULL CHECK(state IN ('pending','estimated','provider_billed','no_charge','unknown','conflict')),
 evidence jsonb NOT NULL, native_amount numeric CHECK(native_amount>=0), usd numeric CHECK(usd>=0),
 UNIQUE(request_id,fingerprint), CHECK((usd IS NOT NULL)=(state IN ('estimated','provider_billed','no_charge'))),
 CHECK(state<>'no_charge' OR usd=0)
);
CREATE INDEX usage_request_revisions ON usage_revisions(request_id,revision DESC);
CREATE TABLE usage_receipts (
 deployment_id text NOT NULL, provider text NOT NULL, account_ref text NOT NULL, receipt_id text NOT NULL,
 request_id uuid NOT NULL REFERENCES usage_requests, PRIMARY KEY(deployment_id,provider,account_ref,receipt_id)
);
CREATE TABLE usage_due (
 request_id uuid PRIMARY KEY REFERENCES usage_requests,
 next_check timestamptz NOT NULL DEFAULT now()+interval '2 minutes'
);
CREATE INDEX usage_due_time ON usage_due(next_check,request_id);
CREATE TABLE usage_history (
 attempt_id uuid NOT NULL REFERENCES attempts, fingerprint text NOT NULL, evidence jsonb NOT NULL,
 imported_at timestamptz NOT NULL DEFAULT clock_timestamp(), PRIMARY KEY(attempt_id,fingerprint)
);
CREATE TRIGGER immutable_usage_session BEFORE UPDATE OR DELETE ON usage_sessions FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_usage_request BEFORE UPDATE OR DELETE ON usage_requests FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_usage_revision BEFORE UPDATE OR DELETE ON usage_revisions FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_usage_receipt BEFORE UPDATE OR DELETE ON usage_receipts FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_usage_history BEFORE UPDATE OR DELETE ON usage_history FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- +goose Down
DROP TABLE usage_history,usage_due,usage_receipts,usage_revisions,usage_requests,usage_sessions;
