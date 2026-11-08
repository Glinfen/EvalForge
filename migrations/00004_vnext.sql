-- +goose Up
-- Keep the historical rows and their JSON bytes/meaning. Major 1 is the only
-- default: new callers must explicitly opt in to every v2 identity.
ALTER TABLE dataset_versions ADD COLUMN protocol_major integer NOT NULL DEFAULT 1 CHECK (protocol_major IN (1,2)), ADD UNIQUE(id,protocol_major);
ALTER TABLE agent_profiles ADD COLUMN protocol_major integer NOT NULL DEFAULT 1 CHECK (protocol_major IN (1,2)), ADD UNIQUE(id,protocol_major);
ALTER TABLE tasks ADD COLUMN protocol_major integer NOT NULL DEFAULT 1 CHECK (protocol_major IN (1,2)), ADD UNIQUE(id,protocol_major),
 ADD FOREIGN KEY(dataset_version_id,protocol_major) REFERENCES dataset_versions(id,protocol_major),
 ADD FOREIGN KEY(profile_id,protocol_major) REFERENCES agent_profiles(id,protocol_major);
ALTER TABLE attempts ADD COLUMN protocol_major integer NOT NULL DEFAULT 1 CHECK (protocol_major IN (1,2)), ADD UNIQUE(id,protocol_major),
 ADD FOREIGN KEY(task_id,protocol_major) REFERENCES tasks(id,protocol_major);
ALTER TABLE dataset_versions ADD CHECK (COALESCE(manifest_json->>'schema_version','1.0') = protocol_major::text || '.0');
ALTER TABLE agent_profiles ADD CHECK (COALESCE(config_json->>'schema_version','1.0') = protocol_major::text || '.0');
ALTER TABLE tasks ADD CHECK (COALESCE(input_snapshot->>'schema_version','1.0') = protocol_major::text || '.0');
-- PostgreSQL names the third table CHECK in 00001 attempts_check2. Only this
-- coupling is relaxed; all cancellation, terminal and v1 checks remain active.
ALTER TABLE attempts DROP CONSTRAINT attempts_check2;
ALTER TABLE attempts ADD CONSTRAINT attempts_versioned_success CHECK (protocol_major=2 OR state<>'succeeded' OR verdict IN ('passed','failed')),
 ADD CONSTRAINT attempts_v2_verdict CHECK (protocol_major=1 OR verdict='not_run'),
 ADD CHECK (result_json IS NULL OR COALESCE(result_json->>'protocol_version','1.0')=protocol_major::text || '.0');
CREATE TRIGGER immutable_profile_version BEFORE UPDATE OF protocol_major ON agent_profiles FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
CREATE TRIGGER immutable_attempt_version BEFORE UPDATE OF protocol_major ON attempts FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

-- TASK-04 consumes these records; API code never needs Docker or credentials.
ALTER TABLE agent_profiles ADD UNIQUE(id,config_sha256,runner_image_id);
CREATE TABLE profile_preparations (
 id uuid PRIMARY KEY, profile_id uuid NOT NULL, config_sha256 text NOT NULL, executor_image text NOT NULL,
 adapter_version text NOT NULL, state text NOT NULL CHECK(state IN ('prepared','verified','disabled')),
 evidence jsonb NOT NULL CHECK(jsonb_typeof(evidence)='object'), checked_at timestamptz NOT NULL,
 FOREIGN KEY(profile_id,config_sha256,executor_image) REFERENCES agent_profiles(id,config_sha256,runner_image_id)
);
CREATE INDEX profile_preparations_latest ON profile_preparations(profile_id,checked_at DESC,id DESC);
CREATE TABLE deployment_readiness (
 deployment_id text NOT NULL CHECK(deployment_id ~ '^[a-z0-9][a-z0-9_.-]{0,63}$'),
 profile_id uuid NOT NULL, config_sha256 text NOT NULL, executor_image text NOT NULL, adapter_version text NOT NULL,
 credential_state text NOT NULL CHECK(credential_state IN ('configured','unconfigured','unknown')),
 resource_state text NOT NULL CHECK(resource_state IN ('ready','not_ready','unknown')),
 reason_codes jsonb NOT NULL CHECK(jsonb_typeof(reason_codes)='array'), checked_at timestamptz NOT NULL,
 PRIMARY KEY(deployment_id,profile_id,config_sha256,executor_image,adapter_version),
 FOREIGN KEY(profile_id,config_sha256,executor_image) REFERENCES agent_profiles(id,config_sha256,runner_image_id)
);
CREATE TRIGGER readiness_identity BEFORE UPDATE OF deployment_id,profile_id,config_sha256,executor_image,adapter_version ON deployment_readiness FOR EACH ROW EXECUTE FUNCTION acp_reject_update();

