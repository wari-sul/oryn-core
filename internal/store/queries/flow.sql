-- Flow queries (T9; BUILD-PLAN §8 T9). Every query names tenant_id explicitly
-- (A3-5) and runs under store.WithTenant — RLS fails closed when the scope is
-- missing.

-- The customer's latest conversation, whatever its state: the orchestrator's
-- Flow B rule (a message after a terminal state opens a new conversation,
-- except an escalated conversation inside its handover.quiet_minutes —
-- T9 holds the inbound there with no reply).
-- name: GetLatestConversationForCustomer :one
SELECT id, state_name, COALESCE(state, '{}'::jsonb) AS state
FROM conversations
WHERE tenant_id = $1 AND customer_id = $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- Flow B status inquiry: the customer's most recent order (tenant-scoped).
-- name: GetLatestOrderByCustomer :one
SELECT id, order_no, fulfillment_state, payment_state, payment_method, totals
FROM orders
WHERE tenant_id = $1 AND customer_id = $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- payment_route prepay branch (§7.3): the order rides in
-- awaiting_payment; a prepay route moves it to awaiting_verification (the
-- verification step itself is T10, Sprint 2). Fenced by the idempotency key.
-- name: UpdateOrderPaymentState :execrows
UPDATE orders
SET payment_state = $3
WHERE tenant_id = $1 AND idempotency_key = $2;

-- messages persistence (§8 T9: core persists every inbound and outbound
-- message). Inbound dedupe on (channel_account_id, channel_msg_id): a replayed
-- webhook keeps ONE row. The CTE returns the inserted id, or the existing
-- row's id after a no-op conflict (the replay keeps the original row).
-- name: InsertMessage :one
WITH ins AS (
    INSERT INTO messages (tenant_id, conversation_id, channel_account_id,
        direction, channel_msg_id, content_type, text, media_ref, created_at)
    VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
    ON CONFLICT DO NOTHING
    RETURNING id
)
SELECT id FROM ins
UNION ALL
SELECT id FROM messages
WHERE tenant_id = $1 AND channel_account_id = $3 AND channel_msg_id IS NOT DISTINCT FROM $5
LIMIT 1;

-- The inbound rows the turn answers: everything that arrived after
-- answered_through (the max arrival time earlier turns answered through; a
-- missing marker means none answered yet — the earliest rows are all
-- unanswered). Ordering is by stored arrival time (created_at is written as
-- the event's received_at for inbound rows, never now()).
-- name: ListUnansweredInbound :many
SELECT id
FROM messages
WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'in'
  AND created_at > COALESCE(sqlc.narg('answered_through')::timestamptz, '-infinity'::timestamptz)
ORDER BY created_at, id;
