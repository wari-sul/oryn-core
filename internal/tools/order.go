package tools

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// ErrSoldOut is the typed sold-out result (CP2): the atomic conditional
// decrement matched no row because the on-hand stock was below the requested
// quantity. It is deliberately NOT a plain error string — the caller maps it
// to the §7.3 sold_out branch — while the tool result string beside it remains
// the {"ok":false,"reason":"sold_out"} envelope. It is a RESULT, not a data
// problem.
var ErrSoldOut = errors.New("tools: order_commit: sold out")

// orderCommit — §7.2, ORCHESTRATOR-INVOKED ONLY:
//
//	request  {conversation_id, variant_id, qty, contact{name,phone,address}, payment_method}
//	response {ok:false, reason:"sold_out"}            on a sold-out decrement (ErrSoldOut beside it)
//	        {order_id, order_no, fulfillment_state, receipt_json} otherwise
//	        replay → the SAME order (idempotency), never a second decrement.
//
// It is ONE micro-transaction executed inside the caller's tx (the caller
// owns COMMIT — for the burst test each call is its own transaction, and from
// the T9 handler it rides the turn's outcome transaction):
//
//  1. the atomic conditional decrement (UPDATE ... WHERE qty >= n → 0-or-1 row);
//  2. the append-only stock_movements row (reason 'sell', ref_id = order id);
//  3. the orders + order_items rows (prices from conversations.state ONLY);
//  4. the follow-up job enqueue (kind order.followup, dedupe_key per
//     conversation) — atomic with the order write, so a crash can never
//     leave an order without its follow-up or vice versa.
//
// Prices: from conversations.state.price_snapshot[variant_id] only (A3-6).
// The request carries NO prices, so the model can never corrupt one.
//
// Idempotency: the key "order:<conversation_id>" is derived server-side from
// the conversation id — one order per conversation in the sprint (Flow B
// opens a new conversation after a terminal state). The existence check runs
// FIRST (SELECT by idempotency key → found: return the stored order, stock
// untouched). Why this is safe against the classic check-then-act race: two
// commits of the same key are two turns of the SAME conversation, and the
// orchestrator serializes per-conversation turns on the conversation's
// advisory lock (T6) — concurrent same-key commits cannot happen. If the race
// somehow still landed at the orders INSERT (its UNIQUE (tenant_id,
// idempotency_key)), the plain INSERT fails and the tool returns an error — it
// NEVER maps a lost race to the stored order. Safety, not service: the
// caller's transaction rollback undoes the already-made stock decrement (both
// writes are inside ONE transaction, so nothing partial can commit, and no
// extra sale can exist). Under the orchestrator's serialization that path is
// unreachable.
func orderCommit(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, args json.RawMessage) (string, error) {
	var a struct {
		ConversationID string `json:"conversation_id"`
		VariantID      string `json:"variant_id"`
		Qty            int    `json:"qty"`
		Contact        struct {
			Name    string `json:"name"`
			Phone   string `json:"phone"`
			Address string `json:"address"`
		} `json:"contact"`
		PaymentMethod string `json:"payment_method"`
	}
	if err := decodeArgs(ToolOrderCommit, args, &a); err != nil {
		return "", err
	}
	// Single-variant: §7.2 asserts one variant per order in the sprint. The
	// request shape (exactly ONE variant_id) is the assertion — a multi-SKU
	// request is not expressible, so the tool validates the one variant it
	// has (below) and never spreads qty across items.
	if a.ConversationID != convID.String() {
		return "", fmt.Errorf("tools: order_commit: conversation_id %q does not match the turn's conversation %s", a.ConversationID, convID)
	}
	if a.Qty < 1 {
		return "", fmt.Errorf("tools: order_commit: qty must be at least 1")
	}
	if a.Contact.Phone == "" {
		return "", fmt.Errorf("tools: order_commit: contact.phone is required")
	}
	if a.Contact.Address == "" {
		return "", fmt.Errorf("tools: order_commit: contact.address is required")
	}
	vid, err := uuid.Parse(a.VariantID)
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: variant_id %q is not a uuid", a.VariantID)
	}
	q := db.New(tx)

	// 0. Idempotency FIRST: a replay returns the stored order and touches no
	// stock. (A same-key race reaches the INSERT below instead; see the
	// function comment for why that path is unreachable under serialization.)
	idem := "order:" + convID.String()
	existing, err := q.GetOrderByIdempotencyKey(ctx, db.GetOrderByIdempotencyKeyParams{TenantID: tenantID, IdempotencyKey: idem})
	switch {
	case err == nil:
		return replayEnvelope(existing)
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("tools: order_commit: look up order by idempotency key: %w", err)
	}

	// The conversation context: the state blob (the A3-6 snapshot) AND the
	// conversation's customer — order rows are keyed to the customer of the
	// conversation (FK (tenant_id, customer_id)).
	cc, err := db.New(tx).GetConversationContext(ctx, db.GetConversationContextParams{TenantID: tenantID, ID: convID})
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: load conversation: %w", err)
	}
	var state map[string]any
	if err := json.Unmarshal(cc.State, &state); err != nil {
		return "", fmt.Errorf("tools: order_commit: conversation state unreadable: %w", err)
	}
	snap := readSnapshot(state, "price_snapshot")
	entry, ok := snap[a.VariantID]
	if !ok {
		return "", fmt.Errorf("tools: order_commit: no price snapshot for variant %s — run catalog_lookup first", a.VariantID)
	}
	unit := saleUnit(entry.Price, entry.SalePrice)

	// The variant must exist in THIS tenant (also gives the receipt its SKU):
	// GetVariantSKU's WHERE tenant_id makes a foreign tenant's variant id a
	// not-found, and the FK alone would not answer it.
	sku, err := q.GetVariantSKU(ctx, db.GetVariantSKUParams{TenantID: tenantID, ID: vid})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("tools: order_commit: variant %s not found in this tenant", a.VariantID)
	}
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: load variant: %w", err)
	}

	// Delivery charge comes from the conversation's pinned config — one more
	// server-side number, never the model's.
	version, _ := stateVersion(state)
	cfg, err := agentcfg.Load(ctx, tx, tenantID, version)
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: load pinned config: %w", err)
	}
	if a.PaymentMethod == "" {
		return "", fmt.Errorf("tools: order_commit: payment_method is required")
	}
	// §7.4 code enforcement from the SAME pinned config the delivery charge
	// came from — not the model's word. The qty cap doubles as the int32
	// bound below: an uncapped qty beyond MaxInt32 would wrap negative in the
	// DecrementStockParams cast, make the `qty >= n` guard always true, and
	// INCREASE stock (defense in depth beside checkout_collect's cap).
	if a.Qty > cfg.Commerce.MaxQtyPerOrder {
		return "", fmt.Errorf("tools: order_commit: qty %d exceeds the config cap of %d", a.Qty, cfg.Commerce.MaxQtyPerOrder)
	}
	found := false
	for _, pm := range cfg.Commerce.PaymentMethods {
		if pm.Method == a.PaymentMethod {
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("tools: order_commit: payment method %q is not one this store accepts", a.PaymentMethod)
	}

	// 1. THE atomic conditional decrement (CONCEPT §8.2: 0-or-1 row; the
	// stock can never go negative). 0 rows → sold out: a typed result, no
	// order row, no movement row.
	affected, err := q.DecrementStock(ctx, db.DecrementStockParams{
		TenantID: tenantID, VariantID: vid, Qty: int32(a.Qty),
	})
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: decrement stock: %w", err)
	}
	if affected == 0 {
		return `{"ok":false,"reason":"sold_out"}`, ErrSoldOut
	}

	order := uuid.New()
	// 3. The order row. totals and address are server-side JSON; the
	// conversation's customer owns the order (FK (tenant_id, customer_id)).
	totals := orderTotals{
		UnitPrice:      unit,
		Qty:            a.Qty,
		Subtotal:       round2(unit * float64(a.Qty)),
		DeliveryCharge: round2(float64(cfg.Commerce.DeliveryCharge.Flat)),
		Currency:       CurrencyBDT,
	}
	totals.Total = round2(totals.Subtotal + totals.DeliveryCharge)
	totalsJSON, _ := json.Marshal(totals)
	address, _ := json.Marshal(map[string]any{"name": a.Contact.Name, "address": a.Contact.Address})

	// order_no: "ORD-" + eight secure-random base32 chars, UNIQUE per tenant.
	// A collision (one-in-a-billion class event) retries with a fresh suffix,
	// at most 3 times, then errors — the transaction rolls back entirely.
	var orderNo string
	for attempt := 0; attempt < 3; attempt++ {
		suffix, err := orderNoSuffix()
		if err != nil {
			return "", fmt.Errorf("tools: order_commit: generate order_no: %w", err)
		}
		if _, err := q.InsertMarketOrder(ctx, db.InsertMarketOrderParams{
			ID: order, TenantID: tenantID, OrderNo: "ORD-" + suffix,
			CustomerID:     cc.CustomerID,
			ConversationID: uuid.NullUUID{UUID: convID, Valid: true},
			PaymentMethod:  a.PaymentMethod,
			Totals:         totalsJSON,
			Address:        address,
			Phone:          a.Contact.Phone,
			IdempotencyKey: idem,
		}); errors.Is(err, pgx.ErrNoRows) {
			continue // (tenant_id, order_no) collision — retry a new suffix
		} else if err != nil {
			// Includes UNIQUE (tenant_id, idempotency_key) — under
			// serialization unreachable (see the idempotency note above).
			return "", fmt.Errorf("tools: order_commit: insert order: %w", err)
		}
		orderNo = "ORD-" + suffix
		break
	}
	if orderNo == "" {
		return "", fmt.Errorf("tools: order_commit: could not allocate a unique order_no after 3 tries")
	}

	// 2. Movement (after the decrement; before any error → order insert):
	// append-only ledger, reason 'sell', ref_id = the order.
	if err := q.InsertStockMovement(ctx, db.InsertStockMovementParams{
		TenantID: tenantID, VariantID: vid, Delta: int32(-a.Qty), Reason: "sell",
		RefID: uuid.NullUUID{UUID: order, Valid: true},
	}); err != nil {
		return "", fmt.Errorf("tools: order_commit: insert stock movement: %w", err)
	}

	// 4. One order item (single-variant sprint): unit price from the snapshot.
	if err := q.InsertOrderItem(ctx, db.InsertOrderItemParams{
		TenantID: tenantID, OrderID: order, VariantID: vid, Qty: int32(a.Qty),
		UnitPrice: numFor(unit),
	}); err != nil {
		return "", fmt.Errorf("tools: order_commit: insert order item: %w", err)
	}

	// The follow-up enqueue (kind order.followup; payload {order_id, order_no};
	// dedupe_key "order:<conversation_id>:followup" so a replayed turn never
	// double-enqueues). A consumer lands in T9/T10; until then rows wait at
	// run_at=now. Enqueued in THIS transaction — the point of the contract:
	// the order and its job commit together.
	followPayload, _ := json.Marshal(map[string]any{"order_id": order.String(), "order_no": orderNo})
	if _, err := q.EnqueueJob(ctx, db.EnqueueJobParams{
		TenantID: tenantID, Kind: "order.followup", Payload: followPayload,
		DedupeKey: pgtype.Text{Valid: true, String: idem + ":followup"},
		RunAt:     pgtype.Timestamptz{}, // → now(), the SQL's coalesce
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("tools: order_commit: enqueue follow-up job: %w", err)
	}

	env, err := json.Marshal(map[string]any{
		"order_id":          order.String(),
		"order_no":          orderNo,
		"fulfillment_state": "processing",
		"receipt_json": orderReceipt{
			OrderID: order.String(), OrderNo: orderNo,
			Items:          []orderReceiptItem{{SKU: sku, Qty: a.Qty, UnitPrice: unit}},
			Subtotal:       totals.Subtotal,
			DeliveryCharge: totals.DeliveryCharge,
			Total:          totals.Total,
			Currency:       CurrencyBDT,
			PaymentMethod:  a.PaymentMethod,
		},
	})
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: encode result: %w", err)
	}
	return string(env), nil
}

