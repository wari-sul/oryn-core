-- Payment verification + pending news (T10; BUILD-PLAN §8 card T10). Every
-- query names tenant_id explicitly (A3-5) and runs under store.WithTenant —
-- RLS fails closed when the scope is missing.

-- The verification opens against the already-committed order (A3-1 Option A)
-- when the conversation enters awaiting_verification: amount is the quoted
-- prepay amount; txn_id arrives later from the customer's message.
-- name: InsertPaymentVerification :one
INSERT INTO payment_verifications (id, tenant_id, order_id, txn_id, amount, proof_ref)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id;

-- name: GetVerificationByID :one
SELECT * FROM payment_verifications WHERE tenant_id = $1 AND id = $2;

-- The conversation's open verification (the txn branch reads it): the newest
-- pending row against the conversation's order.
-- name: GetPendingVerificationForConversation :one
SELECT pv.id, pv.order_id, pv.txn_id, pv.amount, pv.status
FROM payment_verifications pv
JOIN orders o ON o.tenant_id = pv.tenant_id AND o.id = pv.order_id
WHERE pv.tenant_id = $1 AND o.conversation_id = $2 AND pv.status = 'pending'
ORDER BY pv.created_at DESC, pv.id DESC
LIMIT 1;

-- Recording the customer's txn id: only a pending verification without one
-- takes it. A duplicate txn id in the tenant violates the partial unique
-- index (0008) and the caller answers with the duplicate reply.
-- name: SetVerificationTxn :execrows
UPDATE payment_verifications
SET txn_id = $3
WHERE tenant_id = $1 AND id = $2 AND status = 'pending' AND txn_id IS NULL;

-- First tap wins (§7.1 staff.action dedupe): only the pending → decided flip
-- counts; a replay matches nothing and the caller treats it as a no-op.
-- name: ConfirmVerification :execrows
UPDATE payment_verifications
SET status = 'confirmed'
WHERE tenant_id = $1 AND id = $2 AND status = 'pending';

-- name: RejectVerification :execrows
UPDATE payment_verifications
SET status = 'rejected'
WHERE tenant_id = $1 AND id = $2 AND status = 'pending';

-- name: GetOrderForVerification :one
SELECT id, order_no, customer_id, conversation_id, fulfillment_state, payment_state
FROM orders
WHERE tenant_id = $1 AND id = $2;

-- Fenced by the expected payment_state: a decided order never moves twice.
-- name: SetOrderStates :execrows
UPDATE orders
SET payment_state = $3, fulfillment_state = $4
WHERE tenant_id = $1 AND id = $2 AND payment_state = $5;

-- Ordered by variant_id so a multi-item stock release locks stock_levels
-- rows in one deterministic order (deadlock avoidance; single-variant in
-- the sprint, but the release loop must not depend on that).
-- name: ListOrderItemsByOrder :many
SELECT variant_id, qty FROM order_items WHERE tenant_id = $1 AND order_id = $2 ORDER BY variant_id;

-- Stock release on reject/expiry: put the committed qty back (the movement
-- row beside it keeps the ledger honest — released stock is sellable again,
-- which is what "release to the waitlist" (§8.2) means for the next buyer).
-- name: ReleaseStock :execrows
UPDATE stock_levels
SET qty = qty + $3
WHERE tenant_id = $1 AND variant_id = $2;

-- The customer's channel identity for an outbound send the conversation's
-- own event does not carry (staff.action has no channel account, §7.1).
-- name: GetCustomerIdentity :one
SELECT channel_account_id, external_id FROM customers WHERE tenant_id = $1 AND id = $2;

-- name: InsertPendingNews :one
INSERT INTO pending_news (id, tenant_id, customer_id, channel_account_id, kind, payload)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id;

-- Armed news for one customer on one channel account, oldest first: the
-- next inbound message delivers it (§4.8 pending-news).
-- name: ListArmedPendingNews :many
SELECT id, payload FROM pending_news
WHERE tenant_id = $1 AND customer_id = $2 AND channel_account_id = $3 AND status = 'armed'
ORDER BY created_at, id;

-- name: MarkPendingNewsDelivered :execrows
UPDATE pending_news
SET status = 'delivered'
WHERE tenant_id = $1 AND id = $2 AND status = 'armed';

-- The messaging-window anchor (§12: last customer message + 24 h): the
-- newest inbound row of the conversation. NULL when the customer never
-- wrote — window.Open treats that as closed.
-- name: GetLastInboundAt :one
SELECT max(created_at) FROM messages
WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'in';
