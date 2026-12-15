package orchestrator_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	fake "github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers/fake"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	o "github.com/wari-sul/orphis-agent-v2-backend/internal/orchestrator"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// Flow A/B end-to-end (T9, BUILD-PLAN §8): the seeded Flash Sale Panjabi and
// its variants (catalog_seed.json, tenant A).
const (
	skuBlueM     = "PJB-BLU-M"
	variantBlueM = "a0000000-0000-4000-8000-000000000e01" // stock 20, sale 1290
	skuBlueL     = "PJB-BLU-L"
	variantBlueL = "a0000000-0000-4000-8000-000000000e02" // stock 15
	skuTee       = "TEE-BLK-M"
	variantTee   = "a0000000-0000-4000-8000-000000000e03" // stock 40
)

// flowHarness keeps the seeded catalog + queue env and one handler; every
// send() enqueues one message and drains it alone (each message is its own
// batch — the scripted steps stay in per-message order).
type flowHarness struct {
	t *testing.T
	e env
	c *queue.Consumer
	h *o.Handler

	tenant  uuid.UUID
	account uuid.UUID
	psid    string
}

func newFlowHarness(t *testing.T, e env, tenant, account uuid.UUID, psid string) *flowHarness {
	t.Helper()
	d := o.NewDebouncer(redisFor(t), 10*time.Millisecond, nil)
	c, err := queue.NewConsumer(e.pool, queue.Config{Worker: "t9-flow", BatchSize: 1, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	h := o.NewHandler(d, quiet, nil)
	h.Pool = e.pool // the flow turn (not the legacy skeleton) is under test
	return &flowHarness{
		t: t, e: e, tenant: tenant, account: account, psid: psid,
		c: c,
		h: h,
	}
}

// send enqueues one inbound message (its own event id + dedupe key) with the
// scripted provider's steps for exactly this message's turn.
func (fh *flowHarness) send(text string, steps ...fake.Step) {
	fh.t.Helper()
	fh.sendAs(fh.tenant, fh.account, text, steps...)
}

func (fh *flowHarness) sendAs(tenant, account uuid.UUID, text string, steps ...fake.Step) {
	fh.t.Helper()
	fh.h.TurnRunner = scriptedRunner(steps...)
	mid := "mid-" + uuid.NewString()
	enqueueEvent(fh.t, fh.e, tenant, flowEventRaw(fh.t, account, tenant, fh.psid, mid, text), events.MessageInKey("mock", account, mid))
}

// drain drains every pending message.in job of the harness's tenant.
func (fh *flowHarness) drain() {
	fh.t.Helper()
	drain(fh.t, fh.e, fh.c, fh.h.HandleMessageIn, fh.tenant)
}

// flowEventRaw builds one message.in event with the given text (the shared
// newEvent helper fixes the text; Flow A/B tests need real customer text to
// drive the classifier).
func flowEventRaw(t *testing.T, channel, tenant uuid.UUID, psid, messageID, text string) json.RawMessage {
	t.Helper()
	ev, err := events.New(events.TypeMessageIn, tenant, channel, events.MessageInKey("mock", channel, messageID), time.Now(),
		events.MessageIn{ConversationRef: "psid:" + psid, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := events.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// execTenant commits one tenant-scoped write (test arrangement).
func execTenant(t *testing.T, e env, tenant uuid.UUID, sql string, args ...any) {
	t.Helper()
	if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// --- small SQL readers (each on its own rolled-back scoped tx) ---

func stateOf(t *testing.T, e env, tenant, conv uuid.UUID) (string, string) {
	t.Helper()
	var stateName, state string
	queryTenantRow(t, e, tenant,
		`SELECT state_name, state::text FROM conversations WHERE tenant_id = $1 AND id = $2`,
		[]any{tenant, conv}, &stateName, &state)
	return stateName, state
}

// countRows counts rows under the tenant scope (tenant is always arg $1).
func countRows(t *testing.T, e env, tenant uuid.UUID, sql string, args ...any) int {
	t.Helper()
	var n int
	queryTenantRow(t, e, tenant, sql, append([]any{tenant}, args...), &n)
	return n
}

// stockOf reads one variant's stock level.
func stockOf(t *testing.T, e env, tenant uuid.UUID, variant string) int {
	t.Helper()
	var qty int
	queryTenantRow(t, e, tenant,
		`SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2::uuid`,
		[]any{tenant, variant}, &qty)
	return qty
}

// latestTurn reads the reply/states/provider/inbound batch of the
// conversation's newest agent_turns row.
func latestTurn(t *testing.T, e env, tenant, conv uuid.UUID) (reply, stateBefore, stateAfter, provider string, inIDs int) {
	t.Helper()
	queryTenantRow(t, e, tenant, `
		SELECT reply_text, state_before, state_after, provider, cardinality(in_message_ids)
		FROM agent_turns WHERE tenant_id = $1 AND conversation_id = $2
		ORDER BY created_at DESC, id DESC LIMIT 1`, []any{tenant, conv},
		&reply, &stateBefore, &stateAfter, &provider, &inIDs)
	return
}

// countConversations counts the customer's conversations by psid.
func countConversations(t *testing.T, e env, tenant, account uuid.UUID, psid string) int {
	t.Helper()
	return countRows(t, e, tenant,
		`SELECT count(*) FROM conversations c
		 JOIN customers cu ON cu.tenant_id = c.tenant_id AND cu.id = c.customer_id
		 WHERE c.tenant_id = $1 AND cu.channel_account_id = $2 AND cu.external_id = $3`, account, psid)
}

// convIDsOf reads the customer's conversation ids in creation order.
func convIDsOf(t *testing.T, e env, tenant, account uuid.UUID, psid string) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	tx := scopedTx(t, e, tenant)
	rows, err := tx.Query(e.ctx, `
		SELECT c.id FROM conversations c
		JOIN customers cu ON cu.tenant_id = c.tenant_id AND cu.id = c.customer_id
		WHERE c.tenant_id = $1 AND cu.channel_account_id = $2 AND cu.external_id = $3
		ORDER BY c.created_at, c.id`, tenant, account, psid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// --- Flow A: scripted COD purchase end to end ---

// flowAPurchaseOn walks ONE customer through inquiry → variant → stock →
// checkout on an existing harness (reused by Flow B and the injected-failure
// test): four scripted messages, ending at checkout_collect. The affirm step
// belongs to its own branch (the deterministic commit tests).
func flowAPurchaseOn(fh *flowHarness, method string) {
	t := fh.t
	e := fh.e
	psid := fh.psid

	// 1. inquiry greets (new → greeting).
	fh.send("panjabi ache?", fake.Step{Reply: "Assalamu Alaikum! Panjabi ache, ki jante chan?"})
	fh.drain()
	if _, state, _ := convByPsid(t, e, tenantA, chanA, psid); state != o.StateGreeting {
		t.Fatalf("after inquiry = %s, want greeting", state)
	}

	// 2. the SKU answers the variant question (greeting → product_lookup →
	// variant_select in ONE turn: catalog_lookup found + the message naming
	// the SKU).
	fh.send(skuBlueM+" take kinbo",
		fake.Step{Tool: "catalog_lookup", Args: map[string]any{"query_type": "sku", "sku": skuBlueM}},
		fake.Step{Reply: fmt.Sprintf("%s 1290 takay, blue M — nil karid", skuBlueM)},
	)
	fh.drain()
	if _, state, _ := convByPsid(t, e, tenantA, chanA, psid); state != o.StateVariantSelect {
		t.Fatalf("after SKU = %s, want variant_select", state)
	}

	// 3. stock check: variant_select → availability (qty > 0).
	fh.send("stock ache?",
		fake.Step{Tool: "stock_check", Args: map[string]any{"variant_id": variantBlueM}},
		fake.Step{Reply: "20 ta ache."},
	)
	fh.drain()
	if _, state, _ := convByPsid(t, e, tenantA, chanA, psid); state != o.StateAvailability {
		t.Fatalf("after stock = %s, want availability", state)
	}

	// 4. the fields: availability → checkout_collect (quote + contact).
	fh.send("Ami Rimon, 01712345678, Dhanmondi 32, Dhaka. "+method+" e nibo.",
		fake.Step{Tool: "checkout_collect", Args: map[string]any{
			"name": "Rimon", "phone": "01712345678", "address": "Dhanmondi 32, Dhaka",
			"qty": 1, "payment_method": method,
		}},
		fake.Step{Reply: "Total 1350 takay."},
	)
	fh.drain()
	if _, state, _ := convByPsid(t, e, tenantA, chanA, psid); state != o.StateCheckoutCollect {
		t.Fatalf("after fields = %s, want checkout_collect", state)
	}
}

// flowAPurchase is flowAPurchaseOn plus the affirm-commit step: the
// deterministic commit routes prepay:none → confirmed and prepay →
// awaiting_verification, and the sale is one order.
func flowAPurchase(t *testing.T, e env, method string) uuid.UUID {
	t.Helper()
	fh := newFlowHarness(t, e, tenantA, chanA, "psid-flow-"+uuid.NewString())
	psid := fh.psid

	flowAPurchaseOn(fh, method)
	fh.send("confirm koren")
	fh.drain()

	convID, state, version := convByPsid(t, e, tenantA, chanA, psid)
	want := o.StateConfirmed
	if method != "cod" {
		want = o.StateAwaitingVerification
	}
	if state != want || version == 0 {
		t.Fatalf("after affirm = (%s, version %d), want (%s, moved)", state, version, want)
	}
	return convID
}

// TestFlowCheckoutGateBlocksQuestionsAndRefusals: at checkout_collect with a
// stored quote, a question or a (glued) refusal is NOT a confirmation. The
// turn goes to the LLM: no order, no stock decrement, no order_commit call,
// the state stays put. A clean "confirm koren" afterwards still commits once.
func TestFlowCheckoutGateBlocksQuestionsAndRefusals(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-gate-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "cod")
		stockBefore := stockOf(t, e, tenantA, variantBlueM)

		for _, text := range []string{
			"total koto hobe?",
			"confirm korbona",
			"ok lagbe nai",
			"kalke confirm korbo",
			"ok wait",
		} {
			fh.send(text, fake.Step{Reply: "Total 1350 takay. Confirm korben?"})
			fh.drain()

			convID, state, _ := convByPsid(t, e, tenantA, chanA, psid)
			if state != o.StateCheckoutCollect {
				t.Fatalf("after %q = %s, want still checkout_collect", text, state)
			}
			if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`); n != 0 {
				t.Fatalf("after %q: orders = %d, want 0", text, n)
			}
			if got := stockOf(t, e, tenantA, variantBlueM); got != stockBefore {
				t.Fatalf("after %q: stock = %d, want untouched %d", text, got, stockBefore)
			}
			if n := countRows(t, e, tenantA,
				`SELECT count(*) FROM agent_turns WHERE tenant_id = $1 AND tool_calls::text LIKE $2`, "%order_commit%"); n != 0 {
				t.Fatalf("after %q: %d agent_turns carry an order_commit call, want 0", text, n)
			}
			if _, _, _, provider, _ := latestTurn(t, e, tenantA, convID); provider == "orchestrator" {
				t.Fatalf("after %q the turn was decided in code (provider %q), want the LLM turn", text, provider)
			}
		}

		// The positive control: a clean confirmation commits exactly once.
		fh.send("confirm koren")
		fh.drain()
		convID, state, _ := convByPsid(t, e, tenantA, chanA, psid)
		if state != o.StateConfirmed {
			t.Fatalf("after confirm koren = %s, want confirmed", state)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1 AND conversation_id = $2`, convID); n != 1 {
			t.Errorf("orders after confirm koren = %d, want 1", n)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != stockBefore-1 {
			t.Errorf("stock after confirm koren = %d, want %d", got, stockBefore-1)
		}
	})
}

func TestFlowACODEndToEnd(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID := flowAPurchase(t, e, "cod")

		// Exactly one order, priced from the pinned config's rule set.
		var (
			orderNo     string
			fulfillment string
			payment     string
			phone       string
			total       float64
		)
		queryTenantRow(t, e, tenantA, `
			SELECT order_no, fulfillment_state, payment_state, phone, (totals->>'total')::float8
			FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			[]any{tenantA, convID}, &orderNo, &fulfillment, &payment, &phone, &total)
		if !strings.HasPrefix(orderNo, "ORD-") {
			t.Errorf("order_no = %q, want ORD-…", orderNo)
		}
		if fulfillment != "processing" || payment != "awaiting_payment" {
			t.Errorf("order = (%s, %s), want COD's (processing, awaiting_payment)", fulfillment, payment)
		}
		if phone != "01712345678" || total == 0 {
			t.Errorf("phone %q, total %v", phone, total)
		}
		if n := stockOf(t, e, tenantA, variantBlueM); n != 19 {
			t.Errorf("stock after commit = %d, want exactly one decrement (19)", n)
		}

		// The outcome bundle: 5 agent_turns (one per message), the confirm
		// turn deterministic with the receipt in the reply, both message
		// directions persisted, and every answered turn's batch recorded.
		if n := countTurnRows(t, e, tenantA, convID); n != 5 {
			t.Errorf("agent_turns = %d, want 5", n)
		}
		reply, before, after, provider, inIDs := latestTurn(t, e, tenantA, convID)
		if provider != "orchestrator" || !strings.Contains(reply, orderNo) || !strings.Contains(reply, "confirm") {
			t.Errorf("confirm turn = (%s, %q, %s→%s), want orchestrator receipt naming order %s", provider, reply, before, after, orderNo)
		}
		if before != string(o.StateCheckoutCollect) || after != string(o.StateConfirmed) {
			t.Errorf("confirm turn states = %s→%s", before, after)
		}
		if inIDs < 1 {
			t.Errorf("confirm turn in_message_ids = %d, want its inbound batch", inIDs)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'in'`); n != 5 {
			t.Errorf("inbound messages = %d, want 5", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'out'`); n != 5 {
			t.Errorf("outbound messages = %d, want 5 (one reply per turn)", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'message.out'`); n != 5 {
			t.Errorf("message.out jobs = %d, want 5", n)
		}
	})
}

func TestFlowAPrepayRouteVerification(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID := flowAPurchase(t, e, "bkash") // tenant A: bkash prepay=full

		var (
			payment string
			paym    string
		)
		queryTenantRow(t, e, tenantA, `
			SELECT payment_state, payment_method FROM orders
			WHERE tenant_id = $1 AND conversation_id = $2`,
			[]any{tenantA, convID}, &payment, &paym)
		if payment != "awaiting_verification" {
			t.Errorf("prepay order payment_state = %s, want awaiting_verification", payment)
		}
		if paym != "bkash" {
			t.Errorf("payment_method = %s, want bkash", paym)
		}
		if n := stockOf(t, e, tenantA, variantBlueM); n != 19 {
			t.Errorf("stock after commit = %d, want 19", n)
		}
	})
}

// TestFlowBStatusReadOnly: the customer's newest order is reported read-only
// — a message after the terminal state opens a NEW conversation, the reply
// carries the order's facts, and the machine never moves on an inquiry.
func TestFlowBStatusReadOnly(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-flowb-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		// A completed COD sale sets the stage (the Flow B customer).
		flowAPurchaseOn(fh, "cod")
		fh.send("confirm koren")
		fh.drain()

		first := convIDsOf(t, e, tenantA, chanA, psid)
		if len(first) != 1 || first[0] == uuid.Nil {
			t.Fatalf("after Flow A = %v, want one conversation", first)
		}
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateConfirmed {
			t.Fatalf("after Flow A the conversation = %s, want confirmed", st)
		}

		// The status inquiry after the terminal state: a FRESH conversation
		// (Flow B), greeted and answered deterministically.
		fh.send("amar order ta kothay?")
		fh.drain()
		ids := convIDsOf(t, e, tenantA, chanA, psid)
		if len(ids) != 2 || ids[1] == uuid.Nil {
			t.Fatalf("after the inquiry = %v, want a new (second) Flow B conversation", ids)
		}
		bState, _ := stateOf(t, e, tenantA, ids[1])
		if bState != string(o.StateGreeting) {
			t.Errorf("Flow B conversation state = %s, want greeting (greeted + answered)", bState)
		}
		reply, before, after, provider, _ := latestTurn(t, e, tenantA, ids[1])
		var orderNo string
		queryTenantRow(t, e, tenantA, `SELECT order_no FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			[]any{tenantA, first[0]}, &orderNo)
		if provider != "orchestrator" || before != string(o.StateNew) || after != string(o.StateGreeting) {
			t.Errorf("status turn = (%s, %s→%s), want orchestrator new→greeting", provider, before, after)
		}
		for _, want := range []string{orderNo, "processing", "awaiting_payment", "1350.00"} {
			if !strings.Contains(reply, want) {
				t.Errorf("status reply %q misses %q", reply, want)
			}
		}
		// Read-only: the order is unchanged and the new conversation has no
		// order of its own.
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`); n != 1 {
			t.Errorf("orders = %d, want still exactly 1", n)
		}
	})
}

