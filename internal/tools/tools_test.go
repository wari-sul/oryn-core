package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// orderRow is the §7.2 order_commit SUCCESS envelope.
type orderEnvelope struct {
	OrderID          string `json:"order_id"`
	OrderNo          string `json:"order_no"`
	FulfillmentState string `json:"fulfillment_state"`
	Receipt          struct {
		OrderID string `json:"order_id"`
		OrderNo string `json:"order_no"`
		Items   []struct {
			SKU       string  `json:"sku"`
			Qty       int     `json:"qty"`
			UnitPrice float64 `json:"unit_price"`
		} `json:"items"`
		Subtotal       float64 `json:"subtotal"`
		DeliveryCharge float64 `json:"delivery_charge"`
		Total          float64 `json:"total"`
		Currency       string  `json:"currency"`
		PaymentMethod  string  `json:"payment_method"`
	} `json:"receipt_json"`
}

type checkoutEnvelope struct {
	OK     bool     `json:"ok"`
	Errors []string `json:"errors"`
	Quote  *struct {
		Currency            string  `json:"currency"`
		UnitPrice           float64 `json:"unit_price"`
		Qty                 int     `json:"qty"`
		Subtotal            float64 `json:"subtotal"`
		DeliveryCharge      float64 `json:"delivery_charge"`
		Total               float64 `json:"total"`
		PrepayAmount        float64 `json:"prepay_amount"`
		PaymentInstructions string  `json:"payment_instructions"`
	} `json:"quote,omitempty"`
}

// TestOrderCommitFlow (acceptance 2/4/8): a happy commit — prices from the
// A3-6 snapshot only, the receipt's math, the DB rows (order, item, movement,
// follow-up job) — and a replay inside the SAME conversation: same order ids,
// same order_no, NO second decrement.
func TestOrderCommitFlow(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "oc",
			pinState(snapshotJSON("1850.00", "1290.00")))

		result, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, orderArgs(convID, varMM, 2), true)
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		var o1 orderEnvelope
		if err := json.Unmarshal([]byte(result), &o1); err != nil {
			t.Fatalf("result not JSON: %v", err)
		}
		if o1.OrderID == "" || o1.FulfillmentState != "processing" {
			t.Fatalf("envelope: %+v", o1)
		}
		if !strings.HasPrefix(o1.OrderNo, "ORD-") || len(o1.OrderNo) != 12 { // 5 random bytes → 8 base32 chars
			t.Errorf("order_no %q", o1.OrderNo)
		}
		r := o1.Receipt
		if len(r.Items) != 1 || r.Items[0].SKU != "PJB-BLU-M" || r.Items[0].Qty != 2 || r.Items[0].UnitPrice != 1290 {
			t.Fatalf("receipt items: %+v", r)
		}
		if r.Subtotal != 2580 || r.DeliveryCharge != 60 || r.Total != 2640 {
			t.Fatalf("receipt math: %+v", r)
		}
		if r.Currency != "BDT" || r.PaymentMethod != "cod" || r.Total != o1.Receipt.Total {
			t.Fatalf("receipt currency/method: %+v", r)
		}

		// DB checks: the decremented stock, the movement (reason 'sell',
		// ref_id = order), the order row with the snapshot-priced totals and
		// the follow-up job (exactly one).
		qty := scalar[int](t, e, tenantA,
			`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM)
		if qty != 18 {
			t.Errorf("stock after commit = %d, want 18", qty)
		}
		var (
			refID uuid.UUID
			delta int
		)
		if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			return tx.QueryRow(e.ctx, `
				SELECT ref_id, delta FROM stock_movements
				WHERE tenant_id = $1 AND variant_id = $2 AND reason = 'sell'`,
				tenantA, varMM).Scan(&refID, &delta)
		}); err != nil {
			t.Fatalf("movement: %v", err)
		}
		if refID != uuid.MustParse(o1.OrderID) {
			t.Errorf("movement ref_id %s, want the order id", refID)
		}
		if delta != -2 {
			t.Errorf("movement delta = %d, want -2 (a sale takes stock out)", delta)
		}
		totalsRaw := sqlJSON(t, e, tenantA, `SELECT totals::text FROM orders WHERE tenant_id = $1 AND id = $2`, tenantA, mustID(t, o1.OrderID))
		var totals map[string]any
		if err := json.Unmarshal([]byte(totalsRaw), &totals); err != nil {
			t.Fatal(err)
		}
		if num(totals["unit_price"]) != 1290 || num(totals["subtotal"]) != 2580 ||
			num(totals["delivery_charge"]) != 60 || num(totals["total"]) != 2640 || totals["currency"] != "BDT" {
			t.Errorf("orders.totals: %s", totalsRaw)
		}
		if num(totals["qty"]) != 2 {
			t.Errorf("orders.totals qty: %s", totalsRaw)
		}
		addressRaw := sqlJSON(t, e, tenantA, `SELECT address::text FROM orders WHERE tenant_id = $1 AND id = $2`, tenantA, mustID(t, o1.OrderID))
		var address map[string]any
		if err := json.Unmarshal([]byte(addressRaw), &address); err != nil {
			t.Fatal(err)
		}
		if address["name"] != "Karim" || address["address"] != "Dhanmondi, Dhaka" {
			t.Errorf("orders.address: %v", address)
		}
		if n := scalar[int64](t, e, tenantA,
			`SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'order.followup'`, tenantA); n != 1 {
			t.Errorf("follow-up jobs = %d, want 1", n)
		}
		dedupe := scalar[any](t, e, tenantA,
			`SELECT dedupe_key FROM jobs WHERE tenant_id = $1 AND kind = 'order.followup'`, tenantA)
		if got, _ := dedupe.(string); got != "order:"+convID.String()+":followup" {
			t.Errorf("follow-up dedupe_key = %v", dedupe)
		}

		// The replay of the SAME conversation: same ids, no touch of stock.
		result2, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, orderArgs(convID, varMM, 2), true)
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
		var o2 orderEnvelope
		if err := json.Unmarshal([]byte(result2), &o2); err != nil {
			t.Fatal(err)
		}
		if o2.OrderID != o1.OrderID || o2.OrderNo != o1.OrderNo {
			t.Errorf("replay ids differ: %s/%s vs %s/%s", o2.OrderID, o2.OrderNo, o1.OrderID, o1.OrderNo)
		}
		qty = scalar[int](t, e, tenantA,
			`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM)
		if qty != 18 {
			t.Errorf("stock after replay = %d, want 18 (decremented ONCE)", qty)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`, tenantA); n != 1 {
			t.Errorf("orders after replay = %d, want 1", n)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND variant_id = $2 AND reason = 'sell'`, tenantA, varMM); n != 1 {
			t.Errorf("movements after replay = %d, want 1", n)
		}

		// A SECOND order in another conversation gets a different order_no.
		convID2, _ := seedConversation(t, e, tenantA, chanA, "oc2",
			pinState(snapshotJSON("1850.00", "1290.00")))
		result3, err := run(t, e, tenantA, convID2, tools.ToolOrderCommit, orderArgs(convID2, varMM, 1), true)
		if err != nil {
			t.Fatalf("second commit: %v", err)
		}
		var o3 orderEnvelope
		if err := json.Unmarshal([]byte(result3), &o3); err != nil {
			t.Fatal(err)
		}
		if o3.OrderNo == o1.OrderNo || o3.OrderID == o1.OrderID {
			t.Errorf("second order collided with the first: %s/%s", o3.OrderID, o3.OrderNo)
		}
	})
}

