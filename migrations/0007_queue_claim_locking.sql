-- 0007_queue_claim_locking — queue follow-ups from the T3 audit (issue #6;
-- BUILD-PLAN §6 queue locking, human review in full per §10).
--
-- 1. Spurious empty claims: 0003's orphis_claim_jobs locked up to n rows in
--    EACH of its two SKIP LOCKED branches (queued + expired) but used only n
--    after merging, so up to n unused rows stayed locked until the claim
--    statement ended and a concurrent consumer could skip a due job and get
--    an empty claim. The replacement picks lock-free candidates (the top n
--    of each index range in a pass), then locks only the merged, limit-n rows
--    it will actually claim (ORDER BY ... LIMIT n FOR UPDATE SKIP LOCKED),
--    so an unused branch row is never locked and a candidate from the other
--    branch fills a slot a locked row cannot take. A bounded keyset-cursor
--    loop (review round 1) closes the same-branch hole a single lock-free
--    pass would open: if a pass claims fewer than needed because its
--    candidates were locked/ineligible, and a branch saturated its LIMIT,
--    that branch's cursor advances past its last candidate key
--    ((run_at, id) for queued, (lease_until, id) for expired) and the next
--    pass rescans from there — so a handler-locked expired head job or a
--    concurrent claim's queued head cannot starve the unlocked jobs behind
--    it, as 0003's in-branch SKIP LOCKED allowed. Each continuing pass
--    advances a cursor strictly through a finite index range, so the loop
--    terminates. Eligibility is rechecked where rows are locked and again
--    in the UPDATE, so a row claimed and committed after a pass's lock-free
--    snapshot is never stolen.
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
    v_need integer := n;
    v_claimed_ids bigint[] := ARRAY[]::bigint[];
    -- Keyset cursors into each branch's index range (NULL = from the start).
    v_q_run_at timestamptz;
    v_q_id bigint;
    v_e_lease timestamptz;
    v_e_id bigint;
    -- One pass's branch sizes, last candidate keys and claimed ids.
    v_pass_need integer;
    v_q_count integer;
    v_q_last_run_at timestamptz;
    v_q_last_id bigint;
    v_e_count integer;
    v_e_last_lease timestamptz;
    v_e_last_id bigint;
    v_pass_ids bigint[];
    v_got integer;
BEGIN
    IF p_lease IS NULL OR p_lease <= interval '0' OR p_lease > interval '1 day' THEN
        RAISE EXCEPTION 'orphis_claim_jobs: lease must be positive and at most 1 day' USING ERRCODE = '22023';
    END IF;
    IF p_worker IS NULL OR p_worker = '' THEN
        RAISE EXCEPTION 'orphis_claim_jobs: worker is required' USING ERRCODE = '22023';
    END IF;
    -- Each pass: lock-free candidates are the top v_need of each ordered
    -- index range past the branch cursors — queued on (kind, status,
    -- run_at), expired leases on the partial (kind, lease_until) index — so
    -- an uncontended pass costs the same bounded index ranges as one
    -- statement. No row is locked by the candidate scans. The locked step
    -- merges the candidates in run_at order and locks at most v_need of
    -- them — the rows this pass's UPDATE claims, and no others (LIMIT sits
    -- above LockRows, so a locked candidate does not consume a slot the
    -- other branch can fill; the cursor loop below covers the same-branch
    -- case). Eligibility is rechecked in locked (on the newest row version,
    -- at lock time) and again in the UPDATE, so a row claimed after the
    -- candidates' snapshot cannot be stolen. (FOR UPDATE is not allowed
    -- under UNION, hence the separate candidate CTEs.)
    WHILE v_need > 0 LOOP
        v_pass_need := v_need;
        WITH due_queued AS (
            SELECT q.id, q.run_at
            FROM public.jobs q
            WHERE q.kind = p_kind AND q.status = 'queued' AND q.run_at <= now()
              AND (v_q_run_at IS NULL OR (q.run_at, q.id) > (v_q_run_at, v_q_id))
            ORDER BY q.run_at, q.id
            LIMIT v_pass_need
        ), due_expired AS (
            SELECT r.id, r.run_at, r.lease_until
            FROM public.jobs r
            WHERE r.kind = p_kind AND r.status = 'running' AND r.lease_until < now()
              AND (v_e_lease IS NULL OR (r.lease_until, r.id) > (v_e_lease, v_e_id))
            ORDER BY r.lease_until, r.id
            LIMIT v_pass_need
        ), candidates AS (
            SELECT id, run_at FROM due_queued UNION ALL SELECT id, run_at FROM due_expired
        ), locked AS (
            SELECT j.id, j.run_at
            FROM public.jobs j
            JOIN candidates c ON c.id = j.id
            WHERE (j.status = 'queued' AND j.run_at <= now())
               OR (j.status = 'running' AND j.lease_until < now())
            ORDER BY j.run_at, j.id
            LIMIT v_pass_need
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
            RETURNING j.id, j.run_at
        ), q_last AS (
            SELECT q.run_at, q.id FROM due_queued q ORDER BY q.run_at DESC, q.id DESC LIMIT 1
        ), e_last AS (
            SELECT r.lease_until, r.id FROM due_expired r ORDER BY r.lease_until DESC, r.id DESC LIMIT 1
        )
        SELECT
            (SELECT count(*)::integer FROM due_queued),
            (SELECT run_at FROM q_last), (SELECT id FROM q_last),
            (SELECT count(*)::integer FROM due_expired),
            (SELECT lease_until FROM e_last), (SELECT id FROM e_last),
            (SELECT array_agg(c.id ORDER BY c.run_at, c.id) FROM claimed c)
        INTO v_q_count, v_q_last_run_at, v_q_last_id,
             v_e_count, v_e_last_lease, v_e_last_id, v_pass_ids;
        v_got := coalesce(array_length(v_pass_ids, 1), 0);
        IF v_got > 0 THEN
            v_claimed_ids := v_claimed_ids || v_pass_ids;
        END IF;
        v_need := v_need - v_got;
        EXIT WHEN v_need = 0;
        -- Short this pass. If neither branch saturated its LIMIT, every
        -- candidate past the cursors was examined — nothing unseen remains.
        EXIT WHEN v_q_count < v_pass_need AND v_e_count < v_pass_need;
        -- Advance each saturated branch's cursor strictly past its last
        -- candidate: the next pass rescans only never-examined candidates
        -- (claimed rows are running with a fresh lease, so an unsaturated
        -- branch rescanning from its cursor cannot re-claim this pass's).
        IF v_q_count = v_pass_need THEN
            v_q_run_at := v_q_last_run_at;
            v_q_id := v_q_last_id;
        END IF;
        IF v_e_count = v_pass_need THEN
            v_e_lease := v_e_last_lease;
            v_e_id := v_e_last_id;
        END IF;
    END LOOP;
    -- Claimed rows are already locked and updated by their passes; return
    -- the whole batch in exact (run_at, id) order across passes.
    IF coalesce(array_length(v_claimed_ids, 1), 0) > 0 THEN
        RETURN QUERY
        SELECT j.id, j.tenant_id, j.attempts, j.claim_token
        FROM public.jobs j
        WHERE j.id = ANY(v_claimed_ids)
        ORDER BY j.run_at, j.id;
    END IF;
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