// TestSoldOutWaitlistFlow: a zero-stock check lands the machine in sold_out;
// the next message joins the waitlist, the one after closes the offer, and
// the following inquiry opens a fresh conversation.
func TestSoldOutWaitlistFlow(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Arrangement: stock the test can actually sell out (seeded stocks
		// are deep) — the state-machine branch under test is the machine's,
		// not stock discipline. Committed, or the flow below re-reads 40.
		execTenant(t, e, tenantA,
			`UPDATE stock_levels SET qty = 0 WHERE tenant_id = $1 AND variant_id = $2::uuid`,
			tenantA, variantTee)

		psid := "psid-sold-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)

		fh.send("t-shirt ache?", fake.Step{Reply: "TEE ache."})
		fh.drain()
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateGreeting {
			t.Fatalf("after inquiry = %s, want greeting", st)
		}

		fh.send(skuTee+" take din",
			fake.Step{Tool: "catalog_lookup", Args: map[string]any{"query_type": "sku", "sku": skuTee}},
			fake.Step{Reply: "450 takay."},
		)
		fh.drain()
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateVariantSelect {
			t.Fatalf("after SKU = %s, want variant_select", st)
		}

		fh.send("stock?",
			fake.Step{Tool: "stock_check", Args: map[string]any{"variant_id": variantTee}},
			fake.Step{Reply: "0 ta ache."},
		)
		fh.drain()
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateSoldOut {
			t.Fatalf("after stock 0 = %s, want sold_out", st)
		}

		// Any next message joins the waitlist (deterministic, no script).
		fh.send("ar kono option ache?")
		fh.drain()
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateWaitlistOffer {
			t.Fatalf("after waitlist ask = %s, want waitlist_offer", st)
		}

		// The offer expires through a message (the documented message-driven
		// close): waitlist_offer → closed_soldout.
		fh.send("ok")
		fh.drain()
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateClosedSoldout {
			t.Fatalf("after the closing message = %s, want closed_soldout", st)
		}

		// And a fresh inquiry afterward opens a new conversation with no
		// order ever written.
		fh.send("ekhon panjabi ache?", fake.Step{Reply: "Hae."})
		fh.drain()
		if n := countConversations(t, e, tenantA, chanA, psid); n != 2 {
			t.Errorf("conversations after terminal = %d, want 2", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`); n != 0 {
			t.Errorf("orders = %d, want 0", n)
		}
	})
}

// TestSoldOutAtConfirm: the last piece sells to someone else between the quote
// and the customer's "confirm". The customer is told, nothing is ordered and
// the conversation stays at checkout, so a later confirm works once stock is
// back.
func TestSoldOutAtConfirm(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-late-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "cod")
		setStock := func(qty int) {
			execTenant(t, e, tenantA,
				`UPDATE stock_levels SET qty = $3 WHERE tenant_id = $1 AND variant_id = $2::uuid`,
				tenantA, variantBlueM, qty)
		}

		setStock(0)
		fh.send("confirm koren")
		fh.drain()
		convID, state, _ := convByPsid(t, e, tenantA, chanA, psid)
		if state != o.StateCheckoutCollect {
			t.Fatalf("after the sold-out confirm = %s, want still checkout_collect", state)
		}
		reply, before, after, provider, _ := latestTurn(t, e, tenantA, convID)
		if provider != "orchestrator" || before != string(o.StateCheckoutCollect) || after != before {
			t.Errorf("sold-out turn = (%s, %s→%s), want orchestrator staying at checkout_collect", provider, before, after)
		}
		if !strings.Contains(reply, "sesh hoye geche") {
			t.Errorf("reply = %q, want the sold-out message", reply)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE $3`, convID, "%sesh hoye geche%"); n != 1 {
			t.Errorf("sold-out message sent %d times, want 1", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`); n != 0 {
			t.Errorf("orders = %d, want 0", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND reason = 'sell'`); n != 0 {
			t.Errorf("sell movements = %d, want 0", n)
		}

		setStock(1)
		fh.send("confirm koren")
		fh.drain()
		if _, state, _ := convByPsid(t, e, tenantA, chanA, psid); state != o.StateConfirmed {
			t.Fatalf("confirm after the restock = %s, want confirmed", state)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`); n != 1 {
			t.Errorf("orders after the restock = %d, want 1", n)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != 0 {
			t.Errorf("stock after the restock sale = %d, want 0", got)
		}
	})
}

// TestInjectedFailureBeforeCommitIsExactlyOnce (acceptance): a failure
// injected before the outcome commit leaves no transition, turn row, outbound
// message or message.out job — and the retried turn completes with exactly
// one order (the tool-committed effect replayed idempotently).
func TestInjectedFailureBeforeCommitIsExactlyOnce(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-fail-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "cod")
		stockBefore := stockOf(t, e, tenantA, variantBlueM)
		if stockBefore != 20 {
			t.Fatalf("arranged stock = %d, want the seeded 20", stockBefore)
		}

		// Inject and run the confirm turn exactly once: the order_commit
		// micro-transaction commits, the outcome's commit is injected away.
		fh.h.FailBeforeCommit = errors.New("t9: injected before the outcome commit")
		fh.send("confirm koren")
		// The fresh batch registration always waits out its whole debounce
		// window, so the first pass only snoozes the job; the batch turns on
		// the pass after the window — exactly one processed attempt, injected.
		for i := 0; i < 2; i++ {
			ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
			if _, err := fh.c.RunOnce(ctx, events.TypeMessageIn, fh.h.HandleMessageIn); err != nil {
				cancel()
				t.Fatalf("RunOnce (injected): %v", err)
			}
			cancel()
			time.Sleep(20 * time.Millisecond)
		}

		// Nothing survived the rollback except the tool-committed order.
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM orders WHERE tenant_id = $1`); n != 1 {
			t.Fatalf("orders after the injected failure = %d, want exactly the tool-committed 1", n)
		}
		convID, state, _ := convByPsid(t, e, tenantA, chanA, psid)
		if state != o.StateCheckoutCollect {
			t.Errorf("after the injected failure = %s, want the pre-commit checkout_collect", state)
		}
		if n := countTurnRows(t, e, tenantA, convID); n != 4 {
			t.Errorf("agent_turns after the failure = %d, want 4 (the confirm turn rolled back)", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'out'`); n != 4 {
			t.Errorf("outbound rows after the failure = %d, want 4", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'message.out'`); n != 4 {
			t.Errorf("message.out jobs after the failure = %d, want 4", n)
		}

		// The retry: the hook off, the order replays idempotently (the
		// consumer's default backoff sets the job's run_at; drain waits past
		// it and the stock decrements exactly once across both runs).
		fh.h.FailBeforeCommit = nil
		fh.drain()
		var (
			payment string
			orderNo string
		)
		queryTenantRow(t, e, tenantA, `
			SELECT order_no, payment_state FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			[]any{tenantA, convID}, &orderNo, &payment)
		if _, stateAfter, _ := convByPsid(t, e, tenantA, chanA, psid); stateAfter != o.StateConfirmed {
			t.Errorf("after retry = %s, want confirmed", stateAfter)
		}
		if payment != "awaiting_payment" {
			t.Errorf("retry payment_state = %s, want awaiting_payment (COD)", payment)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != stockBefore-1 {
			t.Errorf("stock after retry = %d, want exactly one decrement (%d)", got, stockBefore-1)
		}
	})
}

// TestHandoverQuietWindowRule (§7.4 acceptance): a keyword escalates; inbound
// within quiet_minutes is recorded without an agent reply; past the window
// (injected clock) the next message opens a fresh conversation.
func TestHandoverQuietWindowRule(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-hand-" + uuid.NewString()
		clock := newFakeClock()
		d := o.NewDebouncer(redisFor(t), 10*time.Millisecond, clock)
		h := o.NewHandler(d, quiet, nil)
		h.Pool = e.pool
		c := consumer(t, e, 1)
		send := func(text string, steps ...fake.Step) {
			h.TurnRunner = scriptedRunner(steps...)
			mid := "mid-" + uuid.NewString()
			enqueueEvent(t, e, tenantA, flowEventRaw(t, chanA, tenantA, psid, mid, text), events.MessageInKey("mock", chanA, mid))
			// A fresh registration always waits out its whole debounce window
			// against the INJECTED clock — a frozen clock never lets its own
			// registration expire. Advance one window per pass so the
			// re-claimed job proceeds.
			deadline := time.Now().Add(15 * time.Second)
			for {
				clock.Advance(10 * time.Millisecond)
				ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
				if _, err := c.RunOnce(ctx, events.TypeMessageIn, h.HandleMessageIn); err != nil {
					cancel()
					t.Fatalf("RunOnce: %v", err)
				}
				cancel()
				var pending int
				queryTenantRow(t, e, tenantA,
					`SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = $2 AND status <> 'done'`,
					[]any{tenantA, events.TypeMessageIn}, &pending)
				if pending == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("send: the message.in job did not finish")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}

		// The keyword (state 'new'): deterministic escalate + handover.message.
		send("human er sathe kotha bolte chay")
		convID, state, _ := convByPsid(t, e, tenantA, chanA, psid)
		if state != o.StateEscalated {
			t.Fatalf("keyword message = %s, want escalated", state)
		}
		reply, before, after, provider, _ := latestTurn(t, e, tenantA, convID)
		if provider != "orchestrator" || before != string(o.StateNew) || after != string(o.StateEscalated) {
			t.Errorf("handover turn = (%s, %s→%s), want orchestrator new→escalated", provider, before, after)
		}
		// Seeded tenant A handover.message names the manager.
		if !strings.Contains(reply, "manager") {
			t.Errorf("handover reply = %q, want the seeded handover.message", reply)
		}
		_, escState := stateOf(t, e, tenantA, convID)
		var st map[string]any
		if err := json.Unmarshal([]byte(escState), &st); err != nil {
			t.Fatalf("state not JSON: %v", err)
		}
		if _, ok := st["escalated_at"]; !ok {
			t.Error("escalated_at missing from the escalated state")
		}

		// Inside quiet_minutes: recorded, no reply, no new turn row.
		turns := countTurnRows(t, e, tenantA, convID)
		outs := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'out' AND conversation_id = $2`, convID)
		send("achcha, damta boler jonno wait kortam")
		if n := countTurnRows(t, e, tenantA, convID); n != turns {
			t.Errorf("quiet-window turn rows = %d, want %d (no turn ran)", n, turns)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'out' AND conversation_id = $2`, convID); n != outs {
			t.Errorf("quiet-window outbound = %d, want %d (no reply)", n, outs)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'in' AND conversation_id = $2`, convID); n != 2 {
			t.Errorf("quiet-window inbound = %d, want 2 (the message was recorded)", n)
		}
		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateEscalated {
			t.Errorf("quiet-window state = %s, want escalated untouched", st)
		}

		// Past the window (injected clock): a fresh conversation.
		clock.Advance(61 * time.Minute)
		send("ki khawy?", fake.Step{Reply: "Assalamu Alaikum!"})
		if n := countConversations(t, e, tenantA, chanA, psid); n != 2 {
			t.Errorf("conversations past the quiet window = %d, want 2 (a fresh Flow B one)", n)
		}
	})
}

// TestEscalateToolHandsOver: the model calls the escalate tool (no keyword in
// the message). The real machine applier moves the conversation once, keeps
// its state, and the quiet window holds for the next message. A second call in
// the same turn finds it already escalated: still ok, no second move.
func TestEscalateToolHandsOver(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-esc-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "cod")
		convID, _, versionBefore := convByPsid(t, e, tenantA, chanA, psid)

		escalate := fake.Step{Tool: "escalate", Args: map[string]any{"reason": "complaint", "summary": "torn panjabi"}}
		start := time.Now().Truncate(time.Second)
		fh.send("ager panjabi ta chera chilo", escalate, escalate, fake.Step{Reply: "Amader team apnar sathe kotha bolbe."})
		fh.drain()

		_, state, version := convByPsid(t, e, tenantA, chanA, psid)
		if state != o.StateEscalated || version != versionBefore+1 {
			t.Fatalf("after escalate = (%s, version %d), want (escalated, %d)", state, version, versionBefore+1)
		}
		reply, before, after, provider, _ := latestTurn(t, e, tenantA, convID)
		if provider == "orchestrator" || before != string(o.StateCheckoutCollect) || after != string(o.StateEscalated) {
			t.Errorf("escalate turn = (%s, %s→%s), want the model's checkout_collect→escalated", provider, before, after)
		}
		if reply != "Amader team apnar sathe kotha bolbe." {
			t.Errorf("reply = %q, want the model's own", reply)
		}
		if n := countRows(t, e, tenantA, `
			SELECT count(*) FROM agent_turns, jsonb_path_query(tool_calls, '$[*]') c
			WHERE tenant_id = $1 AND c->>'name' = 'escalate' AND c->>'result' = '{"ok":true}'`); n != 2 {
			t.Errorf("escalate calls answered ok = %d, want both", n)
		}
		_, blob := stateOf(t, e, tenantA, convID)
		var st struct {
			EscalatedAt time.Time      `json:"escalated_at"`
			Quote       map[string]any `json:"quote"`
		}
		if err := json.Unmarshal([]byte(blob), &st); err != nil {
			t.Fatalf("state: %v", err)
		}
		if st.EscalatedAt.Before(start) || st.EscalatedAt.After(time.Now()) {
			t.Errorf("escalated_at = %s, want the time of this turn", st.EscalatedAt)
		}
		if st.Quote == nil {
			t.Error("escalating dropped the quote: the person taking over needs it")
		}

		turns := countTurnRows(t, e, tenantA, convID)
		fh.send("hello?")
		fh.drain()
		if n := countTurnRows(t, e, tenantA, convID); n != turns {
			t.Errorf("turns inside the quiet window = %d, want %d (the agent stays quiet)", n, turns)
		}
		if n := countConversations(t, e, tenantA, chanA, psid); n != 1 {
			t.Errorf("conversations = %d, want 1 (the message joins the escalated one)", n)
		}
	})
}