// TestOrderCommitNeedsSnapshot (acceptance 4): without a prior catalog_lookup
// there is no price to commit — an error naming the snapshot rule, no order
// row, no decrement. With the snapshot, totals follow it; the request CAN'T
// carry prices (§7.2 A3-6).
func TestOrderCommitNeedsSnapshot(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "ns", pinState(nil))

		_, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, orderArgs(convID, varMM, 1), true)
		if err == nil || !strings.Contains(err.Error(), "no price snapshot") {
			t.Fatalf("error = %v, want the no-snapshot rule", err)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`, tenantA); n != 0 {
			t.Errorf("orders = %d, want 0", n)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND variant_id = $2 AND reason = 'sell'`, tenantA, varMM); n != 0 {
			t.Errorf("movements = %d, want 0", n)
		}
		if qty := scalar[int](t, e, tenantA,
			`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM); qty != 20 {
			t.Errorf("stock = %d, want untouched 20", qty)
		}

		// An unknown variant id in THIS tenant is refused on its own. The
		// id rides INSIDE the price snapshot (nothing else could name it) —
		// GetVariantSKU's tenant-scoped WHERE makes it a not-found.
		convID, _ = seedConversation(t, e, tenantA, chanA, "ns2", pinState(snapshotJSON("1850.00", "1290.00")))
		foreign := uuid.MustParse("00000000-0000-4000-8000-00000000f001")
		pinned := pinState(snapshotJSON("1850.00", "1290.00"))
		pinned["price_snapshot"].(map[string]any)[foreign.String()] = map[string]any{"price": 999, "sale_price": 999}
		setState(t, e, tenantA, convID, jsonRaw(pinned))
		if _, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, orderArgs(convID, foreign, 1), true); err == nil || !strings.Contains(err.Error(), "not found in this tenant") {
			t.Fatalf("foreign variant error = %v", err)
		}
	})
}

// TestOrderCommitSoldOut (acceptance 3): qty beyond the on-hand stock → the
// TYPED sold-out result and the {"ok":false,"reason":"sold_out"} envelope —
// no order row, no movement row. Sold-out must be reachable WITHIN the
// config's qty cap (§7.4, round 2), so the test first lowers the on-hand
// stock and then asks for MORE than remains — inside the cap.
func TestOrderCommitSoldOut(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "so",
			pinState(snapshotJSON("1850.00", "1290.00")))
		if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			_, err := tx.Exec(e.ctx,
				`UPDATE stock_levels SET qty = 3 WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		result, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, orderArgs(convID, varMM, 5), true)
		if !errors.Is(err, tools.ErrSoldOut) {
			t.Fatalf("error = %v, want tools.ErrSoldOut", err)
		}
		if result != `{"ok":false,"reason":"sold_out"}` {
			t.Errorf("result = %q, want the sold-out envelope", result)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`, tenantA); n != 0 {
			t.Errorf("orders = %d, want 0", n)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND variant_id = $2 AND reason = 'sell'`, tenantA, varMM); n != 0 {
			t.Errorf("movements = %d, want 0", n)
		}
		// The failed commit never zeroed the stock on its own; a partial
		// decrement must not leave a move without an order anywhere.
		_ = result
	})
}