CREATE TABLE experiments (
 id uuid PRIMARY KEY,
 dataset_version_id uuid NOT NULL,
 protocol_major integer NOT NULL DEFAULT 2 CHECK(protocol_major=2),
 profile_ids uuid[] NOT NULL CHECK(cardinality(profile_ids) BETWEEN 1 AND 2),
 evaluation_protocol jsonb NOT NULL CHECK(jsonb_typeof(evaluation_protocol)='object'),
 source_kind text NOT NULL CHECK(source_kind IN ('fake','real')),
 plan jsonb NOT NULL CHECK(jsonb_typeof(plan)='object'),
 sealed boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(dataset_version_id,protocol_major) REFERENCES dataset_versions(id,protocol_major)
);
CREATE INDEX experiments_created_id ON experiments(created_at DESC,id DESC);
CREATE TABLE experiment_samples (
 experiment_id uuid NOT NULL REFERENCES experiments(id),
 task_id uuid NOT NULL UNIQUE REFERENCES tasks(id),
 case_id text NOT NULL,
 profile_id uuid NOT NULL REFERENCES agent_profiles(id),
 repeat_index integer NOT NULL DEFAULT 1 CHECK(repeat_index=1),
 PRIMARY KEY(experiment_id,case_id,profile_id,repeat_index),
 UNIQUE(experiment_id,task_id)
);
-- +goose StatementBegin
CREATE FUNCTION acp_experiment_binding() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE p uuid; e experiments; t tasks;
BEGIN
 IF TG_TABLE_NAME='experiments' THEN
  IF cardinality(NEW.profile_ids)=2 AND NEW.profile_ids[1]=NEW.profile_ids[2] THEN RAISE EXCEPTION 'duplicate profiles' USING ERRCODE='23514'; END IF;
  FOREACH p IN ARRAY NEW.profile_ids LOOP
   IF NOT EXISTS(SELECT 1 FROM agent_profiles WHERE id=p AND protocol_major=2 AND source_kind=NEW.source_kind) THEN RAISE EXCEPTION 'incompatible experiment profile' USING ERRCODE='23514'; END IF;
  END LOOP;
 ELSE
  SELECT * INTO STRICT e FROM experiments WHERE id=NEW.experiment_id FOR UPDATE;
  IF e.sealed THEN RAISE EXCEPTION 'experiment membership frozen' USING ERRCODE='23514'; END IF;
  SELECT * INTO STRICT t FROM tasks WHERE id=NEW.task_id;
  IF t.protocol_major<>2 OR t.dataset_version_id<>e.dataset_version_id OR t.case_id<>NEW.case_id OR t.profile_id<>NEW.profile_id OR NOT(NEW.profile_id=ANY(e.profile_ids)) THEN RAISE EXCEPTION 'sample membership mismatch' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER experiment_binding BEFORE INSERT ON experiments FOR EACH ROW EXECUTE FUNCTION acp_experiment_binding();
CREATE TRIGGER sample_binding BEFORE INSERT ON experiment_samples FOR EACH ROW EXECUTE FUNCTION acp_experiment_binding();
-- +goose StatementBegin
CREATE FUNCTION acp_experiment_freeze() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.sealed THEN RAISE EXCEPTION 'create experiment before sealing members' USING ERRCODE='23514'; END IF;
 ELSE
  IF OLD.sealed OR NOT NEW.sealed OR (to_jsonb(OLD)-'sealed') IS DISTINCT FROM (to_jsonb(NEW)-'sealed') OR NOT EXISTS(SELECT 1 FROM experiment_samples WHERE experiment_id=NEW.id) THEN RAISE EXCEPTION 'experiment inputs/membership frozen' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER experiment_freeze BEFORE INSERT OR UPDATE ON experiments FOR EACH ROW EXECUTE FUNCTION acp_experiment_freeze();

