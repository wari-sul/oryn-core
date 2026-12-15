-- 0007_queue_claim_locking — queue follow-ups from the T3 audit (issue #6;
-- BUILD-PLAN §6 queue locking, human review in full per §10).
--
-- 1. Spurious empty claims: 0003's orphis_claim_jobs locked up to n rows in
--    EACH of its two SKIP LOCKED branches (queued + expired) but used only n
--    after merging, so up to n unused rows stayed locked until the claim
--    statement ended and a concurrent consumer could skip a due job and get
--    an empty claim. The replacement picks lock-free candidates (the top n
--    of each index range), then locks only the merged, limit-n rows it will
--    actually claim: ORDER BY ... LIMIT n FOR UPDATE SKIP LOCKED applies the
--    limit after skipping locked rows, so a row held by a concurrent claim
--    or a live handler neither locks an unused row nor consumes a batch
--    slot — the next candidate (including from the other branch) fills it.
--    Eligibility (due-queued / expired-running) is rechecked where the rows
--    are locked and again in the UPDATE, so a row claimed and committed
--    after the lock-free snapshot is never stolen.
-- 2. Done rows kept their lock fields: CompleteJob (queries/queue.sql) now
--    clears locked_by/locked_at like FailJob/ReleaseJobs do, and the
--    backfill below clears rows already done, so "currently held" queries
--    (locked_by IS NOT NULL / locked_at IS NOT NULL) mean what they say.
--
-- Replacing a SECURITY DEFINER function owned by orphis_system requires
-- owning it: the migrating owner SETs ROLE to orphis_system for the CREATE
-- OR REPLACE only (the DBA grants that membership in the production model —
-- see 0003; the test harness does the same). CREATE OR REPLACE preserves
-- the function's owner and ACL (EXECUTE: orphis_app only, never PUBLIC);
-- TestSecurityDefinerFunctions pins both. Like every migration here this
-- runs in one transaction, so the SET LOCAL ROLE never escapes it.

-- +goose Up