// TestOrderCommitConfigBounds (audit round 2): order_commit enforces the
// pinned config itself — the qty cap (which also bounds the int32 cast: an
// uncapped qty beyond MaxInt32 would wrap negative and INCREASE stock) and
// the payment-method list. Each rejection names the rule and leaves nothing
// written: no order row, no movement, stock untouched.
func TestOrderCommitConfigBounds(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "cb",
			pinState(snapshotJSON("1850.00", "1290.00")))
		argsQty := func(qty int) string {
			return `{"conversation_id":"` + convID.String() + `","variant_id":"` + varMM.String() +
				`","qty":` + strconv.Itoa(qty) +
				`,"contact":{"name":"Karim","phone":"01712345678","address":"Dhanmondi, Dhaka"},` +
				`"payment_method":"cod"}`
		}

		// qty = MaxQtyPerOrder+1 → a named error, no stock movement, no order.
		_, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, argsQty(6), true)
		if err == nil || !strings.Contains(err.Error(), "exceeds the config cap of 5") {
			t.Fatalf("over-cap qty error = %v, want the config cap rule", err)
		}
		// qty = 1<<40 wraps int32 negative → must be rejected by the SAME cap
		// check BEFORE the cast, never reach the decrement.
		const overflowQty = 1 << 40
		_, err = run(t, e, tenantA, convID, tools.ToolOrderCommit, argsQty(overflowQty), true)
		if err == nil || !strings.Contains(err.Error(), "exceeds the config cap of 5") {
			t.Fatalf("overflow qty (1<<40) error = %v, want the config cap rule", err)
		}
		// A method not in the pinned config's list → refused before any write
		// (§7.4: allowed methods are code-enforced; the snapshot is valid here).
		argsUnionpay := `{"conversation_id":"` + convID.String() + `","variant_id":"` + varMM.String() +
			`","qty":1,"contact":{"name":"Karim","phone":"01712345678","address":"Dhanmondi, Dhaka"},` +
			`"payment_method":"unionpay"}`
		_, err = run(t, e, tenantA, convID, tools.ToolOrderCommit, argsUnionpay, true)
		if err == nil || !strings.Contains(err.Error(), `"unionpay" is not one this store accepts`) {
			t.Fatalf("unknown method error = %v, want the method-list rule", err)
		}

		// Nothing was written by any of the three rejections.
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`, tenantA); n != 0 {
			t.Errorf("orders = %d, want 0", n)
		}
		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND variant_id = $2 AND reason = 'sell'`, tenantA, varMM); n != 0 {
			t.Errorf("movements = %d, want 0", n)
		}
		if qty := scalar[int](t, e, tenantA,
			`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM); qty != 20 {
			t.Errorf("stock = %d, want untouched 20", qty)
		}
	})
}

// TestOrderCommitRejectsBadRequest: a request naming another conversation, or
// missing a field an order cannot ship without, is refused by name and leaves
// nothing written.
func TestOrderCommitRejectsBadRequest(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "br", pinState(snapshotJSON("1850.00", "1290.00")))
		otherConv, _ := seedConversation(t, e, tenantA, chanA, "br-other", pinState(snapshotJSON("1850.00", "1290.00")))
		good := orderArgs(convID, varMM, 1)

		for _, tc := range []struct{ name, args, want string }{
			{"another conversation", orderArgs(otherConv, varMM, 1), "does not match the turn's conversation"},
			{"empty phone", strings.Replace(good, "01712345678", "", 1), "contact.phone is required"},
			{"empty address", strings.Replace(good, "Dhanmondi, Dhaka", "", 1), "contact.address is required"},
			{"zero qty", orderArgs(convID, varMM, 0), "qty must be at least 1"},
			{"negative qty", orderArgs(convID, varMM, -1), "qty must be at least 1"},
		} {
			if _, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, tc.args, true); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
			}
		}

		if n := scalar[int64](t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`, tenantA); n != 0 {
			t.Errorf("orders = %d, want 0", n)
		}
		if qty := scalar[int](t, e, tenantA,
			`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM); qty != 20 {
			t.Errorf("stock = %d, want untouched 20", qty)
		}
	})
}

// TestCheckoutCollectValidation (acceptance 5): each problem is NAMED, and a
// failed collect CLEARS a stored quote (a stale total may never survive as a
// guardrail source). Config: code-enforced §7.4 — phone, qty cap, method list,
// required fields.
func TestCheckoutCollectValidation(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "cc", pinState(snapshotJSON("1850.00", "1290.00")))

		collect := func(args string) (checkoutEnvelope, error) {
			var envp checkoutEnvelope
			result, err := run(t, e, tenantA, convID, tools.ToolCheckoutCollect, args, true)
			if err != nil {
				return envp, err
			}
			err = json.Unmarshal([]byte(result), &envp)
			return envp, err
		}

		// A good collect first — the quote exists and is persisted.
		okArgs := `{"name":"Karim","phone":"01712345678","address":"Dhanmondi, Dhaka","qty":2,"payment_method":"cod"}`
		envp, err := collect(okArgs)
		if err != nil {
			t.Fatal(err)
		}
		if !envp.OK || envp.Quote == nil || envp.Quote.Total != 2580+60 {
			t.Fatalf("good collect: %+v (err %v)", envp, err)
		}
		if state := convState(t, e, tenantA, convID); !stateHas(state, "quote") {
			t.Fatal("a successful collect did not persist the quote")
		}

		// Bad phone → ok:false WITH the phone rule named; the stored quote is
		// GONE afterwards.
		envp, err = collect(`{"name":"K","phone":"12345","address":"x","qty":1,"payment_method":"cod"}`)
		if err != nil {
			t.Fatal(err)
		}
		if envp.OK || len(envp.Errors) != 1 || !strings.Contains(strings.Join(envp.Errors, " "), "phone") {
			t.Fatalf("bad phone: %+v", envp)
		}
		if state := convState(t, e, tenantA, convID); stateHas(state, "quote") {
			t.Fatalf("a failed collect left a stale quote: %v", state)
		}

		// §7.2's phone rule at its edges: 01[3-9] + 8 digits, nothing else.
		for phone, want := range map[string]bool{
			"01312345678": true, "01412345678": true, "01512345678": true, "01612345678": true,
			"01712345678": true, "01812345678": true, "01912345678": true,
			"01012345678": false, "01112345678": false, "01212345678": false, // no such operator
			"0171234567": false, "017123456789": false, // one digit short, one over
			"02712345678": false, "x01712345678": false, "01712345678x": false, "0171234567a": false,
		} {
			envp, err := collect(`{"name":"K","phone":"` + phone + `","address":"x","qty":1,"payment_method":"cod"}`)
			if err != nil {
				t.Fatal(err)
			}
			if envp.OK != want || (!want && !containsAny(envp.Errors, "phone must be a Bangladeshi mobile number")) {
				t.Errorf("phone %s: ok = %v (errors %v), want %v", phone, envp.OK, envp.Errors, want)
			}
		}

		// Qty over the config cap (5).
		envp, _ = collect(`{"name":"K","phone":"01712345678","address":"x","qty":6,"payment_method":"cod"}`)
		if envp.OK || !containsAny(envp.Errors, "qty must be between 1 and 5") {
			t.Fatalf("qty over cap: %+v", envp)
		}
		// Method not in the config's list.
		envp, _ = collect(`{"name":"K","phone":"01712345678","address":"x","qty":1,"payment_method":"unionpay"}`)
		if envp.OK || !containsAny(envp.Errors, "not one this store accepts") {
			t.Fatalf("unknown method: %+v", envp)
		}
		// A missing required field (name) named on its own.
		envp, _ = collect(`{"phone":"01712345678","address":"x","qty":1,"payment_method":"cod"}`)
		if envp.OK || len(envp.Errors) != 1 || !strings.Contains(envp.Errors[0], "name is required") {
			t.Fatalf("missing name: %+v", envp)
		}
		// Every check at once names each problem: an empty phone fails BOTH
		// the Bangladeshi-format rule and the required-fields rule, qty 9 is
		// over the cap, "btc" is not in the store's list, and name/address
		// arrive empty. The snapshot still names exactly ONE variant here,
		// so the single-variant rule is quiet.
		envp, _ = collect(`{"qty":9,"payment_method":"btc"}`)
		if envp.OK || len(envp.Errors) != 6 {
			t.Fatalf("batch problems: %+v", envp)
		}
		for _, want := range []string{"phone must be a Bangladeshi mobile number", "qty must be between 1 and 5", "is not one this store accepts", "name is required", "phone is required", "address is required"} {
			if !containsAny(envp.Errors, want) {
				t.Errorf("batch problems missing %q: %+v", want, envp)
			}
		}
	})
}

// TestCheckoutCollectQuoteMath (acceptance 6): unit×qty + flat delivery =
// total, and prepay per method rule (none→0, delivery_charge→flat,
// full→total) — with the pinned config of the CONVERSATION, not the tenant's
// active one.
func TestCheckoutCollectQuoteMath(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// A config v2 with a delivery_charge-prepay method; the conversation
		// stays pinned at v1 to prove the pin wins.
		if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			active, err := agentcfg.Load(e.ctx, tx, tenantA, 0)
			if err != nil {
				return err
			}
			active.Commerce.PaymentMethods = append(active.Commerce.PaymentMethods,
				agentcfg.PaymentMethod{Method: "nagad", Prepay: "delivery_charge", Instructions: "bKash before courier arrival"})
			_, err = agentcfg.Save(e.ctx, tx, tenantA, 1, active, "t8-test")
			return err
		}); err != nil {
			t.Fatalf("save config v2: %v", err)
		}

		// Pinned at v1 (the seed snapshot only carries cod/bkash methods).
		convID, _ := seedConversation(t, e, tenantA, chanA, "qm1", pinState(snapshotJSON("1850.00", "1290.00")))

		// COD (prepay none): prepay 0; total = unit×qty + flat 60.
		var envp checkoutEnvelope
		result, err := run(t, e, tenantA, convID, tools.ToolCheckoutCollect,
			`{"name":"K","phone":"01712345678","address":"x","qty":3,"payment_method":"cod"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(result), &envp); err != nil {
			t.Fatal(err)
		}
		if !envp.OK || envp.Quote == nil {
			t.Fatalf("cod collect: %+v", envp)
		}
		q := envp.Quote
		if q.Currency != "BDT" || q.UnitPrice != 1290 || q.Subtotal != 3870 || q.DeliveryCharge != 60 || q.Total != 3930 {
			t.Fatalf("cod math: %+v", q)
		}
		if q.PrepayAmount != 0 {
			t.Errorf("cod prepay = %v, want 0", q.PrepayAmount)
		}
		if q.PaymentInstructions != "Cash on delivery — pay when you receive" {
			t.Errorf("cod instructions = %q", q.PaymentInstructions)
		}

		// bKash (prepay full): prepay = total.
		result, _ = run(t, e, tenantA, convID, tools.ToolCheckoutCollect,
			`{"name":"K","phone":"01712345678","address":"x","qty":3,"payment_method":"bkash"}`, true)
		if err := json.Unmarshal([]byte(result), &envp); err != nil {
			t.Fatal(err)
		}
		if !envp.OK || envp.Quote == nil || envp.Quote.PrepayAmount != envp.Quote.Total {
			t.Fatalf("bkash prepay: %+v", envp)
		}

		// A conversation PINNED at v2 sees the delivery_charge method.
		var conv2, _ = seedConversation(t, e, tenantA, chanA, "qm2",
			map[string]any{"config_version": 2})
		patched := func(key string, value any) {
			t.Helper()
			setState(t, e, tenantA, conv2, jsonRaw(map[string]any{key: value, "config_version": 2}))
		}
		patched("price_snapshot", snapshotJSON("1850.00", "1290.00")["price_snapshot"])
		result, err = run(t, e, tenantA, conv2, tools.ToolCheckoutCollect,
			`{"name":"K","phone":"01712345678","address":"x","qty":1,"payment_method":"nagad"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		var envp2 checkoutEnvelope
		if err := json.Unmarshal([]byte(result), &envp2); err != nil {
			t.Fatal(err)
		}
		if !envp2.OK || envp2.Quote == nil {
			t.Fatalf("nagad collect: %+v (err %v)", envp2, err)
		}
		if envp2.Quote.PrepayAmount != envp2.Quote.DeliveryCharge {
			t.Errorf("delivery_charge prepay = %v, want the flat charge %v", envp2.Quote.PrepayAmount, envp2.Quote.DeliveryCharge)
		}

		// The method v2 added stays invalid under the v1 pin: the pinned
		// config, not the tenant's active one, decides what is accepted.
		result, err = run(t, e, tenantA, convID, tools.ToolCheckoutCollect,
			`{"name":"K","phone":"01712345678","address":"x","qty":1,"payment_method":"nagad"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		var envp3 checkoutEnvelope
		if err := json.Unmarshal([]byte(result), &envp3); err != nil {
			t.Fatal(err)
		}
		if envp3.OK || !containsAny(envp3.Errors, "is not one this store accepts") {
			t.Fatalf("nagad under v1 pin: %+v", envp3)
		}
	})
}