// TestTenantIsolationScenario (acceptance): tenant B's customer asking
// tenant A's SKU gets not-found and nothing of A's state; the direct RLS
// smoke fails closed; a cross-tenant order_commit is refused.
func TestTenantIsolationScenario(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// Tenant A's order exists for the scenario: a completed COD sale.
		flowAPurchase(t, e, "cod")

		// B asks for A's SKU: catalog_lookup is tenant-scoped — not found, no
		// snapshot, no order status ride-along.
		psidB := "psid-iso-b-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantB, chanB, psidB)
		fh.send("PJB-BLU-M ace naki?",
			fake.Step{Tool: "catalog_lookup", Args: map[string]any{"query_type": "sku", "sku": skuBlueM}},
			fake.Step{Reply: "Ei product ta nei."},
		)
		fh.drain()
		convB, stateB, _ := convByPsid(t, e, tenantB, chanB, psidB)
		if stateB != o.StateGreeting {
			t.Fatalf("B's inquiry = %s, want greeting", stateB)
		}
		_, stB := stateOf(t, e, tenantB, convB)
		var sb map[string]any
		if err := json.Unmarshal([]byte(stB), &sb); err != nil {
			t.Fatalf("state not JSON: %v", err)
		}
		if _, ok := sb["price_snapshot"]; ok {
			t.Error("tenant B's state carries a snapshot for tenant A's SKU")
		}
		reply, _, _, _, _ := latestTurn(t, e, tenantB, convB)
		if strings.Contains(reply, "1290") {
			t.Errorf("A's sale price leaked into B's reply: %q", reply)
		}

		// The direct RLS smoke: scoped to B, A's variant id reads nothing.
		var n int
		queryTenantRow(t, e, tenantB,
			`SELECT count(*) FROM variants WHERE tenant_id = $1 AND id = $2::uuid`,
			[]any{tenantB, variantBlueM}, &n)
		if n != 0 {
			t.Errorf("tenant B saw tenant A's variant (%d rows) — RLS failed closed", n)
		}

		// B's order status: no order of B's exists — asked for the number.
		fh.send("amar order er khobor")
		fh.drain()
		reply, _, _, _, _ = latestTurn(t, e, tenantB, convB)
		if !strings.Contains(reply, "order number") {
			t.Errorf("B's status reply = %q, want the no-order ask", reply)
		}

		// And a direct, tenant B-scoped order_commit naming A's variant id is
		// refused (the variant must exist in THIS tenant).
		if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantB); err != nil {
				return err
			}
			_, err := tools.NewRegistry().Execute(e.ctx, tx, tenantB, convB, tools.ToolOrderCommit, []byte(fmt.Sprintf(
				`{"conversation_id":%q,"variant_id":%q,"qty":1,`+
					`"contact":{"name":"B","phone":"01712345678","address":"Dhaka"},"payment_method":"bkash"}`,
				convB, variantBlueM)))
			if err == nil {
				return errors.New("orchestrator: cross-tenant order_commit succeeded — isolation broken")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// TestTranscriptJSONLWritten: one best-effort line per turn, valid JSON, the
// move and the ids recorded (transcript under a test temp dir).
func TestTranscriptJSONLWritten(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		dir := t.TempDir()
		psid := "psid-tsc-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		fh.h.TranscriptDir = dir
		fh.send("panjabi ache?", fake.Step{Reply: "Assalamu Alaikum! Panjabi ache."})
		fh.drain()
		convID, _, _ := convByPsid(t, e, tenantA, chanA, psid)

		f, err := os.Open(filepath.Join(dir, convID.String()+".jsonl"))
		if err != nil {
			t.Fatalf("transcript file: %v", err)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		var lines []map[string]any
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("transcript line not JSON: %v (%q)", err, sc.Text())
			}
			lines = append(lines, m)
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan transcript: %v", err)
		}
		if len(lines) != 1 {
			t.Fatalf("transcript lines = %d, want 1", len(lines))
		}
		line := lines[0]
		for _, key := range []string{"conversation_id", "tenant_id", "turn", "state_before", "state_after", "inbound_text", "reply_text", "tool_calls", "created_at"} {
			if _, ok := line[key]; !ok {
				t.Errorf("transcript line misses %q", key)
			}
		}
		if got, ok := line["state_after"].(string); !ok || got != string(o.StateGreeting) {
			t.Errorf("transcript state_after = %v, want greeting", line["state_after"])
		}
		if inbound, _ := line["inbound_text"].(string); inbound != "panjabi ache?" {
			t.Errorf("transcript inbound_text = %v", line["inbound_text"])
		}
		if id, _ := line["conversation_id"].(string); id != convID.String() {
			t.Errorf("transcript conversation_id = %v", line["conversation_id"])
		}
	})
}

