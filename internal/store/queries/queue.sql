-- EnqueueJob takes the tenant from the transaction scope (RLS WITH CHECK enforces
-- it) and returns no row when this tenant already has the dedupe_key.
-- name: EnqueueJob :one
INSERT INTO jobs (tenant_id, kind, payload, dedupe_key, run_at)
VALUES (nullif(current_setting('app.tenant_id', true), '')::uuid,
        sqlc.arg(kind), sqlc.arg(payload), sqlc.narg(dedupe_key),
        coalesce(sqlc.narg(run_at)::timestamptz, now()))
ON CONFLICT (tenant_id, dedupe_key) DO NOTHING
RETURNING id;

-- Every statement on a claimed job is fenced by its claim_token, which the
-- claim function sets fresh on every claim: a superseded claim — even under the
-- same worker name, even after an attempt was refunded — matches nothing.

-- StartClaimedJob marks the job live for the whole handler run (committed before
-- the handler starts): its lease covers the handler timeout, so claims never see
-- a running handler's job as expired and lease_until stays truthful.
-- name: StartClaimedJob :execrows
UPDATE jobs SET lease_until = now() + sqlc.arg(hold)::interval
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id)
  AND claim_token = sqlc.arg(claim_token) AND status = 'running';

-- LoadClaimedJob row-locks the job for the handler's transaction. While the lock
-- is held no claim can take the job, whatever its lease says. It waits rather
-- than SKIP LOCKED: the row may be briefly locked by this consumer's own
-- heartbeat, and skipping would strand the job until its lease expires. If a new
-- claim holds it instead, the wait ends when that handler does and the token
-- recheck then matches nothing.
-- name: LoadClaimedJob :one
SELECT payload FROM jobs
WHERE tenant_id = $1 AND id = $2 AND claim_token = $3 AND status = 'running'
FOR NO KEY UPDATE;

-- HeartbeatJobs renews the lease of claimed, not-yet-started jobs of one tenant
-- and returns the ids it still holds (a missing id was lost to a reclaim).
-- name: HeartbeatJobs :many
UPDATE jobs SET locked_at = now(), lease_until = now() + sqlc.arg(lease)::interval
WHERE tenant_id = sqlc.arg(tenant_id) AND status = 'running'
  AND claim_token = ANY(sqlc.arg(tokens)::uuid[])
RETURNING id;

-- ReleaseJobs hands back claimed jobs that did not run to completion because the
-- consumer is shutting down, refunding the claim's attempt.
-- name: ReleaseJobs :execrows
UPDATE jobs SET status = 'queued', attempts = attempts - 1, locked_by = NULL, locked_at = NULL,
    lease_until = NULL, claim_token = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND status = 'running'
  AND claim_token = ANY(sqlc.arg(tokens)::uuid[]);

-- name: CompleteJob :execrows
UPDATE jobs SET status = 'done', locked_at = now(), lease_until = NULL, claim_token = NULL
WHERE tenant_id = $1 AND id = $2 AND claim_token = $3 AND status = 'running';

-- FailJob requeues with backoff, or dead-letters once attempts reach max_attempts.
-- name: FailJob :one
UPDATE jobs
SET status = CASE WHEN attempts >= sqlc.arg(max_attempts)::integer THEN 'dead' ELSE 'queued' END,
    run_at = CASE WHEN attempts >= sqlc.arg(max_attempts)::integer THEN run_at ELSE now() + sqlc.arg(backoff)::interval END,
    locked_by = NULL,
    locked_at = NULL,
    lease_until = NULL,
    claim_token = NULL
WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id) AND claim_token = sqlc.arg(claim_token) AND status = 'running'
RETURNING status;
