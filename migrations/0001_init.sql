-- 0001_init — core schema, app role, grants, RLS (BUILD-PLAN §6).
--
-- Access model:
--   * orphis_app (NOLOGIN, NOBYPASSRLS) is the role every app/test query runs as;
--     store.NewPool issues SET ROLE orphis_app on connect.
--   * Every tenant-scoped table has RLS ENABLED + FORCED, with one policy comparing
--     tenant_id to the transaction-local app.tenant_id (set by store.WithTenant).
--     The nullif form makes "no tenant set" yield 0 rows instead of a cast error.
--   * Parents expose unique(tenant_id, id); children reference them with composite
--     FKs so a row can never point at another tenant's row, whatever role writes it.

-- +goose Up

-- Roles are cluster-global: create once, reuse across databases. Concurrent first
-- migrations into different databases race on the create (advisory locks are
-- per-database and cannot serialize it): 42710 if the role is already committed,
-- 23505 if a competing migration commits while this one waits on pg_authid.
--
-- The existence check comes first because CREATE ROLE checks the CREATEROLE
-- privilege before existence: in the production model a DBA pre-creates the role
-- and the (non-superuser) owner has no CREATEROLE.
--
-- An existing role must still carry the fence attributes. ALTER only when one is
-- wrong: an unconditional ALTER re-races ("tuple concurrently updated") and is
-- refused for a non-superuser owner. If a wrong attribute cannot be fixed by the
-- migrating role, the migration fails — never runs with a weakened app role.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orphis_app') THEN
        BEGIN
            CREATE ROLE orphis_app NOLOGIN NOSUPERUSER NOBYPASSRLS;
        EXCEPTION WHEN duplicate_object OR unique_violation THEN
            NULL;
        END;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'orphis_app'
               AND (rolcanlogin OR rolsuper OR rolbypassrls)) THEN
        ALTER ROLE orphis_app NOLOGIN NOSUPERUSER NOBYPASSRLS;
    END IF;
END
$$;
-- +goose StatementEnd

CREATE TABLE tenants (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name        text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE channel_accounts (
    id           uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES tenants (id),
    channel      text NOT NULL,
    external_id  text NOT NULL,
    secret_ref   text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (channel, external_id),
    UNIQUE (tenant_id, id)
);

CREATE TABLE tenant_settings (
    tenant_id   uuid PRIMARY KEY REFERENCES tenants (id),
    config      jsonb NOT NULL DEFAULT '{}',
    version     int NOT NULL DEFAULT 1,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE customers (
    id                  uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id           uuid NOT NULL REFERENCES tenants (id),
    channel_account_id  uuid NOT NULL,
    external_id         text NOT NULL,
    display_name        text,
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, channel_account_id, external_id),
    UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id, channel_account_id) REFERENCES channel_accounts (tenant_id, id)
);

-- state_name values are the FROZEN names of BUILD-PLAN §7.3 (10 main path + 5 branch).
CREATE TABLE conversations (
    id           uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES tenants (id),
    customer_id  uuid NOT NULL,
    state_name   text NOT NULL DEFAULT 'new' CHECK (state_name IN (
        'new', 'greeting', 'product_lookup', 'variant_select', 'availability',
        'checkout_collect', 'payment_route', 'awaiting_verification',
        'order_committed', 'confirmed',
        'sold_out', 'waitlist_offer', 'closed_soldout', 'escalated', 'closed_timeout'
    )),
    state        jsonb NOT NULL DEFAULT '{}',
    version      int NOT NULL DEFAULT 0,
    last_msg_at  timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id, customer_id) REFERENCES customers (tenant_id, id)
);

-- channel_msg_id is NULL for outbound messages not yet sent; NULLs never collide.
CREATE TABLE messages (
    id                  uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id           uuid NOT NULL REFERENCES tenants (id),
    conversation_id     uuid NOT NULL,
    channel_account_id  uuid NOT NULL,
    direction           text NOT NULL CHECK (direction IN ('in', 'out')),
    channel_msg_id      text,
    content_type        text NOT NULL DEFAULT 'text',
    text                text,
    media_ref           text,
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (channel_account_id, channel_msg_id),
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id),
    FOREIGN KEY (tenant_id, channel_account_id) REFERENCES channel_accounts (tenant_id, id)
);

CREATE TABLE products (
    id           uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES tenants (id),
    title        text NOT NULL,
    description  text,
    specs        jsonb NOT NULL DEFAULT '{}',
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, id)
);

CREATE TABLE variants (
    id           uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES tenants (id),
    product_id   uuid NOT NULL,
    sku          text NOT NULL,
    attrs        jsonb NOT NULL DEFAULT '{}',
    price        numeric(12, 2) NOT NULL CHECK (price >= 0),
    sale_price   numeric(12, 2) CHECK (sale_price >= 0),
    sale_window  tstzrange,
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, sku),
    UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id, product_id) REFERENCES products (tenant_id, id)
);

-- THE invariant: stock can never go negative (atomic conditional decrement, T8).
CREATE TABLE stock_levels (
    variant_id  uuid PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES tenants (id),
    qty         int NOT NULL CHECK (qty >= 0),
    FOREIGN KEY (tenant_id, variant_id) REFERENCES variants (tenant_id, id)
);