// TestOutboundRepliesCarryNoEmDash: the COD confirmation is a scripted reply
// built in code ("... confirm hoyeche — mote ..."), never the runner's text.
// persistOutbound normalises it, so neither the stored messages row nor the
// enqueued message.out payload carries U+2014, and the text reads cleanly.
func TestOutboundRepliesCarryNoEmDash(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		convID := flowAPurchase(t, e, "cod")
		var orderNo string
		queryTenantRow(t, e, tenantA, `SELECT order_no FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			[]any{tenantA, convID}, &orderNo)

		// No outbound row or job of the whole conversation may keep one.
		const dash = "\u2014"
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'out' AND text LIKE '%'||chr(8212)||'%'`); n != 0 {
			t.Errorf("%d outbound messages rows carry an em dash", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'message.out' AND payload::text LIKE '%'||chr(8212)||'%'`); n != 0 {
			t.Errorf("%d message.out job payloads carry an em dash", n)
		}

		want := fmt.Sprintf("Dhonnobad! Order %s confirm hoyeche, mote ", orderNo)
		var rowText string
		queryTenantRow(t, e, tenantA, `
			SELECT text FROM messages
			WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE $3
			ORDER BY created_at DESC LIMIT 1`, []any{tenantA, convID, want + "%"}, &rowText)
		if !strings.HasPrefix(rowText, want) || !strings.HasSuffix(rowText, " BDT cash on delivery.") || strings.Contains(rowText, dash) {
			t.Errorf("confirmation messages row = %q, want %q... BDT cash on delivery.", rowText, want)
		}
		var jobText string
		queryTenantRow(t, e, tenantA, `
			SELECT payload->'payload'->>'text' FROM jobs
			WHERE tenant_id = $1 AND kind = 'message.out' AND payload->'payload'->>'text' LIKE $2
			ORDER BY id DESC LIMIT 1`, []any{tenantA, want + "%"}, &jobText)
		if jobText != rowText {
			t.Errorf("message.out text = %q, want the stored row's %q", jobText, rowText)
		}
	})
}
