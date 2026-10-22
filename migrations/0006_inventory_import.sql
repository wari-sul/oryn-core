-- 0006_inventory_import — manual stock moves and the CSV import tracker (T16;
-- BUILD-PLAN §8 card T16, CONCEPT §4.2).
--
-- stock_idempotency is the exactly-once ledger for manual stock adjustments
-- (POST /variants/{id}/stock): the client-generated idempotency key, unique
-- per tenant. A retried request with the same key AND the same request hash
-- replays the stored outcome without moving stock again; the same key with
-- DIFFERENT parameters is a 409 (the caller's bug, never silently applied).
-- params_sha256 pins the parameters the key was first seen with, so the
-- distinction is checkable. Keys are never updated or deleted — not even when
-- the adjustment is refused (a refused change "happened": a retry with the
-- same key must also refuse, never apply). Append-only is enforced, not
-- promised: SELECT + INSERT with an explicit REVOKE of UPDATE/DELETE (0001's
-- default privileges grant the full set to every new table).
--
-- csv_imports tracks one CSV upload by its content hash (identity = file
-- content). The same file uploaded twice is the same identity — unless the
-- merchant confirms it as a new receipt (?confirm_new_receipt=true), which
-- gives the upload its own row. That is why the uniqueness is a PARTIAL
-- unique index: UNIQUE (tenant_id, file_sha256) WHERE NOT
-- confirmed_new_receipt. Rows confirmed as new receipts bypass it (each gets
-- its own identity and applies its receive deltas afresh); a plain index on
-- (tenant_id, file_sha256) covers the duplicate lookup behind the 409.
--
-- csv_import_rows tracks one row of an import (row_no counts DATA rows only —
-- the header line is not counted — matching the row numbers the 422 reports).
-- action is one of create_variant | update_variant | add_stock; status is
-- pending | applied | skipped (skipped = a row with no stock step, e.g. an
-- update-only row finished by the catalog phase, or a zero delta). error
-- carries the row's failure for the GET /inventory/imports/{id} report.
-- csv_import_rows carries its own tenant_id (denormalized, checked against the
-- parent in code) so it gets the same nullif RLS policy as every tenant
-- table; the composite FK (tenant_id, import_id) → csv_imports (tenant_id,
-- id) makes a cross-tenant link impossible even for the owner.
--
-- csv_imports / csv_import_rows are NOT append-only (unlike
-- tenant_config_versions): the API must move an import pending → applied /
-- failed and flip row statuses as steps complete (resume after an
-- interruption reads those statuses). The writes the code performs are
-- still status-only — enforced in code review, not by REVOKE — because the
-- API needs UPDATE to mark them, while DELETE is revoked (destroying import
-- history would break exactly-once resume and duplicate detection).
--
-- +goose Up

CREATE TABLE stock_idempotency (
    tenant_id     uuid NOT NULL REFERENCES tenants (id),
    key           text NOT NULL,
    params_sha256 text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, key)
);

CREATE TABLE csv_imports (
    id                    uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id             uuid NOT NULL REFERENCES tenants (id),
    file_sha256           text NOT NULL,
    filename              text NOT NULL DEFAULT '',
    status                text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'applied', 'failed')),
    confirmed_new_receipt boolean NOT NULL DEFAULT false,
    applied_at            timestamptz,
    created_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, id)
);

-- The same file twice is the same identity — unless confirmed as a new
-- receipt (see the header comment): the partial index lets confirmed rows
-- repeat a hash, everything else stays unique per tenant.
CREATE UNIQUE INDEX csv_imports_tenant_hash_uniq
    ON csv_imports (tenant_id, file_sha256)
    WHERE NOT confirmed_new_receipt;
CREATE INDEX csv_imports_tenant_hash_idx
    ON csv_imports (tenant_id, file_sha256);

CREATE TABLE csv_import_rows (
    import_id uuid NOT NULL,
    row_no    int NOT NULL CHECK (row_no >= 1),
    tenant_id uuid NOT NULL REFERENCES tenants (id),
    sku       text NOT NULL,
    action    text NOT NULL
        CHECK (action IN ('create_variant', 'update_variant', 'add_stock')),
    status    text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'applied', 'skipped')),
    error     text,
    PRIMARY KEY (import_id, row_no),
    FOREIGN KEY (tenant_id, import_id) REFERENCES csv_imports (tenant_id, id)
        ON DELETE CASCADE
);

CREATE INDEX csv_import_rows_import_idx
    ON csv_import_rows (import_id);

-- RLS: the same recipe as every tenant table (0001) — nullif form, FORCED.
ALTER TABLE stock_idempotency ENABLE ROW LEVEL SECURITY;
ALTER TABLE stock_idempotency FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON stock_idempotency
    USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE csv_imports ENABLE ROW LEVEL SECURITY;
ALTER TABLE csv_imports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON csv_imports
    USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE csv_import_rows ENABLE ROW LEVEL SECURITY;
ALTER TABLE csv_import_rows FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON csv_import_rows
    USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

-- App grants (see the header comment for the why):
--   stock_idempotency: append-only (SELECT + INSERT; keys are never
--     rewritten, a refused change keeps its key).
--   csv_imports / csv_import_rows: status transitions need UPDATE, so no
--     REVOKE there (unlike tenant_config_versions); DELETE is revoked —
--     import history is what makes resume and duplicate detection work.
GRANT SELECT, INSERT ON stock_idempotency TO orphis_app;
REVOKE UPDATE, DELETE ON stock_idempotency FROM orphis_app;
GRANT SELECT, INSERT, UPDATE ON csv_imports, csv_import_rows TO orphis_app;
REVOKE DELETE ON csv_imports, csv_import_rows FROM orphis_app;

-- +goose Down
DROP TABLE csv_import_rows, csv_imports, stock_idempotency;