// replayEnvelope rebuilds the §7.2 response from the STORED order row (never
// from the replay's request): a retried turn gets the same ids, numbers and
// totals it already created.
func replayEnvelope(row db.GetOrderByIdempotencyKeyRow) (string, error) {
	var totals orderTotals
	if err := json.Unmarshal(row.Totals, &totals); err != nil {
		return "", fmt.Errorf("tools: order_commit: stored totals unreadable: %w", err)
	}
	unit, err := numFloat(row.UnitPrice)
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: stored unit price unreadable: %w", err)
	}
	env, err := json.Marshal(map[string]any{
		"order_id":          row.ID.String(),
		"order_no":          row.OrderNo,
		"fulfillment_state": row.FulfillmentState,
		"receipt_json": orderReceipt{
			OrderID: row.ID.String(), OrderNo: row.OrderNo,
			Items:          []orderReceiptItem{{SKU: row.Sku, Qty: int(row.Qty), UnitPrice: unit}},
			Subtotal:       totals.Subtotal,
			DeliveryCharge: totals.DeliveryCharge,
			Total:          totals.Total,
			Currency:       CurrencyBDT,
			PaymentMethod:  row.PaymentMethod,
		},
	})
	if err != nil {
		return "", fmt.Errorf("tools: order_commit: encode replay result: %w", err)
	}
	return string(env), nil
}

