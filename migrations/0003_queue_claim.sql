-- 0003_queue_claim — cross-tenant job claiming for the queue (T3; BUILD-PLAN §6 A3-4).
--
-- jobs is RLS-scoped like every tenant table, but a consumer must claim work across
-- tenants. The only cross-tenant path is orphis_claim_jobs: a SECURITY DEFINER
-- function owned by orphis_system (NOLOGIN NOSUPERUSER BYPASSRLS — BYPASSRLS is what
-- lets it see past forced RLS), with a pinned search_path, EXECUTE revoked from
-- PUBLIC and granted to orphis_app only. It returns ids, tenant ids and attempt
-- counts only; payloads are read afterwards under WithTenant(tenant_id).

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

-- Functions created from here on are not executable by PUBLIC unless granted.
ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- Dead-letter = 'dead'. Values are owned by internal/queue.
ALTER TABLE jobs ADD CONSTRAINT jobs_status_check
    CHECK (status IN ('queued', 'running', 'done', 'dead'));

-- Claims up to p_max_jobs jobs of p_kind for p_worker: queued jobs that are due,
-- plus running jobs whose lease (locked_at + p_lease) has expired — a consumer
-- that died mid-job. SKIP LOCKED lets concurrent consumers claim disjoint sets.
-- Every claim counts as an attempt, so a job that keeps crashing its consumer
-- still reaches the dead-letter limit.
-- +goose StatementBegin
CREATE FUNCTION public.orphis_claim_jobs(p_kind text, p_worker text, p_max_jobs integer, p_lease interval)
RETURNS TABLE (job_id bigint, job_tenant_id uuid, job_attempts integer)
LANGUAGE sql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    WITH picked AS (
        SELECT j.id
        FROM public.jobs j
        WHERE j.kind = p_kind
          AND ((j.status = 'queued' AND j.run_at <= now())
               OR (j.status = 'running' AND j.locked_at < now() - p_lease))
        ORDER BY j.run_at, j.id
        LIMIT least(greatest(p_max_jobs, 1), 1000)
        FOR UPDATE OF j SKIP LOCKED
    )
    UPDATE public.jobs j
    SET status = 'running', locked_by = p_worker, locked_at = now(), attempts = j.attempts + 1
    FROM picked
    WHERE j.id = picked.id
    RETURNING j.id, j.tenant_id, j.attempts;
$$;
-- +goose StatementEnd

-- Grants before the ownership change, so the migrating owner still holds grant
-- rights on the function; the ACL moves with it.
REVOKE ALL ON FUNCTION public.orphis_claim_jobs(text, text, integer, interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.orphis_claim_jobs(text, text, integer, interval) TO orphis_app;
ALTER FUNCTION public.orphis_claim_jobs(text, text, integer, interval) OWNER TO orphis_system;

-- +goose Down
DROP FUNCTION public.orphis_claim_jobs(text, text, integer, interval);
ALTER TABLE jobs DROP CONSTRAINT jobs_status_check;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO PUBLIC;
REVOKE SELECT, UPDATE ON public.jobs FROM orphis_system;
REVOKE USAGE, CREATE ON SCHEMA public FROM orphis_system;
-- orphis_system is cluster-global and may serve other databases; it is not dropped.
