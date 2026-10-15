-- EnqueueJob names its tenant explicitly; RLS WITH CHECK additionally requires it
-- to be the transaction's tenant scope. No row when this tenant already has the
-- dedupe_key.
-- name: EnqueueJob :one
INSERT INTO jobs (tenant_id, kind, payload, dedupe_key, run_at)
VALUES (sqlc.arg(tenant_id), sqlc.arg(kind), sqlc.arg(payload), sqlc.narg(dedupe_key),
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

-- HeartbeatJobs renews the lease of this consumer's claimed, not-yet-started
-- jobs of one tenant. It never shortens a lease (a job that just started holds a
-- longer run lease) and never waits on a row a handler has locked.
-- name: HeartbeatJobs :execrows
UPDATE jobs SET locked_at = now(), lease_until = greatest(lease_until, now() + sqlc.arg(lease)::interval)
WHERE id IN (
    SELECT h.id FROM jobs h
    WHERE h.tenant_id = sqlc.arg(tenant_id) AND h.status = 'running'
      AND h.claim_token = ANY(sqlc.arg(tokens)::uuid[])
    FOR NO KEY UPDATE SKIP LOCKED
);

-- ReleaseJobs hands back claimed jobs that did not run to completion for a reason
-- that is not the job's fault (shutdown, no pool connection), refunding the
-- claim's attempt; delay postpones the next run (0 for none).
-- name: ReleaseJobs :execrows
UPDATE jobs SET status = 'queued', attempts = attempts - 1, locked_by = NULL, locked_at = NULL,
    lease_until = NULL, claim_token = NULL, run_at = now() + sqlc.arg(delay)::interval
WHERE tenant_id = sqlc.arg(tenant_id) AND status = 'running'
  AND claim_token = ANY(sqlc.arg(tokens)::uuid[]);

-- DeadLetterJob marks a claimed job dead outright (abandoned handler).
-- name: DeadLetterJob :execrows
UPDATE jobs SET status = 'dead', locked_by = NULL, locked_at = NULL, lease_until = NULL, claim_token = NULL
WHERE tenant_id = $1 AND id = $2 AND claim_token = $3 AND status = 'running';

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