CREATE TABLE evaluator_revisions (
 id uuid PRIMARY KEY, name text NOT NULL, revision text NOT NULL,
 code_sha256 text NOT NULL CHECK(code_sha256 ~ '^[0-9a-f]{64}$'),
 image text NOT NULL CHECK(image ~ '^(sha256:[0-9a-f]{64}|[^[:space:]]+@sha256:[0-9a-f]{64})$'),
 config jsonb NOT NULL CHECK(jsonb_typeof(config)='object'),
 requirements jsonb NOT NULL CHECK(jsonb_typeof(requirements)='object'),
 metrics jsonb NOT NULL CHECK(jsonb_typeof(metrics)='array' AND jsonb_array_length(metrics)>0),
 timeout_ms bigint NOT NULL CHECK(timeout_ms>0), network boolean NOT NULL DEFAULT false, uses_model boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(name,revision)
);
CREATE TABLE grade_runs (
 id uuid PRIMARY KEY,
 attempt_id uuid NOT NULL,
 protocol_major integer NOT NULL DEFAULT 2 CHECK(protocol_major=2),
 evaluator_revision_id uuid NOT NULL REFERENCES evaluator_revisions(id),
 input_manifest jsonb NOT NULL CHECK(jsonb_typeof(input_manifest)='object'),
 input_sha256 text NOT NULL CHECK(input_sha256 ~ '^[0-9a-f]{64}$'),
 trigger text NOT NULL CHECK(trigger IN ('initial','regrade','retry','rule','judge','human')),
 retry_of uuid, parent_id uuid,
 state text NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','running','succeeded','failed','cancelled','cleanup_required')),
 error_category text, cancel_requested_at timestamptz, started_at timestamptz, finished_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(attempt_id,id),
 FOREIGN KEY(attempt_id,protocol_major) REFERENCES attempts(id,protocol_major),
 FOREIGN KEY(attempt_id,retry_of) REFERENCES grade_runs(attempt_id,id),
 FOREIGN KEY(attempt_id,parent_id) REFERENCES grade_runs(attempt_id,id),
 CHECK(retry_of IS DISTINCT FROM id AND parent_id IS DISTINCT FROM id),
 CHECK((trigger='retry')=(retry_of IS NOT NULL)),
 CHECK((state IN ('succeeded','failed','cancelled'))=(finished_at IS NOT NULL)),
 CHECK(state<>'failed' OR error_category IS NOT NULL)
);
CREATE UNIQUE INDEX grade_runs_initial ON grade_runs(attempt_id) WHERE trigger='initial';
CREATE INDEX grade_runs_attempt_created ON grade_runs(attempt_id,created_at,id);
-- +goose StatementBegin
CREATE FUNCTION acp_grade_transition() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF (to_jsonb(OLD)-ARRAY['state','error_category','cancel_requested_at','started_at','finished_at']) IS DISTINCT FROM (to_jsonb(NEW)-ARRAY['state','error_category','cancel_requested_at','started_at','finished_at']) OR OLD.state IN ('succeeded','failed','cancelled') THEN RAISE EXCEPTION 'grade inputs/terminal record immutable' USING ERRCODE='23514'; END IF;
 IF OLD.cancel_requested_at IS NOT NULL AND NEW.cancel_requested_at IS DISTINCT FROM OLD.cancel_requested_at OR NEW.cancel_requested_at IS NOT NULL AND NEW.state IN ('succeeded','failed') THEN RAISE EXCEPTION 'grade cancellation irreversible' USING ERRCODE='23514'; END IF;
 IF OLD.state='cleanup_required' AND NEW.state IN ('queued','running') OR OLD.state='running' AND NEW.state='queued' THEN RAISE EXCEPTION 'grade cannot move backwards' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER grade_transition BEFORE UPDATE ON grade_runs FOR EACH ROW EXECUTE FUNCTION acp_grade_transition();

