-- EnqueueJob takes the tenant from the transaction scope (RLS WITH CHECK enforces
-- it) and returns no row when this tenant already has the dedupe_key.
-- name: EnqueueJob :one
INSERT INTO jobs (tenant_id, kind, payload, dedupe_key, run_at)
VALUES (nullif(current_setting('app.tenant_id', true), '')::uuid,
        sqlc.arg(kind), sqlc.arg(payload), sqlc.narg(dedupe_key),
        coalesce(sqlc.narg(run_at)::timestamptz, now()))
ON CONFLICT (tenant_id, dedupe_key) DO NOTHING
RETURNING id;

-- Every statement on a claimed job is fenced by (locked_by, attempts): attempts
-- goes up on every claim, so it is a per-claim token — a reclaim, even by the
-- same worker name, invalidates the earlier claim.

-- name: LoadClaimedJob :one
SELECT payload FROM jobs
WHERE tenant_id = $1 AND id = $2 AND locked_by = $3 AND attempts = $4 AND status = 'running';

-- HeartbeatJobs extends the lease of this worker's running jobs of one tenant.
-- name: HeartbeatJobs :execrows
UPDATE jobs SET locked_at = now(), lease_until = now() + sqlc.arg(lease)::interval
WHERE tenant_id = sqlc.arg(tenant_id) AND locked_by = sqlc.arg(worker) AND status = 'running'
  AND (id, attempts) IN (SELECT unnest(sqlc.arg(ids)::bigint[]), unnest(sqlc.arg(attempts)::integer[]));

-- ReleaseJobs hands back claimed-but-unstarted jobs (consumer shutting down)
-- without counting the claim as an attempt.
-- name: ReleaseJobs :execrows
UPDATE jobs SET status = 'queued', attempts = attempts - 1, locked_by = NULL, locked_at = NULL, lease_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND locked_by = sqlc.arg(worker) AND status = 'running'
  AND (id, attempts) IN (SELECT unnest(sqlc.arg(ids)::bigint[]), unnest(sqlc.arg(attempts)::integer[]));

-- name: CompleteJob :execrows
UPDATE jobs SET status = 'done', locked_at = now(), lease_until = NULL
WHERE tenant_id = $1 AND id = $2 AND locked_by = $3 AND attempts = $4 AND status = 'running';

-- FailJob requeues with backoff, or dead-letters once attempts reach max_attempts.
-- name: FailJob :one
UPDATE jobs
SET status = CASE WHEN attempts >= sqlc.arg(max_attempts)::integer THEN 'dead' ELSE 'queued' END,
    run_at = CASE WHEN attempts >= sqlc.arg(max_attempts)::integer THEN run_at ELSE now() + sqlc.arg(backoff)::interval END,
    locked_by = NULL,
    locked_at = NULL,
    lease_until = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND locked_by = sqlc.arg(worker)
  AND attempts = sqlc.arg(claimed_attempts) AND status = 'running'
RETURNING status;
