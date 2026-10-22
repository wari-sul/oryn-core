-- Tool queries (T8; BUILD-PLAN §7.2). Every query names tenant_id explicitly
-- (A3-5) and runs under store.WithTenant — RLS fails closed when the scope is
-- missing. The tools never expose a cross-tenant path.

-- catalog_lookup: exact SKU match joins the product (one variant, its product).
-- name: GetVariantWithProductBySKU :one
SELECT v.id AS variant_id, v.sku, v.attrs, v.price, v.sale_price,
       p.id AS product_id, p.title AS product_title, p.specs AS product_specs
FROM variants v
JOIN products p ON p.tenant_id = v.tenant_id AND p.id = v.product_id
WHERE v.tenant_id = $1 AND v.sku = $2;

-- catalog_lookup{text}: title search, up to 5 products (§7.2: limit 5).
-- name: FindProductsByTitle :many
SELECT p.id, p.title, p.specs
FROM products p
WHERE p.tenant_id = $1 AND p.title ILIKE '%' || CAST(sqlc.arg('search_text') AS text) || '%'
ORDER BY p.title
LIMIT 5;

-- name: ListVariantsByProduct :many
SELECT v.id AS variant_id, v.sku, v.attrs, v.price, v.sale_price
FROM variants v
WHERE v.tenant_id = $1 AND v.product_id = $2
ORDER BY v.sku;

-- stock_check / order_commit: the live count; a missing row means stock 0.
-- name: GetStockQty :one
SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2;

-- order_commit / checkout_collect: the conversation's customer and state blob
-- (the A3-6 price snapshot lives in conversations.state; order_commit never
-- reads a price from the request).
-- name: GetConversationContext :one
SELECT customer_id, COALESCE(state, '{}'::jsonb) AS state
FROM conversations
WHERE tenant_id = $1 AND id = $2;

-- State merges (A3-6 snapshots, the checkout quote) — add/rename top-level
-- keys only: every other key (the config pin especially) survives untouched.
-- name: MergeConversationState :execrows
UPDATE conversations
SET state = COALESCE(state, '{}'::jsonb) || CAST(sqlc.arg('state_merge') AS jsonb)
WHERE tenant_id = $1 AND id = $2;

-- ClearStateKey removes one top-level state key (a failed checkout_collect
-- must never leave a stale quote as a guardrail source).
-- name: ClearConversationStateKey :execrows
UPDATE conversations
SET state = COALESCE(state, '{}'::jsonb) - CAST(sqlc.arg('state_key') AS text)
WHERE tenant_id = $1 AND id = $2;

-- readState: the conversation's state blob, for callers that only need state.
-- name: GetConversationState :one
SELECT COALESCE(state, '{}'::jsonb) AS state
FROM conversations
WHERE tenant_id = $1 AND id = $2;

-- order_commit step 1: THE invariant — the atomic conditional decrement.
-- 0 rows means the stock is gone (sold out); the order write never happens.
-- name: DecrementStock :execrows
UPDATE stock_levels
SET qty = qty - $3
WHERE tenant_id = $1 AND variant_id = $2 AND qty >= $3;

-- order_commit: the sale SKU for the receipt (also proves the variant exists
-- in this tenant — the foreign key alone does not answer "does the variant
-- belong to this tenant" for the caller).
-- name: GetVariantSKU :one
SELECT sku FROM variants WHERE tenant_id = $1 AND id = $2;

-- order_commit: one order row; ON CONFLICT DO NOTHING over
-- UNIQUE (tenant_id, order_no) drives the retry loop (a fresh random suffix).
-- A replay of the SAME idempotency key is checked before this runs.
-- name: InsertMarketOrder :one
INSERT INTO orders (id, tenant_id, order_no, customer_id, conversation_id,
    fulfillment_state, payment_state, payment_method, totals, address, phone,
    idempotency_key)
VALUES ($1, $2, $3, $4, $5, 'processing', 'awaiting_payment', $6, $7, $8, $9, $10)
ON CONFLICT (tenant_id, order_no) DO NOTHING
RETURNING id;

-- order_commit replay path: load the existing order (the receipt is rebuilt
-- from the stored row — never from the replay's request).
-- name: GetOrderByIdempotencyKey :one
SELECT o.id, o.order_no, o.fulfillment_state, o.payment_method, o.totals,
       o.address, o.phone, oi.variant_id, oi.qty, oi.unit_price, v.sku
FROM orders o
JOIN order_items oi ON oi.tenant_id = o.tenant_id AND oi.order_id = o.id
JOIN variants v ON v.tenant_id = o.tenant_id AND v.id = oi.variant_id
WHERE o.tenant_id = $1 AND o.idempotency_key = $2;

-- name: InsertOrderItem :exec
INSERT INTO order_items (tenant_id, order_id, variant_id, qty, unit_price)
VALUES ($1, $2, $3, $4, $5);
