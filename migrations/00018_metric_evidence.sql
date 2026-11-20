-- +goose Up
CREATE TABLE grade_score_pages (
 grade_id uuid NOT NULL REFERENCES grade_runs(id),
 page_index integer NOT NULL CHECK(page_index >= 0),
 page_sha256 char(64) NOT NULL,
 score_count integer NOT NULL CHECK(score_count > 0),
 PRIMARY KEY(grade_id,page_index)
);
CREATE TABLE grade_score_staging (
 grade_id uuid NOT NULL,
 page_index integer NOT NULL,
 score jsonb NOT NULL,
 PRIMARY KEY(grade_id,score_id),
 score_id uuid GENERATED ALWAYS AS ((score->>'score_id')::uuid) STORED,
 metric_key text GENERATED ALWAYS AS (score->>'metric_key') STORED,
 target_key text GENERATED ALWAYS AS (score->>'target_key') STORED,
 UNIQUE(grade_id,metric_key,target_key),
 FOREIGN KEY(grade_id,page_index) REFERENCES grade_score_pages(grade_id,page_index)
);
CREATE UNIQUE INDEX grade_score_logical_tool ON grade_score_staging(grade_id,metric_key,((score->'target_ref')->>'trajectory_id'),((score->'target_ref')->>'call_id')) WHERE score->>'target_kind'='tool_call';
-- +goose Down
DROP TABLE grade_score_staging;
DROP TABLE grade_score_pages;
