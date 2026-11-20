-- +goose Up
CREATE TABLE harbor_catalog_entries(
 deployment text NOT NULL, source text NOT NULL, kind text NOT NULL, name text NOT NULL, version text NOT NULL,
 entry jsonb NOT NULL, refreshed_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(deployment,source,kind,name,version)
);
CREATE TABLE harbor_resolutions(
 deployment text NOT NULL, source text NOT NULL, name text NOT NULL, version text NOT NULL,
 metadata jsonb NOT NULL, resolved_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(deployment,source,name,version)
);
CREATE TABLE harbor_plans(
 deployment text NOT NULL, sha256 char(64) NOT NULL, plan jsonb NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(deployment,sha256)
);
CREATE TABLE harbor_metadata_versions(
 deployment text NOT NULL, source text NOT NULL, name text NOT NULL, version text NOT NULL, revision text NOT NULL, metadata jsonb NOT NULL,
 PRIMARY KEY(deployment,source,name,version,revision)
);
CREATE TABLE harbor_preparations(
 id uuid PRIMARY KEY, deployment text NOT NULL, plan_sha256 char(64) NOT NULL,
 state text NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','running','starting','ready','failed','cancelled')),
 reason text NOT NULL DEFAULT '', dataset_id uuid REFERENCES dataset_versions(id), draft jsonb, experiment_id uuid REFERENCES experiments(id),
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(deployment,plan_sha256) REFERENCES harbor_plans(deployment,sha256)
);
CREATE TABLE harbor_preparation_items(
 deployment text NOT NULL, plan_sha256 char(64) NOT NULL, case_id text NOT NULL, result jsonb NOT NULL,
 PRIMARY KEY(deployment,plan_sha256,case_id), FOREIGN KEY(deployment,plan_sha256) REFERENCES harbor_plans(deployment,sha256)
);
CREATE TABLE harbor_member_bindings(
 deployment text NOT NULL, dataset_id uuid NOT NULL REFERENCES dataset_versions(id), case_id text NOT NULL, profile_id uuid NOT NULL REFERENCES agent_profiles(id),
 plan_sha256 char(64) NOT NULL, images text[] NOT NULL DEFAULT '{}', verified_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(deployment,dataset_id,case_id,profile_id), FOREIGN KEY(deployment,plan_sha256) REFERENCES harbor_plans(deployment,sha256)
);
CREATE TABLE harbor_dataset_sources(
 dataset_id uuid PRIMARY KEY REFERENCES dataset_versions(id), source text NOT NULL, name text NOT NULL,
 upstream_version text NOT NULL, revision text NOT NULL, metrics jsonb NOT NULL, harbor_version text NOT NULL
);
CREATE TABLE harbor_resource_readiness(
 deployment text NOT NULL, dataset_id uuid NOT NULL REFERENCES dataset_versions(id), profile_id uuid NOT NULL REFERENCES agent_profiles(id),
 case_id text NOT NULL, ready boolean NOT NULL, checked_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(deployment,dataset_id,profile_id,case_id)
);
-- +goose Down
DROP TABLE harbor_resource_readiness,harbor_dataset_sources,harbor_member_bindings,harbor_preparation_items,harbor_preparations,harbor_metadata_versions,harbor_plans,harbor_resolutions,harbor_catalog_entries;