CREATE TABLE execution_sessions (
 owner_kind text NOT NULL CHECK(owner_kind IN ('attempt','grade')), owner_id uuid NOT NULL,
 attempt_id uuid NOT NULL REFERENCES attempts(id), grade_run_id uuid,
 initial_grade_id uuid,
 deployment_id text NOT NULL CHECK(deployment_id ~ '^[a-z0-9][a-z0-9_.-]{0,63}$'),
 supervisor_name text NOT NULL UNIQUE, trial_id text NOT NULL UNIQUE,
 input_sha256 text NOT NULL CHECK(input_sha256 ~ '^[0-9a-f]{64}$'),
 executor_image text NOT NULL CHECK(executor_image ~ '^(sha256:[0-9a-f]{64}|[^[:space:]]+@sha256:[0-9a-f]{64})$'),
 resource_plan jsonb NOT NULL CHECK(jsonb_typeof(resource_plan)='object'),
 resource_plan_sha256 text NOT NULL CHECK(resource_plan_sha256 ~ '^[0-9a-f]{64}$'),
 launch_requested_at timestamptz, deadline timestamptz, resources_stopped_at timestamptz,
 PRIMARY KEY(owner_kind,owner_id),
 FOREIGN KEY(attempt_id,grade_run_id) REFERENCES grade_runs(attempt_id,id),
 FOREIGN KEY(attempt_id,initial_grade_id) REFERENCES grade_runs(attempt_id,id),
 CHECK((owner_kind='attempt' AND owner_id=attempt_id AND grade_run_id IS NULL AND initial_grade_id IS NOT NULL) OR (owner_kind='grade' AND owner_id=grade_run_id AND grade_run_id IS NOT NULL AND initial_grade_id IS NULL)),
 CHECK((launch_requested_at IS NULL)=(deadline IS NULL)), CHECK(deadline>launch_requested_at)
);
CREATE TABLE execution_resources (
 owner_kind text NOT NULL, owner_id uuid NOT NULL, resource_key text NOT NULL,
 kind text NOT NULL CHECK(kind IN ('container','network','volume')),
 compose_project text NOT NULL, role text NOT NULL, expected_labels jsonb NOT NULL CHECK(jsonb_typeof(expected_labels)='object'),
 actual_id text, validated_at timestamptz,
 state text NOT NULL DEFAULT 'intended' CHECK(state IN ('intended','created','stopped','removed','unknown')),
 PRIMARY KEY(owner_kind,owner_id,resource_key),
 FOREIGN KEY(owner_kind,owner_id) REFERENCES execution_sessions(owner_kind,owner_id),
 CHECK((actual_id IS NULL)=(validated_at IS NULL)), CHECK(state NOT IN ('created','stopped','removed') OR actual_id IS NOT NULL)
);
-- +goose StatementBegin
CREATE FUNCTION acp_execution_frozen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='execution_sessions' THEN
  IF (to_jsonb(OLD)-ARRAY['launch_requested_at','deadline','resources_stopped_at']) IS DISTINCT FROM (to_jsonb(NEW)-ARRAY['launch_requested_at','deadline','resources_stopped_at']) OR OLD.launch_requested_at IS NOT NULL AND (OLD.launch_requested_at,OLD.deadline) IS DISTINCT FROM (NEW.launch_requested_at,NEW.deadline) OR OLD.resources_stopped_at IS NOT NULL AND NEW.resources_stopped_at IS DISTINCT FROM OLD.resources_stopped_at THEN RAISE EXCEPTION 'session identity/deadline frozen' USING ERRCODE='23514'; END IF;
 ELSE
  IF (to_jsonb(OLD)-ARRAY['actual_id','validated_at','state']) IS DISTINCT FROM (to_jsonb(NEW)-ARRAY['actual_id','validated_at','state']) OR OLD.actual_id IS NOT NULL AND (OLD.actual_id,OLD.validated_at) IS DISTINCT FROM (NEW.actual_id,NEW.validated_at) OR OLD.state='removed' THEN RAISE EXCEPTION 'resource identity frozen' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER session_frozen BEFORE UPDATE ON execution_sessions FOR EACH ROW EXECUTE FUNCTION acp_execution_frozen();
