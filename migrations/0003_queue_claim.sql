-- 0003_queue_claim — cross-tenant job claiming for the queue (T3; BUILD-PLAN §6 A3-4).
--
-- jobs is RLS-scoped like every tenant table, but a consumer must claim work across
-- tenants. The only cross-tenant path is orphis_claim_jobs: a SECURITY DEFINER
-- function owned by orphis_system (NOLOGIN NOSUPERUSER BYPASSRLS — BYPASSRLS is what
-- lets it see past forced RLS), with a pinned search_path, EXECUTE revoked from
-- PUBLIC and granted to orphis_app only. It returns ids, tenant ids, attempt
-- counts and claim tokens only — never payload, which is read afterwards under
-- WithTenant(tenant_id).

-- +goose Up

-- Same provisioning rules as orphis_app (0001): look up first (a non-superuser
-- owner cannot create a BYPASSRLS role; a DBA pre-creates it in production),
-- tolerate a concurrent creator, and fix attributes only when one is wrong.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orphis_system') THEN
        BEGIN
            CREATE ROLE orphis_system NOLOGIN NOSUPERUSER BYPASSRLS;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN
            NULL;
        END;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orphis_system'
               AND (rolcanlogin OR rolsuper OR NOT rolbypassrls)) THEN
        ALTER ROLE orphis_system NOLOGIN NOSUPERUSER BYPASSRLS;
    END IF;
END
$$;
-- +goose StatementEnd

-- The definer owner needs CREATE on the schema to own a function in it, and only
-- the table privileges its functions use.
GRANT USAGE, CREATE ON SCHEMA public TO orphis_system;
GRANT SELECT, UPDATE ON public.jobs TO orphis_system;

-- Functions this owner creates from here on are not executable by PUBLIC unless
-- granted. Must be global (no IN SCHEMA): per-schema default privileges can only
-- add to the global defaults, never revoke the built-in PUBLIC EXECUTE.
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- Dead-letter = 'dead'. Values are owned by internal/queue.
ALTER TABLE jobs ADD CONSTRAINT jobs_status_check
    CHECK (status IN ('queued', 'running', 'done', 'dead'));

-- A claim's lease is stored on the job (set at claim, extended by heartbeat), so
-- expiry is judged by the lease the holder took — never by a reclaimer's own,
-- possibly shorter, lease.
ALTER TABLE jobs ADD COLUMN lease_until timestamptz;
-- Backfill: a job already running (claimed under 0002 semantics) gets a lease of
-- five minutes past its lock, so a consumer still working on it during a rolling
-- deploy is not raced; after that, the next claim reclaims it. A data migration run by a
-- non-superuser owner is bound by FORCE RLS (and has no tenant set), so it would
-- silently update nothing: lift FORCE for this transaction only — the migration
-- is atomic, so FORCE is never off outside it.
ALTER TABLE jobs NO FORCE ROW LEVEL SECURITY;
UPDATE jobs SET lease_until = coalesce(locked_at, now()) + interval '5 minutes' WHERE status = 'running';
ALTER TABLE jobs FORCE ROW LEVEL SECURITY;
ALTER TABLE jobs ADD CONSTRAINT jobs_running_has_lease
    CHECK (status <> 'running' OR lease_until IS NOT NULL);

-- Fencing token, new on every claim: every later statement on a claimed job
-- must present it, so a superseded claim (even under the same worker name, even
-- after an attempt was refunded) can never act on the job again.
ALTER TABLE jobs ADD COLUMN claim_token uuid;

-- Dedupe per tenant: a globally unique key let one tenant's key silently drop
-- another tenant's job (and revealed that the key exists).
ALTER TABLE jobs DROP CONSTRAINT jobs_dedupe_key_key;
ALTER TABLE jobs ADD CONSTRAINT jobs_tenant_dedupe_key UNIQUE (tenant_id, dedupe_key);