-- Backfill under lifted FORCE (0003's data-migration rule): the migrating
-- owner bound by FORCE RLS with no tenant set would see no rows.
ALTER TABLE jobs NO FORCE ROW LEVEL SECURITY;
UPDATE jobs SET locked_by = NULL, locked_at = NULL
WHERE status = 'done' AND (locked_by IS NOT NULL OR locked_at IS NOT NULL);
ALTER TABLE jobs FORCE ROW LEVEL SECURITY;

SET LOCAL ROLE orphis_system;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.orphis_claim_jobs(p_kind text, p_worker text, p_max_jobs integer, p_lease interval)
RETURNS TABLE (job_id bigint, job_tenant_id uuid, job_attempts integer, job_claim_token uuid)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    -- The per-call batch cap; internal/queue.MaxBatchSize must match (tested).
    n integer := least(greatest(p_max_jobs, 1), 1000);
BEGIN
    IF p_lease IS NULL OR p_lease <= interval '0' OR p_lease > interval '1 day' THEN
        RAISE EXCEPTION 'orphis_claim_jobs: lease must be positive and at most 1 day' USING ERRCODE = '22023';
    END IF;
    IF p_worker IS NULL OR p_worker = '' THEN
        RAISE EXCEPTION 'orphis_claim_jobs: worker is required' USING ERRCODE = '22023';
    END IF;
    RETURN QUERY
    -- Lock-free candidates: the top n of each ordered index range — queued on
    -- (kind, status, run_at), expired leases on the partial (kind,
    -- lease_until) index — so the cost grows with neither the backlog nor
    -- the in-flight jobs. No row is locked here. The locked step then merges
    -- the candidates in run_at order and locks at most n of them — the rows
    -- the UPDATE below claims, and no others. LIMIT sits above LockRows, so
    -- a candidate skipped as locked (a concurrent claim, or a live handler's
    -- transaction holding the row even though its lease lapsed) does not
    -- consume a batch slot: the next candidate fills it. Eligibility is
    -- rechecked in locked (on the newest row version, at lock time) and
    -- again in the UPDATE, so a row claimed after the candidates' snapshot
    -- cannot be stolen. (FOR UPDATE is not allowed under UNION, hence the
    -- separate candidate CTEs.)
    WITH due_queued AS (
        SELECT q.id, q.run_at
        FROM public.jobs q
        WHERE q.kind = p_kind AND q.status = 'queued' AND q.run_at <= now()
        ORDER BY q.run_at, q.id
        LIMIT n
    ), due_expired AS (
        SELECT r.id, r.run_at
        FROM public.jobs r
        WHERE r.kind = p_kind AND r.status = 'running' AND r.lease_until < now()
        ORDER BY r.lease_until, r.id
        LIMIT n
    ), candidates AS (
        SELECT * FROM due_queued UNION ALL SELECT * FROM due_expired
    ), locked AS (
        SELECT j.id, j.run_at
        FROM public.jobs j
        JOIN candidates c ON c.id = j.id
        WHERE (j.status = 'queued' AND j.run_at <= now())
           OR (j.status = 'running' AND j.lease_until < now())
        ORDER BY j.run_at, j.id
        LIMIT n
        FOR UPDATE OF j SKIP LOCKED
    ), claimed AS (
        UPDATE public.jobs j
        SET status = 'running', locked_by = p_worker, locked_at = now(),
            lease_until = now() + p_lease, attempts = j.attempts + 1,
            claim_token = gen_random_uuid()
        FROM locked
        WHERE j.id = locked.id
          AND ((j.status = 'queued' AND j.run_at <= now())
               OR (j.status = 'running' AND j.lease_until < now()))
        RETURNING j.id, j.tenant_id, j.attempts, j.claim_token, j.run_at
    )
    -- UPDATE ... RETURNING has no defined order: return the batch in run order.
    SELECT c.id, c.tenant_id, c.attempts, c.claim_token
    FROM claimed c
    ORDER BY c.run_at, c.id;
END
$$;
-- +goose StatementEnd
RESET ROLE;

-- +goose Down
-- Restores 0003's claim function (branch locking). The done-row lock fields
-- the Up backfill cleared are not restored — they carried no information
-- 0003's CompleteJob had already overwritten locked_at with now(), and the
-- values cannot be reconstructed.
SET LOCAL ROLE orphis_system;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.orphis_claim_jobs(p_kind text, p_worker text, p_max_jobs integer, p_lease interval)
RETURNS TABLE (job_id bigint, job_tenant_id uuid, job_attempts integer, job_claim_token uuid)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    -- The per-call batch cap; internal/queue.MaxBatchSize must match (tested).
    n integer := least(greatest(p_max_jobs, 1), 1000);
BEGIN
    IF p_lease IS NULL OR p_lease <= interval '0' OR p_lease > interval '1 day' THEN
        RAISE EXCEPTION 'orphis_claim_jobs: lease must be positive and at most 1 day' USING ERRCODE = '22023';
    END IF;
    IF p_worker IS NULL OR p_worker = '' THEN
        RAISE EXCEPTION 'orphis_claim_jobs: worker is required' USING ERRCODE = '22023';
    END IF;
    RETURN QUERY
    WITH due_queued AS (
        SELECT q.id, q.run_at
        FROM public.jobs q
        WHERE q.kind = p_kind AND q.status = 'queued' AND q.run_at <= now()
        ORDER BY q.run_at, q.id
        LIMIT n
        FOR UPDATE SKIP LOCKED
    ), due_expired AS (
        SELECT r.id, r.run_at
        FROM public.jobs r
        WHERE r.kind = p_kind AND r.status = 'running' AND r.lease_until < now()
        ORDER BY r.lease_until, r.id
        LIMIT n
        FOR UPDATE SKIP LOCKED
    ), picked AS (
        SELECT d.id
        FROM (SELECT * FROM due_queued UNION ALL SELECT * FROM due_expired) d
        ORDER BY d.run_at, d.id
        LIMIT n
    )
    , claimed AS (
        UPDATE public.jobs j
        SET status = 'running', locked_by = p_worker, locked_at = now(),
            lease_until = now() + p_lease, attempts = j.attempts + 1,
            claim_token = gen_random_uuid()
        FROM picked
        WHERE j.id = picked.id
        RETURNING j.id, j.tenant_id, j.attempts, j.claim_token, j.run_at
    )
    SELECT c.id, c.tenant_id, c.attempts, c.claim_token
    FROM claimed c
    ORDER BY c.run_at, c.id;
END
$$;
-- +goose StatementEnd
RESET ROLE;