// orderTotals is the orders.totals JSON: every quoted number, priced from the
// snapshot and the pinned config (A3-6 + §7.4).
type orderTotals struct {
	UnitPrice      float64 `json:"unit_price"`
	Qty            int     `json:"qty"`
	Subtotal       float64 `json:"subtotal"`
	DeliveryCharge float64 `json:"delivery_charge"`
	Total          float64 `json:"total"`
	Currency       string  `json:"currency"`
}

type orderReceiptItem struct {
	SKU       string  `json:"sku"`
	Qty       int     `json:"qty"`
	UnitPrice float64 `json:"unit_price"`
}

// orderReceipt is the §7.2 receipt_json (the exact totals the agent quoted).
type orderReceipt struct {
	OrderID        string             `json:"order_id"`
	OrderNo        string             `json:"order_no"`
	Items          []orderReceiptItem `json:"items"`
	Subtotal       float64            `json:"subtotal"`
	DeliveryCharge float64            `json:"delivery_charge"`
	Total          float64            `json:"total"`
	Currency       string             `json:"currency"`
	PaymentMethod  string             `json:"payment_method"`
}

// numFor encodes a money float as a numeric(12,2) parameter.
func numFor(x float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%.2f", x))
	return n
}

// orderNoSuffix draws 5 secure random bytes → 8 base32 chars ("ORD-XXXXXXXX").
func orderNoSuffix() (string, error) {
	var b [5]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", fmt.Errorf("tools: order_commit: %w", err)
	}
	return base32.StdEncoding.EncodeToString(b[:]), nil
}