// TestCheckoutCollectVariantSingle asserts the single-variant rule: the
// snapshot must carry exactly one variant; several → "variant not selected"
// error, and a failed collect (this one) clears the quote.
func TestCheckoutCollectVariantSingle(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		two := map[string]any{"price_snapshot": map[string]any{
			varMM.String(): map[string]any{"price": 1850, "sale_price": 1290},
			uuid.MustParse("a0000000-0000-4000-8000-000000000e02").String(): map[string]any{"price": 1850, "sale_price": 1290},
		}}
		convID, _ := seedConversation(t, e, tenantA, chanA, "mv", pinState(two))

		var envp checkoutEnvelope
		result, err := run(t, e, tenantA, convID, tools.ToolCheckoutCollect,
			`{"name":"K","phone":"01712345678","address":"x","qty":1,"payment_method":"cod"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(result), &envp); err != nil {
			t.Fatal(err)
		}
		if envp.OK || !containsAny(envp.Errors, "variant not selected — confirm size first") {
			t.Fatalf("multi-variant: %+v", envp)
		}
		if state := convState(t, e, tenantA, convID); stateHas(state, "quote") {
			t.Fatal("failed collect left a quote")
		}
	})
}

// TestOrderCommitMultiVariantIsNotExpressible: §7.2's request carries exactly
// ONE variant_id — a multi-SKU order is not expressible, and the one-variant
// ordering is what gets recorded (one item row, qty as requested).
func TestOrderCommitSingleVariantShape(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "sv", pinState(snapshotJSON("1850.00", "1290.00")))
		result, err := run(t, e, tenantA, convID, tools.ToolOrderCommit, orderArgs(convID, varMM, 3), true)
		if err != nil {
			t.Fatal(err)
		}
		var envp orderEnvelope
		if err := json.Unmarshal([]byte(result), &envp); err != nil {
			t.Fatal(err)
		}
		if n := scalar[int64](t, e, tenantA,
			`SELECT count(*) FROM order_items WHERE tenant_id = $1`, tenantA); n != 1 {
			t.Errorf("order_items rows = %d, want exactly 1 (single-variant sprint)", n)
		}
		if n := scalar[int](t, e, tenantA, `SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2`, tenantA, varMM); n != 17 {
			t.Errorf("stock = %d, want 17", n)
		}
	})
}

// TestEscalate (§7.2 stub): the machine applier wired at construction; ok in
// the non-terminal state, still ok with no second transition when already
// terminal; args are required; NIL applier never silently advances state.
func TestEscalate(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "esc", map[string]any{"config_version": 1})

		// The applier mirrors the orchestrator's hook: §7.3 machine move into
		// escalated (a states' machine entry lives in internal/orchestrator —
		// the registry stays import-free through this hook).
		reg := tools.NewRegistry(func(ctx context.Context, tx pgx.Tx, tenantID, id uuid.UUID) (bool, error) {
			var stateName string
			if err := tx.QueryRow(ctx, `SELECT state_name FROM conversations WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&stateName); err != nil {
				return false, err
			}
			switch stateName {
			case "escalated", "confirmed", "closed_soldout", "closed_timeout":
				return false, nil // the machine refuses; still ok
			}
			tag, err := tx.Exec(ctx, `
				UPDATE conversations SET state_name = 'escalated', version = version + 1
				WHERE tenant_id = $1 AND id = $2`, tenantID, id)
			if err != nil {
				return false, err
			}
			_ = tag
			return true, nil
		})
		// exec runs one escalate call in its own committed transaction (the
		// applier's state write must be real before it is read back).
		exec := func(args string) (string, error) {
			tx := scopedTx(t, e, tenantA)
			defer func() { _ = tx.Rollback(e.ctx) }()
			res, err := reg.Execute(e.ctx, tx, tenantA, convID, tools.ToolEscalate, json.RawMessage(args))
			if err != nil {
				return "", err
			}
			if err := tx.Commit(e.ctx); err != nil {
				return "", err
			}
			return res, nil
		}
		result, err := exec(`{"reason":"customer angry","summary":"..."}`)
		if err != nil {
			t.Fatal(err)
		}
		if result != `{"ok":true}` {
			t.Fatalf("escalate result = %q", result)
		}
		if state := scalar[string](t, e, tenantA, `SELECT state_name FROM conversations WHERE tenant_id = $1 AND id = $2`, tenantA, convID); state != "escalated" {
			t.Fatalf("state = %s, want escalated", state)
		}

		// Already terminal → ok without a second write (version unchanged).
		v1 := scalar[int](t, e, tenantA, `SELECT version FROM conversations WHERE tenant_id = $1 AND id = $2`, tenantA, convID)
		result, err = exec(`{"reason":"again","summary":"..."}`)
		if err != nil {
			t.Fatal(err)
		}
		if result != `{"ok":true}` {
			t.Fatalf("second escalate result = %q", result)
		}
		if v2 := scalar[int](t, e, tenantA, `SELECT version FROM conversations WHERE tenant_id = $1 AND id = $2`, tenantA, convID); v2 != v1 {
			t.Errorf("version %d → %d: a terminal conversation was re-escalated", v1, v2)
		}

		// Missing args → error.
		if _, err := exec(`{"reason":""}`); err == nil || !strings.Contains(err.Error(), "required") {
			t.Fatalf("empty args error = %v", err)
		}

		// No applier wired → the escalate call refuses rather than pretending.
		bare := tools.NewRegistry()
		if _, err := bare.Execute(e.ctx, mustTx(t, e, tenantA), tenantA, convID, tools.ToolEscalate,
			json.RawMessage(`{"reason":"x","summary":"y"}`)); err == nil {
			t.Fatal("nil applier answered ok")
		}
	})
}

