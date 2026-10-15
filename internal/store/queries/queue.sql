-- EnqueueJob takes the tenant from the transaction scope (RLS WITH CHECK enforces
-- it) and returns no row when dedupe_key already exists.
-- name: EnqueueJob :one
INSERT INTO jobs (tenant_id, kind, payload, dedupe_key, run_at)
VALUES (nullif(current_setting('app.tenant_id', true), '')::uuid,
        sqlc.arg(kind), sqlc.arg(payload), sqlc.narg(dedupe_key),
        coalesce(sqlc.narg(run_at)::timestamptz, now()))
ON CONFLICT (dedupe_key) DO NOTHING
RETURNING id;

-- name: LoadClaimedJob :one
SELECT kind, payload FROM jobs
WHERE tenant_id = $1 AND id = $2 AND locked_by = $3 AND status = 'running';

-- name: HeartbeatJob :execrows
UPDATE jobs SET locked_at = now()
WHERE tenant_id = $1 AND id = $2 AND locked_by = $3 AND status = 'running';

-- name: CompleteJob :execrows
UPDATE jobs SET status = 'done', locked_at = now()
WHERE tenant_id = $1 AND id = $2 AND locked_by = $3 AND status = 'running';

-- FailJob requeues with backoff, or dead-letters once attempts reach max_attempts.
-- name: FailJob :one
UPDATE jobs
SET status = CASE WHEN attempts >= sqlc.arg(max_attempts)::integer THEN 'dead' ELSE 'queued' END,
    run_at = CASE WHEN attempts >= sqlc.arg(max_attempts)::integer THEN run_at ELSE now() + sqlc.arg(backoff)::interval END,
    locked_by = NULL,
    locked_at = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND locked_by = sqlc.arg(worker) AND status = 'running'
RETURNING status;
