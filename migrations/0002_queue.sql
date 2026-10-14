-- 0002_queue — Postgres-backed job queue table (BUILD-PLAN §6; module lands in T3).
--
-- jobs is tenant-scoped like every other table: tenant_id NOT NULL + forced RLS.
-- Cross-tenant claiming (T3) goes only through a narrow SECURITY DEFINER function.

-- +goose Up
CREATE TABLE jobs (
    id          bigserial PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES tenants (id),
    kind        text NOT NULL,
    payload     jsonb NOT NULL DEFAULT '{}',
    dedupe_key  text UNIQUE,
    run_at      timestamptz NOT NULL DEFAULT now(),
    status      text NOT NULL DEFAULT 'queued',
    attempts    int NOT NULL DEFAULT 0,
    locked_by   text,
    locked_at   timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX jobs_status_run_at_idx ON jobs (status, run_at);

ALTER TABLE jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE jobs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON jobs
    USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

-- Explicit, not inherited from 0001's default privileges (those only cover objects
-- created by the role that ran 0001).
GRANT SELECT, INSERT, UPDATE, DELETE ON jobs TO orphis_app;
GRANT USAGE, SELECT ON SEQUENCE jobs_id_seq TO orphis_app;

-- +goose Down
DROP TABLE jobs;
