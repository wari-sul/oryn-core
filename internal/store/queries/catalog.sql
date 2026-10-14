-- name: GetTenant :one
SELECT * FROM tenants WHERE id = $1;

-- name: ListProducts :many
SELECT * FROM products ORDER BY title;

-- name: GetVariantBySKU :one
SELECT * FROM variants WHERE sku = $1;

-- name: GetStockLevel :one
SELECT * FROM stock_levels WHERE variant_id = $1;
