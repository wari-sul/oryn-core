-- tenants is keyed by id, so the id is the tenant predicate.
-- name: GetTenant :one
SELECT * FROM tenants WHERE id = $1;

-- name: ListProducts :many
SELECT * FROM products WHERE tenant_id = $1 ORDER BY title;

-- name: GetVariantBySKU :one
SELECT * FROM variants WHERE tenant_id = $1 AND sku = $2;

-- name: GetStockLevel :one
SELECT * FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2;
