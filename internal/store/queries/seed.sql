-- name: SeedTenant :exec
INSERT INTO tenants (id, name) VALUES ($1, $2)
ON CONFLICT (id) DO NOTHING;

-- name: SeedTenantSettings :exec
INSERT INTO tenant_settings (tenant_id, config) VALUES ($1, $2)
ON CONFLICT (tenant_id) DO NOTHING;

-- name: SeedChannelAccount :exec
INSERT INTO channel_accounts (id, tenant_id, channel, external_id, secret_ref)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO NOTHING;

-- name: SeedProduct :exec
INSERT INTO products (id, tenant_id, title, description, specs)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO NOTHING;

-- name: SeedVariant :exec
INSERT INTO variants (id, tenant_id, product_id, sku, attrs, price, sale_price)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (id) DO NOTHING;

-- SeedStockLevel reports 1 row only on first insert, so the opening ledger
-- movement is written exactly once.
-- name: SeedStockLevel :execrows
INSERT INTO stock_levels (variant_id, tenant_id, qty) VALUES ($1, $2, $3)
ON CONFLICT (variant_id) DO NOTHING;

-- name: InsertStockMovement :exec
INSERT INTO stock_movements (tenant_id, variant_id, delta, reason, ref_id)
VALUES ($1, $2, $3, $4, $5);
