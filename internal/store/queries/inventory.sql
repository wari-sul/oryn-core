-- Inventory admin + CSV import (T16; BUILD-PLAN §8 card T16). Every query names
-- its tenant explicitly (A3-5) and runs under store.WithTenant — RLS fails
-- closed when the scope is missing. The console's 404-on-foreign mapping rides
-- on the empty read (a tenant path that finds nothing is indistinguishable
-- from a nonexistent tenant).

-- Products: single-row read (the 404 probe), insert, and full-column update
-- (the handler resolves "blank leaves unchanged" to current values first).
-- name: GetProduct :one
SELECT * FROM products WHERE tenant_id = $1 AND id = $2;

-- name: InsertProduct :one
INSERT INTO products (tenant_id, title, description, specs)
VALUES ($1, $2, $3, $4)
RETURNING id;

-- name: UpdateProduct :execrows
UPDATE products SET title = $3, description = $4, specs = $5
WHERE tenant_id = $1 AND id = $2;

-- Import validation: an exact-title lookup — 0 rows means "create the
-- product", 1 means "use it", more than 1 is a row error (§8 T16: a title
-- matching several products is rejected).
-- name: FindProductsByExactTitle :many
SELECT id, title FROM products WHERE tenant_id = $1 AND title = $2;

-- Variants: single-row read (404 probe / the reconcile read), insert, and
-- full-column update (sku is immutable — it is not a parameter here, so an
-- update can never move a variant to another sku).
-- name: GetVariant :one
SELECT * FROM variants WHERE tenant_id = $1 AND id = $2;

-- name: InsertVariant :one
INSERT INTO variants (tenant_id, product_id, sku, attrs, price, sale_price, sale_window)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id;

-- name: UpdateVariant :execrows
UPDATE variants SET attrs = $3, price = $4, sale_price = $5, sale_window = $6
WHERE tenant_id = $1 AND id = $2;

-- A new variant gets its stock_levels row at qty 0 in the same transaction
-- (no movement is written for a 0 opening — the ledger only records moves).
-- name: InsertStockLevel :exec
INSERT INTO stock_levels (variant_id, tenant_id, qty) VALUES ($1, $2, $3);

-- Manual adjustments (CONCEPT §4.2: stock is never SET, only moved): the
-- atomic conditional add — 0 rows means the move would take stock below 0
-- (refused, writes nothing) or the variant is gone.
-- name: AdjustStockLevel :execrows
UPDATE stock_levels SET qty = qty + $3
WHERE tenant_id = $1 AND variant_id = $2 AND qty + $3 >= 0;

-- Manual-adjustment idempotency (stock_idempotency): INSERT ... DO NOTHING
-- reports 1 row only on first sight of the key; the params hash is compared
-- on a conflict (same key + same params replays, same key + different params
-- is a 409).
-- name: InsertIdempotencyKey :execrows
INSERT INTO stock_idempotency (tenant_id, key, params_sha256)
VALUES ($1, $2, $3)
ON CONFLICT (tenant_id, key) DO NOTHING;

-- name: GetIdempotencyParams :one
SELECT params_sha256 FROM stock_idempotency WHERE tenant_id = $1 AND key = $2;

-- Product list with embedded variants: two queries composed in Go
-- (ListProducts in catalog.sql, plus this one) — no N+1, one stock join.
-- name: ListVariantsWithStock :many
SELECT v.id, v.tenant_id, v.product_id, v.sku, v.attrs, v.price, v.sale_price,
       v.sale_window, COALESCE(s.qty, 0)::int AS qty
FROM variants v
LEFT JOIN stock_levels s ON s.tenant_id = v.tenant_id AND s.variant_id = v.id
WHERE v.tenant_id = $1
ORDER BY v.sku;

-- CSV import tracking: the import identity row (content hash), its rows, and
-- the status transitions resume and the status endpoint read.
-- name: InsertImport :one
INSERT INTO csv_imports (tenant_id, file_sha256, filename, confirmed_new_receipt)
VALUES ($1, $2, $3, $4)
RETURNING id;

-- Duplicate / resume lookup behind the 409: every row ever stored for this
-- content hash (newest first — the handler decides applied vs pending vs a
-- confirmed new receipt).
-- name: FindImportsByHash :many
SELECT * FROM csv_imports
WHERE tenant_id = $1 AND file_sha256 = $2
ORDER BY created_at DESC;

-- name: GetImport :one
SELECT * FROM csv_imports WHERE tenant_id = $1 AND id = $2;

-- name: InsertImportRow :exec
INSERT INTO csv_import_rows (import_id, row_no, tenant_id, sku, action)
VALUES ($1, $2, $3, $4, $5);

-- name: ListImportRows :many
SELECT * FROM csv_import_rows
WHERE tenant_id = $1 AND import_id = $2
ORDER BY row_no;

-- name: UpdateImportStatus :execrows
UPDATE csv_imports SET status = $3, applied_at = $4
WHERE tenant_id = $1 AND id = $2;

-- name: UpdateImportRowStatus :execrows
UPDATE csv_import_rows SET status = $4, error = $5
WHERE tenant_id = $1 AND import_id = $2 AND row_no = $3;

-- Resume bookkeeping: re-validation can flip a row's action (a sku created
-- elsewhere between attempts turns create_variant into update_variant) — the
-- stored action follows the latest validation. Status transitions stay in
-- UpdateImportRowStatus.
-- name: SetImportRowAction :execrows
UPDATE csv_import_rows SET action = $4
WHERE tenant_id = $1 AND import_id = $2 AND row_no = $3;