-- Append-only ledger: the app role gets SELECT + INSERT only (see grants below).
CREATE TABLE stock_movements (
    id          uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES tenants (id),
    variant_id  uuid NOT NULL,
    delta       int NOT NULL,
    reason      text NOT NULL,
    ref_id      uuid,
    created_at  timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, variant_id) REFERENCES variants (tenant_id, id)
);

CREATE TABLE orders (
    id                 uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id          uuid NOT NULL REFERENCES tenants (id),
    order_no           text NOT NULL,
    customer_id        uuid NOT NULL,
    conversation_id    uuid,
    -- Two tracks, CONCEPT §4.3; either can end in cancelled / returned / failed.
    fulfillment_state  text NOT NULL CHECK (fulfillment_state IN (
        'processing', 'approved', 'packaging', 'shipped', 'delivered',
        'cancelled', 'returned', 'failed'
    )),
    payment_state      text NOT NULL CHECK (payment_state IN (
        'awaiting_payment', 'awaiting_verification', 'payment_confirmed',
        'cancelled', 'returned', 'failed'
    )),
    payment_method     text NOT NULL,
    totals             jsonb NOT NULL DEFAULT '{}',
    address            jsonb NOT NULL DEFAULT '{}',
    phone              text NOT NULL,
    idempotency_key    text NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, idempotency_key),
    UNIQUE (tenant_id, order_no),
    UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id, customer_id) REFERENCES customers (tenant_id, id),
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id)
);

CREATE TABLE order_items (
    tenant_id   uuid NOT NULL REFERENCES tenants (id),
    order_id    uuid NOT NULL,
    variant_id  uuid NOT NULL,
    qty         int NOT NULL CHECK (qty > 0),
    unit_price  numeric(12, 2) NOT NULL CHECK (unit_price >= 0),
    PRIMARY KEY (order_id, variant_id),
    FOREIGN KEY (tenant_id, order_id) REFERENCES orders (tenant_id, id),
    FOREIGN KEY (tenant_id, variant_id) REFERENCES variants (tenant_id, id)
);

CREATE TABLE payment_verifications (
    id          uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES tenants (id),
    order_id    uuid NOT NULL,
    txn_id      text,
    amount      numeric(12, 2) NOT NULL CHECK (amount >= 0),
    proof_ref   text,
    status      text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'confirmed', 'rejected')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, order_id) REFERENCES orders (tenant_id, id)
);

-- P0-2 safeguard stub: good news armed while the channel window is closed.
CREATE TABLE pending_news (
    id                  uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id           uuid NOT NULL REFERENCES tenants (id),
    customer_id         uuid NOT NULL,
    channel_account_id  uuid NOT NULL,
    kind                text NOT NULL,
    payload             jsonb NOT NULL DEFAULT '{}',
    status              text NOT NULL DEFAULT 'armed' CHECK (status IN ('armed', 'delivered')),
    created_at          timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, customer_id) REFERENCES customers (tenant_id, id),
    FOREIGN KEY (tenant_id, channel_account_id) REFERENCES channel_accounts (tenant_id, id)
);

-- RLS: tenants is keyed by id; every other table by tenant_id.
ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenants FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenants
    USING (id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (id = nullif(current_setting('app.tenant_id', true), '')::uuid);

-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'channel_accounts', 'tenant_settings', 'customers', 'conversations', 'messages',
        'products', 'variants', 'stock_levels', 'stock_movements', 'orders',
        'order_items', 'payment_verifications', 'pending_news'
    ] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I '
            'USING (tenant_id = nullif(current_setting(''app.tenant_id'', true), '''')::uuid) '
            'WITH CHECK (tenant_id = nullif(current_setting(''app.tenant_id'', true), '''')::uuid)',
            t);
    END LOOP;
END
$$;
-- +goose StatementEnd

-- Grants. Tenants are bootstrapped by admin ops (owner connection), so the app
-- role only reads them; stock_movements is append-only.
GRANT USAGE ON SCHEMA public TO orphis_app;
GRANT SELECT ON tenants TO orphis_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON
    channel_accounts, tenant_settings, customers, conversations, messages,
    products, variants, stock_levels, orders, order_items,
    payment_verifications, pending_news
    TO orphis_app;
GRANT SELECT, INSERT ON stock_movements TO orphis_app;

-- Future tables and sequences created by this owner get app grants by default.
-- Migrations still grant explicitly (see 0002), and every new table needs its own
-- RLS policy — the catalog test in internal/store fails until it has one.
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO orphis_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO orphis_app;

-- goose_db_version is infrastructure, not tenant data: no RLS, owner-only. It gets
-- no default grants today only because goose creates it before this migration
-- runs; revoke explicitly so the carve-out never depends on that ordering.
REVOKE ALL ON goose_db_version FROM orphis_app;
REVOKE ALL ON SEQUENCE goose_db_version_id_seq FROM orphis_app;

-- +goose Down
ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE USAGE, SELECT ON SEQUENCES FROM orphis_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM orphis_app;
DROP TABLE pending_news, payment_verifications, order_items, orders, stock_movements,
    stock_levels, variants, products, messages, conversations, customers,
    tenant_settings, channel_accounts, tenants;
REVOKE USAGE ON SCHEMA public FROM orphis_app;
-- orphis_app is cluster-global and may serve other databases; it is not dropped.