CREATE TRIGGER resource_frozen BEFORE UPDATE ON execution_resources FOR EACH ROW EXECUTE FUNCTION acp_execution_frozen();
-- +goose StatementBegin
CREATE FUNCTION acp_v2_terminal_resources() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='attempts' THEN
  IF TG_OP='DELETE' THEN
   IF OLD.protocol_major=2 THEN RAISE EXCEPTION 'v2 attempt history immutable' USING ERRCODE='23514'; END IF;
   RETURN OLD;
  END IF;
  IF NEW.protocol_major=2 AND NEW.state IN ('succeeded','failed','timed_out','cancelled') AND NOT EXISTS(SELECT 1 FROM execution_sessions WHERE owner_kind='attempt' AND owner_id=NEW.id AND resources_stopped_at IS NOT NULL) THEN RAISE EXCEPTION 'v2 terminal requires resource confirmation' USING ERRCODE='23514'; END IF;
 ELSE
  IF NEW.state IN ('succeeded','failed','cancelled') AND NOT EXISTS(SELECT 1 FROM execution_sessions WHERE owner_kind=CASE WHEN NEW.trigger='initial' THEN 'attempt' ELSE 'grade' END AND owner_id=CASE WHEN NEW.trigger='initial' THEN NEW.attempt_id ELSE NEW.id END AND resources_stopped_at IS NOT NULL) THEN RAISE EXCEPTION 'terminal grade requires resource confirmation' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER v2_attempt_resources BEFORE INSERT OR UPDATE OR DELETE ON attempts FOR EACH ROW EXECUTE FUNCTION acp_v2_terminal_resources();
CREATE TRIGGER grade_resources BEFORE INSERT OR UPDATE ON grade_runs FOR EACH ROW EXECUTE FUNCTION acp_v2_terminal_resources();

CREATE TABLE artifacts (
 id uuid PRIMARY KEY, owner_kind text NOT NULL, owner_id uuid NOT NULL, role text NOT NULL,
 relative_path text NOT NULL CHECK(relative_path<>'' AND relative_path !~ '(^/|\\|:|(^|/)\.\.?(/|$)|//)'),
 size bigint NOT NULL CHECK(size BETWEEN 0 AND 268435456),
 sha256 text NOT NULL CHECK(sha256 ~ '^[0-9a-f]{64}$'),
 state text NOT NULL CHECK(state IN ('staged','published','missing','quarantined')),
 redaction_version text NOT NULL,
 FOREIGN KEY(owner_kind,owner_id) REFERENCES execution_sessions(owner_kind,owner_id),
 UNIQUE(owner_kind,owner_id,relative_path), UNIQUE(id,sha256),
 CHECK(role<>'raw_trace' OR size<=67108864)
);
-- +goose StatementBegin
CREATE FUNCTION acp_artifact_publish() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.state<>'staged' OR (to_jsonb(OLD)-'state') IS DISTINCT FROM (to_jsonb(NEW)-'state') THEN RAISE EXCEPTION 'artifact evidence frozen' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER artifact_publish BEFORE UPDATE ON artifacts FOR EACH ROW EXECUTE FUNCTION acp_artifact_publish();
CREATE TABLE trace_streams (
 attempt_id uuid PRIMARY KEY REFERENCES attempts(id), next_ingest_seq bigint NOT NULL DEFAULT 1 CHECK(next_ingest_seq>0),
 completeness text NOT NULL DEFAULT 'unavailable' CHECK(completeness IN ('complete','gapped','unavailable'))
);
CREATE TABLE trace_events (
 attempt_id uuid NOT NULL REFERENCES trace_streams(attempt_id), source_id text NOT NULL,
 source_seq bigint NOT NULL CHECK(source_seq>=0), ingest_seq bigint NOT NULL CHECK(ingest_seq>0),
 sha256 text NOT NULL CHECK(sha256 ~ '^[0-9a-f]{64}$'),
 payload jsonb NOT NULL CHECK(jsonb_typeof(payload)='object' AND octet_length(payload::text)<=16384),
 PRIMARY KEY(attempt_id,source_id,source_seq), UNIQUE(attempt_id,ingest_seq)
);
CREATE TABLE trace_offsets (
 attempt_id uuid NOT NULL REFERENCES trace_streams(attempt_id), source_id text NOT NULL,
 file_identity text NOT NULL, byte_offset bigint NOT NULL CHECK(byte_offset>=0),
 PRIMARY KEY(attempt_id,source_id)
);
CREATE TABLE trace_revisions (
 id uuid PRIMARY KEY, attempt_id uuid NOT NULL REFERENCES attempts(id),
 native_manifest_sha256 text NOT NULL CHECK(native_manifest_sha256 ~ '^[0-9a-f]{64}$'),
 converter_revision text NOT NULL, atif_schema text NOT NULL, artifact_id uuid NOT NULL,
 artifact_sha256 text NOT NULL, coverage text NOT NULL CHECK(coverage IN ('complete','gapped','unavailable')),
 FOREIGN KEY(artifact_id,artifact_sha256) REFERENCES artifacts(id,sha256), UNIQUE(attempt_id,id)
);
CREATE TABLE trace_nodes (
 trace_revision_id uuid NOT NULL REFERENCES trace_revisions(id), node_key text NOT NULL,
 node_order bigint NOT NULL CHECK(node_order>=0), target_kind text NOT NULL CHECK(target_kind IN ('step','tool_call','model_call','guardrail_event')),
 target_ref jsonb NOT NULL CHECK(jsonb_typeof(target_ref)='object'),
 PRIMARY KEY(trace_revision_id,node_key), UNIQUE(trace_revision_id,node_order)
);
-- +goose StatementBegin
CREATE FUNCTION acp_trace_revision_artifact() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM artifacts a JOIN execution_sessions s ON (a.owner_kind,a.owner_id)=(s.owner_kind,s.owner_id) WHERE a.id=NEW.artifact_id AND a.sha256=NEW.artifact_sha256 AND a.state='published' AND s.attempt_id=NEW.attempt_id) THEN RAISE EXCEPTION 'trace revision requires published source artifact' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER trace_revision_artifact BEFORE INSERT ON trace_revisions FOR EACH ROW EXECUTE FUNCTION acp_trace_revision_artifact();