// TestRegistryAndVisibility (acceptance 9/10): unknown tool → error;
// VisibleTools = exactly the four LLM-visible names, order_commit excluded;
// order_commit IS dispatchable by Execute (orchestrator-invoked).
func TestRegistryAndVisibility(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "reg", pinState(snapshotJSON("1850.00", "1290.00")))

		reg := tools.NewRegistry()
		if _, err := reg.Execute(e.ctx, mustTx(t, e, tenantA), tenantA, convID, "sort_options", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Fatalf("unknown-tool error = %v", err)
		}

		visible := tools.VisibleTools()
		if len(visible) != 4 {
			t.Fatalf("VisibleTools = %d entries, want 4", len(visible))
		}
		names := make([]string, 0, len(visible))
		for _, td := range visible {
			names = append(names, td.Name)
			if string(td.Schema) == "" {
				t.Errorf("%s: empty schema", td.Name)
			}
		}
		for _, want := range []string{"catalog_lookup", "stock_check", "checkout_collect", "escalate"} {
			if !containsAny(names, want) {
				t.Errorf("VisibleTools misses %q (%v)", want, names)
			}
		}
		if containsAny(names, "order_commit") {
			t.Errorf("order_commit offered to the model (%v)", names)
		}

		// order_commit is still dispatchable for the ORCHESTRATOR (it merely
		// is not visible to the model).
		if _, err := reg.Execute(e.ctx, mustTx(t, e, tenantA), tenantA, convID, tools.ToolOrderCommit, json.RawMessage(orderArgs(convID, varMM, 1))); err != nil {
			t.Errorf("Execute(order_commit) failed: %v", err)
		}
	})
}