-- The claim filters on kind first and orders by (run_at, id); id is in the index
-- so jobs sharing a run_at (one enqueue transaction, a scheduled minute) need no
-- sort. Replaces 0002's (status, run_at) index, which nothing queries without kind.
CREATE INDEX jobs_kind_status_run_at_idx ON jobs (kind, status, run_at, id);
DROP INDEX jobs_status_run_at_idx;
-- Expired-lease lookups touch only expired rows, not every in-flight job.
CREATE INDEX jobs_running_lease_idx ON jobs (kind, lease_until, id) WHERE status = 'running';

-- Claims up to p_max_jobs jobs of p_kind for p_worker, leased for p_lease: queued
-- jobs that are due, plus running jobs whose stored lease has expired — a
-- consumer that died mid-job. SKIP LOCKED lets concurrent consumers claim
-- disjoint sets. Every claim counts as an attempt, so a job that keeps crashing
-- its consumer still reaches the dead-letter limit.
-- +goose StatementBegin
CREATE FUNCTION public.orphis_claim_jobs(p_kind text, p_worker text, p_max_jobs integer, p_lease interval)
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
    -- Two locking branches, each an ordered index range — queued on (kind,
    -- status, run_at), expired leases on the partial (kind, lease_until) index —
    -- so the cost grows with neither the backlog nor the in-flight jobs. (FOR UPDATE is not
    -- allowed under UNION, hence separate CTEs.) A job whose handler is running
    -- is row-locked by the handler's transaction, so SKIP LOCKED never hands it
    -- to a second consumer even if its lease lapsed. A branch may lock up to n rows
    -- the final LIMIT does not use; those locks end with this transaction.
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
    -- UPDATE ... RETURNING has no defined order: return the batch in run order.
    SELECT c.id, c.tenant_id, c.attempts, c.claim_token
    FROM claimed c
    ORDER BY c.run_at, c.id;
END
$$;
-- +goose StatementEnd

-- Grants before the ownership change, so the migrating owner still holds grant
-- rights on the function; the ACL moves with it.
REVOKE ALL ON FUNCTION public.orphis_claim_jobs(text, text, integer, interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.orphis_claim_jobs(text, text, integer, interval) TO orphis_app;
ALTER FUNCTION public.orphis_claim_jobs(text, text, integer, interval) OWNER TO orphis_system;

-- +goose Down
-- Refuse with a clear error if the global dedupe constraint cannot come back (the
-- migration transaction would roll back anyway). FORCE is lifted so a
-- non-superuser owner's check sees every tenant's rows.
ALTER TABLE jobs NO FORCE ROW LEVEL SECURITY;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM jobs WHERE dedupe_key IS NOT NULL
               GROUP BY dedupe_key HAVING count(DISTINCT tenant_id) > 1) THEN
        RAISE EXCEPTION '0003 down: tenants share dedupe keys; global unique(dedupe_key) cannot be restored';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE jobs FORCE ROW LEVEL SECURITY;
DROP FUNCTION public.orphis_claim_jobs(text, text, integer, interval);
CREATE INDEX jobs_status_run_at_idx ON jobs (status, run_at);
DROP INDEX jobs_running_lease_idx;
DROP INDEX jobs_kind_status_run_at_idx;
ALTER TABLE jobs DROP CONSTRAINT jobs_tenant_dedupe_key;
ALTER TABLE jobs ADD CONSTRAINT jobs_dedupe_key_key UNIQUE (dedupe_key);
ALTER TABLE jobs DROP COLUMN claim_token;
ALTER TABLE jobs DROP CONSTRAINT jobs_running_has_lease;
ALTER TABLE jobs DROP COLUMN lease_until;
ALTER TABLE jobs DROP CONSTRAINT jobs_status_check;
-- Restores the built-in default (removes the pg_default_acl entry).
ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO PUBLIC;
REVOKE SELECT, UPDATE ON public.jobs FROM orphis_system;
REVOKE USAGE, CREATE ON SCHEMA public FROM orphis_system;
-- orphis_system is cluster-global and may serve other databases; it is not dropped.