CREATE TABLE scores (
 id uuid PRIMARY KEY, grade_run_id uuid NOT NULL REFERENCES grade_runs(id),
 metric_key text NOT NULL, metric_version text NOT NULL,
 target_kind text NOT NULL CHECK(target_kind IN ('attempt','step','tool_call','model_call','guardrail_event')), target_key text NOT NULL, target_ref jsonb,
 status text NOT NULL CHECK(status IN ('valid','not_supported','not_applicable','missing','error')), reason_code text NOT NULL DEFAULT '',
 value_type text NOT NULL CHECK(value_type IN ('boolean','number','category','text','decimal')), value jsonb NOT NULL,
 unit text NOT NULL DEFAULT '', source text NOT NULL CHECK(source IN ('verifier','rule','judge','human')), producer_revision text NOT NULL,
 evidence jsonb NOT NULL CHECK(jsonb_typeof(evidence)='array' AND jsonb_array_length(evidence)>0), explanation text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(grade_run_id,metric_key,target_key),
 CHECK((status='valid' AND value<>'null'::jsonb AND reason_code='') OR (status<>'valid' AND value='null'::jsonb AND reason_code<>'')),
 CHECK(status<>'valid' OR CASE value_type WHEN 'boolean' THEN jsonb_typeof(value)='boolean' WHEN 'number' THEN jsonb_typeof(value)='number' WHEN 'category' THEN jsonb_typeof(value)='string' WHEN 'text' THEN jsonb_typeof(value)='string' WHEN 'decimal' THEN jsonb_typeof(value)='string' AND (value#>>'{}') ~ '^[0-9]+(\.[0-9]+)?$' END),
 CHECK(unit<>'USD' OR value_type='decimal'), CHECK(metric_key<>'task.pass' OR value_type='boolean' AND target_kind='attempt'),
 CHECK(target_kind='attempt' OR target_ref IS NOT NULL AND jsonb_typeof(target_ref)='object')
);
-- +goose StatementBegin
CREATE FUNCTION acp_score_binding() RETURNS trigger LANGUAGE plpgsql AS $$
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
  IF NOT (e ?& ARRAY['kind','id','sha256']) OR e->>'kind' NOT IN ('artifact','event','input_manifest','error') OR e->>'sha256' !~ '^[0-9a-f]{64}$' THEN RAISE EXCEPTION 'invalid evidence reference' USING ERRCODE='23514'; END IF;
  IF e->>'kind'='artifact' AND NOT EXISTS(SELECT 1 FROM artifacts a JOIN execution_sessions s ON (a.owner_kind,a.owner_id)=(s.owner_kind,s.owner_id) WHERE a.id::text=e->>'id' AND a.sha256=e->>'sha256' AND a.state='published' AND s.attempt_id=g.attempt_id) THEN RAISE EXCEPTION 'unpublished or foreign artifact' USING ERRCODE='23514'; END IF;
 END LOOP;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER score_binding BEFORE INSERT ON scores FOR EACH ROW EXECUTE FUNCTION acp_score_binding();

CREATE TABLE assessments (
 id uuid PRIMARY KEY, experiment_id uuid NOT NULL REFERENCES experiments(id),
 rules_version text NOT NULL, cutoff timestamptz NOT NULL,
 manifest jsonb NOT NULL CHECK(jsonb_typeof(manifest)='object'), manifest_sha256 text NOT NULL CHECK(manifest_sha256 ~ '^[0-9a-f]{64}$'),
 partial boolean NOT NULL, state text NOT NULL DEFAULT 'draft' CHECK(state IN ('draft','sealed')),
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(id,experiment_id)
);
CREATE TABLE assessment_items (
 assessment_id uuid NOT NULL, experiment_id uuid NOT NULL, task_id uuid NOT NULL,
 attempt_id uuid, grade_run_id uuid,
 missing_state text NOT NULL DEFAULT '', materialized jsonb NOT NULL CHECK(jsonb_typeof(materialized)='object'),
 PRIMARY KEY(assessment_id,task_id),
 FOREIGN KEY(assessment_id,experiment_id) REFERENCES assessments(id,experiment_id),
 FOREIGN KEY(experiment_id,task_id) REFERENCES experiment_samples(experiment_id,task_id),
 FOREIGN KEY(task_id,attempt_id) REFERENCES attempts(task_id,id),
 FOREIGN KEY(attempt_id,grade_run_id) REFERENCES grade_runs(attempt_id,id),
 CHECK(grade_run_id IS NULL OR attempt_id IS NOT NULL), CHECK(attempt_id IS NOT NULL OR missing_state<>'')
);
-- +goose StatementBegin
CREATE FUNCTION acp_assessment_freeze() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE a assessments;
BEGIN
 IF TG_TABLE_NAME='assessment_items' THEN
  SELECT * INTO STRICT a FROM assessments WHERE id=NEW.assessment_id FOR UPDATE;
  IF a.state<>'draft' THEN RAISE EXCEPTION 'sealed assessment membership frozen' USING ERRCODE='23514'; END IF;
 ELSIF TG_OP='INSERT' THEN
  IF NEW.state<>'draft' THEN RAISE EXCEPTION 'assessment must be assembled before sealing' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS(SELECT 1 FROM experiments WHERE id=NEW.experiment_id AND sealed) THEN RAISE EXCEPTION 'experiment membership not sealed' USING ERRCODE='23514'; END IF;
 ELSE
  IF OLD.state<>'draft' OR NEW.state<>'sealed' OR (to_jsonb(OLD)-'state') IS DISTINCT FROM (to_jsonb(NEW)-'state') THEN RAISE EXCEPTION 'assessment inputs frozen' USING ERRCODE='23514'; END IF;
  IF (SELECT count(*) FROM assessment_items WHERE assessment_id=NEW.id)<>(SELECT count(*) FROM experiment_samples WHERE experiment_id=NEW.experiment_id) THEN RAISE EXCEPTION 'assessment must materialize all planned members' USING ERRCODE='23514'; END IF;
  IF EXISTS(SELECT 1 FROM assessment_items i LEFT JOIN attempts t ON t.id=i.attempt_id LEFT JOIN grade_runs g ON g.id=i.grade_run_id LEFT JOIN execution_sessions s ON s.owner_kind='attempt' AND s.owner_id=t.id WHERE i.assessment_id=NEW.id AND (NOT NEW.partial AND (i.missing_state<>'' OR t.id IS NULL OR t.state NOT IN ('succeeded','failed','timed_out','cancelled') OR s.resources_stopped_at IS NULL OR g.id IS NULL OR g.state NOT IN ('succeeded','failed','cancelled')) OR NEW.partial AND (t.id IS NULL OR t.state NOT IN ('succeeded','failed','timed_out','cancelled') OR g.id IS NULL OR g.state NOT IN ('succeeded','failed','cancelled')) AND i.missing_state='')) THEN RAISE EXCEPTION 'assessment evidence not sealed/materialized' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER assessment_freeze BEFORE INSERT OR UPDATE ON assessments FOR EACH ROW EXECUTE FUNCTION acp_assessment_freeze();
CREATE TRIGGER assessment_item_binding BEFORE INSERT ON assessment_items FOR EACH ROW EXECUTE FUNCTION acp_assessment_freeze();
CREATE TABLE bad_cases (
 id uuid PRIMARY KEY, task_id uuid NOT NULL REFERENCES tasks(id), status text NOT NULL CHECK(status IN ('open','triaged','resolved','archived')),
 current_revision_id uuid, updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX bad_cases_status_updated ON bad_cases(status,updated_at,id);
CREATE TABLE bad_case_revisions (
 id uuid PRIMARY KEY, bad_case_id uuid NOT NULL REFERENCES bad_cases(id),
 assessment_id uuid REFERENCES assessments(id), attempt_id uuid NOT NULL REFERENCES attempts(id),
 trace_revision_id uuid, score_id uuid REFERENCES scores(id),
 evidence jsonb NOT NULL CHECK(jsonb_typeof(evidence)='array' AND jsonb_array_length(evidence)>0), annotation jsonb NOT NULL CHECK(jsonb_typeof(annotation)='object'),
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(bad_case_id,id),
 FOREIGN KEY(attempt_id,trace_revision_id) REFERENCES trace_revisions(attempt_id,id)
);
ALTER TABLE bad_cases ADD FOREIGN KEY(id,current_revision_id) REFERENCES bad_case_revisions(bad_case_id,id) DEFERRABLE INITIALLY DEFERRED;
CREATE TRIGGER bad_case_identity BEFORE UPDATE OF id,task_id ON bad_cases FOR EACH ROW EXECUTE FUNCTION acp_reject_update();
-- +goose StatementBegin
CREATE FUNCTION acp_bad_case_binding() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE sample uuid;
BEGIN
 SELECT task_id INTO STRICT sample FROM bad_cases WHERE id=NEW.bad_case_id;
 IF NOT EXISTS(SELECT 1 FROM attempts WHERE id=NEW.attempt_id AND task_id=sample) THEN RAISE EXCEPTION 'bad case source attempt mismatch' USING ERRCODE='23514'; END IF;
 IF NEW.score_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM scores s JOIN grade_runs g ON s.grade_run_id=g.id WHERE s.id=NEW.score_id AND g.attempt_id=NEW.attempt_id) THEN RAISE EXCEPTION 'bad case score mismatch' USING ERRCODE='23514'; END IF;
 IF NEW.assessment_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM assessments a JOIN assessment_items i ON i.assessment_id=a.id WHERE a.id=NEW.assessment_id AND a.state='sealed' AND i.task_id=sample AND i.attempt_id=NEW.attempt_id) THEN RAISE EXCEPTION 'bad case assessment mismatch' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
-- +goose StatementEnd
CREATE TRIGGER bad_case_binding BEFORE INSERT ON bad_case_revisions FOR EACH ROW EXECUTE FUNCTION acp_bad_case_binding();

-- Frozen inputs and published evidence are append-only, including DELETE.
-- +goose StatementBegin
DO $$ DECLARE tbl text; BEGIN
 FOREACH tbl IN ARRAY ARRAY['profile_preparations','experiment_samples','evaluator_revisions','trace_events','trace_revisions','trace_nodes','scores','assessment_items','bad_case_revisions'] LOOP
  EXECUTE format('CREATE TRIGGER immutable_evidence BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION acp_reject_update()',tbl);
 END LOOP;
 FOREACH tbl IN ARRAY ARRAY['experiments','grade_runs','execution_sessions','artifacts','assessments'] LOOP
  EXECUTE format('CREATE TRIGGER preserve_history BEFORE DELETE ON %I FOR EACH ROW EXECUTE FUNCTION acp_reject_update()',tbl);
 END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Intentionally no destructive downgrade. Restore an explicit schema/data and
-- artifact backup together if a rollback is necessary.
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'v2 downgrade requires restoring schema and artifact backups'; END $$;
-- +goose StatementEnd