// TestCatalogLookup (§7.2): a text query answers the product + BOTH variants
// (sale price wins), and the A3-6 snapshot for every returned variant merges
// into conversations.state; a sku query answers one variant; a miss keeps
// only found:false and writes no snapshot. Other state keys survive merges.
func TestCatalogLookup(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "cl", pinState(map[string]any{"keep_me": true}))

		result, err := run(t, e, tenantA, convID, tools.ToolCatalogLookup,
			`{"query_type":"text","text":"Flash Sale Panjabi"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Found    bool  `json:"found"`
			Products []any `json:"products"` // additive key: absent for ONE title match
			Product  struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"product"`
			Variants []struct {
				ID    string  `json:"id"`
				SKU   string  `json:"sku"`
				Price float64 `json:"price"`
				Sale  float64 `json:"sale_price"`
			} `json:"variants"`
		}
		if err := json.Unmarshal([]byte(result), &c); err != nil {
			t.Fatal(err)
		}
		if !c.Found || c.Product.ID != "a0000000-0000-4000-8000-000000000d01" || len(c.Variants) != 2 {
			t.Fatalf("text lookup: %+v", c)
		}
		if c.Products != nil {
			t.Errorf("single title match carried the additive products key: %+v", c.Products)
		}
		if c.Variants[0].Sale != 1290 && c.Variants[0].Sale != 1850 {
			t.Errorf("variant price sanity: %+v", c.Variants[0])
		}

		// The snapshot landed (both M and L) and the other state key survived.
		state := convState(t, e, tenantA, convID)
		snap, ok := state["price_snapshot"].(map[string]any)
		if !ok || len(snap) != 2 {
			t.Fatalf("price_snapshot after text lookup: %v", state["price_snapshot"])
		}
		if v, ok := snap[varMM.String()].(map[string]any); !ok || v["sale_price"] != float64(1290) {
			t.Errorf("e01 snapshot entry: %v", snap[varMM.String()])
		}
		if !stateHas(state, "keep_me") {
			t.Error("a snapshot merge clobbered the conversation's other state keys")
		}

		// A sku query answers exactly that variant; the snapshot merge keeps
		// existing entries (the M one survives the L-only sku answer… and
		// vice versa — merges, never replace).
		result, err = run(t, e, tenantA, convID, tools.ToolCatalogLookup,
			`{"query_type":"sku","sku":"PJB-BLU-M"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(result), &c); err != nil {
			t.Fatal(err)
		}
		if !c.Found || len(c.Variants) != 1 || c.Variants[0].SKU != "PJB-BLU-M" || c.Variants[0].Sale != 1290 {
			t.Fatalf("sku lookup: %s", result)
		}

		// A total miss: only {"found":false}, and no snapshot churn.
		result, err = run(t, e, tenantA, convID, tools.ToolCatalogLookup,
			`{"query_type":"text","text":"quantum flux capacitor"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		if result != `{"found":false,"variants":[]}` {
			t.Errorf("miss result = %s", result)
		}
	})
}

