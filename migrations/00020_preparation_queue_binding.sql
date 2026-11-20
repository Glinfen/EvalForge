-- +goose Up
ALTER TABLE harbor_preparations ADD COLUMN river_job_id bigint UNIQUE;

-- River runs its migrations before the application. Keep the queue association
-- for preparations submitted under schema 19 while their jobs still exist.
UPDATE harbor_preparations p
SET river_job_id = jobs.id
FROM (
    SELECT args->>'id' AS preparation_id, max(id) AS id
    FROM river_job
    WHERE kind = 'harbor_preparation_v1'
    GROUP BY args->>'id'
) jobs
WHERE p.id::text = jobs.preparation_id;

CREATE INDEX harbor_preparation_recovery ON harbor_preparations(deployment, id)
    WHERE state IN ('queued', 'running', 'starting');

-- +goose Down
DROP INDEX harbor_preparation_recovery;
ALTER TABLE harbor_preparations DROP COLUMN river_job_id;