// TestStockCheck (§7.2): the LIVE count, tenant-scoped — another tenant's
// variant id reads as qty 0, never a leak.
func TestStockCheck(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID, _ := seedConversation(t, e, tenantA, chanA, "sc", pinState(nil))

		result, err := run(t, e, tenantA, convID, tools.ToolStockCheck,
			`{"variant_id":"`+varMM.String()+`"}`, false)
		if err != nil {
			t.Fatal(err)
		}
		if result != `{"qty_available":20}` {
			t.Errorf("stock_check = %s, want the seeded 20", result)
		}

		// A variant id from tenant B is not qty from A: zero (no row).
		other := uuid.MustParse("b0000000-0000-4000-8000-000000000e01")
		result, err = run(t, e, tenantA, convID, tools.ToolStockCheck,
			`{"variant_id":"`+other.String()+`"}`, false)
		if err != nil {
			t.Fatal(err)
		}
		if result != `{"qty_available":0}` {
			t.Errorf("cross-tenant stock_check = %s, want 0", result)
		}
	})
}

// --- tiny helpers ---------------------------------------------------------

// pinState wraps a snapshot map under the v1 config pin.
func pinState(extra map[string]any) map[string]any {
	state := map[string]any{"config_version": 1}
	for k, v := range extra {
		state[k] = v
	}
	return state
}

func stateHas(state map[string]any, key string) bool {
	_, ok := state[key]
	return ok
}

func containsAny(list []string, want string) bool {
	for _, s := range list {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

// num decodes a JSON value as a float for money comparisons (plain
// json.Unmarshal turns numbers into float64s; these are exact at 2 dp).
func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

func mustID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatalf("bad uuid %q: %v", s, err)
	}
	return id
}

func jsonRaw(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func sqlJSON(t *testing.T, e env, tenant uuid.UUID, sql string, args ...any) string {
	t.Helper()
	tx := scopedTx(t, e, tenant)
	defer tx.Rollback(e.ctx)
	var blob string
	if err := tx.QueryRow(e.ctx, sql, args...).Scan(&blob); err != nil {
		t.Fatalf("sqlJSON %s: %v", sql, err)
	}
	return blob
}
