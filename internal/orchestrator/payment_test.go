package orchestrator_test

// T10 acceptance (BUILD-PLAN §8 card T10): the verification opens against
// the committed order on the prepay route (never on plain COD), the expiry
// job rides with it, staff.action confirm resumes the conversation,
// reject/expiry release the committed stock exactly once, a duplicate
// txn_id is rejected, and closed-window sends arm pending_news that the
// next inbound message delivers.

import (
	"context"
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
)

// drainKind claims kind until a pass claims nothing (future-dated jobs of
// the kind simply never claim, so they do not block the loop).
func drainKind(t *testing.T, e env, c *queue.Consumer, h queue.Handler, kind string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		n, err := c.RunOnce(ctx, kind, h)
		cancel()
		if err != nil {
			t.Fatalf("RunOnce(%s): %v", kind, err)
		}
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("drainKind(%s): jobs kept claiming", kind)
}

// enqueueStaff mimics the simulator/console: one staff.action event
// enqueued in a tenant-scoped transaction. Reports whether the job was
// inserted (false = the §7.1 dedupe key already stood).
func enqueueStaff(t *testing.T, e env, tenant, verID uuid.UUID, action string, at time.Time) bool {
	t.Helper()
	ev, err := events.New(events.TypeStaffAction, tenant, uuid.Nil, events.StaffActionKey(verID), at,
		events.StaffAction{Action: action, VerificationID: verID, StaffRef: "t10-test"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := events.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	var inserted bool
	if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
			return err
		}
		var err error
		_, inserted, err = queue.Enqueue(e.ctx, tx, tenant, events.TypeStaffAction, raw, events.StaffActionKey(verID), time.Time{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return inserted
}

// callStaffDirect runs the staff.action handler once in its own committed
// transaction (the replay probe: the queue dedupe alone must not be the
// only guard).
func callStaffDirect(t *testing.T, fh *flowHarness, tenant, verID uuid.UUID, action string) {
	t.Helper()
	ev, err := events.New(events.TypeStaffAction, tenant, uuid.Nil, events.StaffActionKey(verID), time.Now(),
		events.StaffAction{Action: action, VerificationID: verID, StaffRef: "t10-test"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := events.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(fh.e.ctx, fh.e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(fh.e.ctx, tx, tenant); err != nil {
			return err
		}
		return fh.h.HandleStaffAction(fh.e.ctx, tx, queue.Job{Kind: events.TypeStaffAction, TenantID: tenant, Payload: raw})
	}); err != nil {
		t.Fatalf("direct staff.action: %v", err)
	}
}

// verificationOf reads the conversation's verification row.
func verificationOf(t *testing.T, e env, tenant, conv uuid.UUID) (verID uuid.UUID, status string, txn *string, amount float64) {
	t.Helper()
	var txnStr *string
	queryTenantRow(t, e, tenant, `
		SELECT pv.id, pv.status, pv.txn_id, pv.amount::float8
		FROM payment_verifications pv
		JOIN orders ord ON ord.tenant_id = pv.tenant_id AND ord.id = pv.order_id
		WHERE pv.tenant_id = $1 AND ord.conversation_id = $2
		ORDER BY pv.created_at DESC LIMIT 1`, []any{tenant, conv}, &verID, &status, &txnStr, &amount)
	return verID, status, txnStr, amount
}

// orderStatesOf reads (payment_state, fulfillment_state, order_no).
func orderStatesOf(t *testing.T, e env, tenant, conv uuid.UUID) (string, string, string) {
	t.Helper()
	var ps, fs, no string
	queryTenantRow(t, e, tenant, `
		SELECT payment_state, fulfillment_state, order_no FROM orders
		WHERE tenant_id = $1 AND conversation_id = $2`, []any{tenant, conv}, &ps, &fs, &no)
	return ps, fs, no
}

// TestPrepayOpensVerificationAndExpiryJob: the bkash route opens one
// pending verification (amount = the full prepay total) plus one expiry
// job ~30 min out; plain COD opens neither and never expires.
func TestPrepayOpensVerificationAndExpiryJob(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		before := time.Now()
		convID := flowAPurchase(t, e, "bkash")
		after := time.Now()

		verID, status, txn, amount := verificationOf(t, e, tenantA, convID)
		if verID == uuid.Nil || status != "pending" || txn != nil {
			t.Fatalf("verification = (%s, %s, %v), want a pending row without a txn yet", verID, status, txn)
		}
		if amount != 1350 {
			t.Errorf("verification amount = %v, want the full prepay total 1350", amount)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'order.followup'`); n != 0 {
			t.Errorf("order.followup jobs = %d, want 0 (T10 removed the producer)", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = $2`, o.KindPaymentExpire); n != 1 {
			t.Fatalf("expiry jobs = %d, want exactly 1", n)
		}
		var runAt time.Time
		queryTenantRow(t, e, tenantA,
			`SELECT run_at FROM jobs WHERE tenant_id = $1 AND kind = $2`, []any{tenantA, o.KindPaymentExpire}, &runAt)
		if runAt.Before(before.Add(29*time.Minute)) || runAt.After(after.Add(31*time.Minute)) {
			t.Errorf("expiry run_at = %s, want ~30m after the verification opened (window %s..%s)", runAt, before.Add(30*time.Minute), after.Add(30*time.Minute))
		}

		// Plain COD: no verification, no expiry — COD orders never expire.
		codConv := flowAPurchase(t, e, "cod")
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM payment_verifications pv JOIN orders ord ON ord.tenant_id = pv.tenant_id AND ord.id = pv.order_id
			 WHERE pv.tenant_id = $1 AND ord.conversation_id = $2`, codConv); n != 0 {
			t.Errorf("COD verifications = %d, want 0", n)
		}
		if n := countRows(t, e, tenantA, `SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = $2`, o.KindPaymentExpire); n != 1 {
			t.Errorf("expiry jobs after COD = %d, want still 1 (bkash only)", n)
		}
	})
}

// TestTxnSubmissionAndDuplicateRejected: the customer's message while
// awaiting_verification records the txn id on the pending verification;
// the same id on another verification is rejected by the tenant-scoped
// uniqueness, and a recorded id never changes.
func TestTxnSubmissionAndDuplicateRejected(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid1 := "psid-txn1-" + uuid.NewString()
		fh1 := newFlowHarness(t, e, tenantA, chanA, psid1)
		flowAPurchaseOn(fh1, "bkash")
		fh1.send("confirm koren")
		fh1.drain()
		conv1 := convIDsOf(t, e, tenantA, chanA, psid1)[0]

		fh1.send("TXN-ABC123")
		fh1.drain()
		_, status, txn, _ := verificationOf(t, e, tenantA, conv1)
		if status != "pending" || txn == nil || *txn != "TXN-ABC123" {
			t.Fatalf("after txn send = (%s, %v), want pending with TXN-ABC123 recorded", status, txn)
		}
		reply, _, _, _, _ := latestTurn(t, e, tenantA, conv1)
		if !strings.Contains(reply, "record hoyeche") {
			t.Errorf("txn reply = %q, want the recorded reply", reply)
		}

		// A different id on the same verification never replaces the first.
		fh1.send("TXN-OTHER999")
		fh1.drain()
		_, _, txn2, _ := verificationOf(t, e, tenantA, conv1)
		if txn2 == nil || *txn2 != "TXN-ABC123" {
			t.Errorf("txn after a second send = %v, want the first id kept", txn2)
		}

		// The same txn id on a SECOND customer's verification: rejected.
		psid2 := "psid-txn2-" + uuid.NewString()
		fh2 := newFlowHarness(t, e, tenantA, chanA, psid2)
		flowAPurchaseOn(fh2, "bkash")
		fh2.send("confirm koren")
		fh2.drain()
		conv2 := convIDsOf(t, e, tenantA, chanA, psid2)[0]

		fh2.send("TXN-ABC123")
		fh2.drain()
		_, _, txn3, _ := verificationOf(t, e, tenantA, conv2)
		if txn3 != nil {
			t.Errorf("duplicate txn recorded as %v, want rejected (NULL)", *txn3)
		}
		reply, _, _, _, _ = latestTurn(t, e, tenantA, conv2)
		if !strings.Contains(reply, "agei bebohar") {
			t.Errorf("duplicate reply = %q, want the duplicate rejection", reply)
		}
	})
}

// TestStaffConfirmResumesConversation: a staff.action confirm moves the
// order to payment_confirmed, resumes the conversation to confirmed and
// tells the customer; the committed stock stays committed. Enqueue
// dedupe and a direct handler replay both change nothing.
func TestStaffConfirmResumesConversation(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-confirm-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "bkash")
		fh.send("confirm koren")
		fh.drain()
		convID := convIDsOf(t, e, tenantA, chanA, psid)[0]
		verID, _, _, _ := verificationOf(t, e, tenantA, convID)
		_, _, orderNo := orderStatesOf(t, e, tenantA, convID)
		outBefore := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE $3`,
			convID, "%"+orderNo+"%")

		if !enqueueStaff(t, e, tenantA, verID, events.ActionConfirm, time.Now()) {
			t.Fatal("first staff.action enqueue was deduplicated away")
		}
		if enqueueStaff(t, e, tenantA, verID, events.ActionConfirm, time.Now()) {
			t.Error("second staff.action enqueue inserted — dedupe staff:<verification_id> broken")
		}
		drainKind(t, e, fh.c, fh.h.HandleStaffAction, events.TypeStaffAction)

		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateConfirmed {
			t.Fatalf("after confirm = %s, want confirmed (resumed)", st)
		}
		if ps, fs, _ := orderStatesOf(t, e, tenantA, convID); ps != "payment_confirmed" || fs != "processing" {
			t.Errorf("order = (%s, %s), want (payment_confirmed, processing)", ps, fs)
		}
		if _, status, _, _ := verificationOf(t, e, tenantA, convID); status != "confirmed" {
			t.Errorf("verification = %s, want confirmed", status)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != 19 {
			t.Errorf("stock after confirm = %d, want 19 (still committed)", got)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE $3`,
			convID, "%"+orderNo+"%"); n != outBefore+1 {
			t.Errorf("customer confirm messages = %d, want %d (one new)", n, outBefore+1)
		}

		// Replay at the handler level: nothing moves twice.
		callStaffDirect(t, fh, tenantA, verID, events.ActionConfirm)
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE $3`,
			convID, "%"+orderNo+"%"); n != outBefore+1 {
			t.Errorf("outbound after replay = %d, want %d (no second send)", n, outBefore+1)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != 19 {
			t.Errorf("stock after replay = %d, want 19", got)
		}
	})
}

// TestStaffRejectReleasesStock: reject fails the order, closes the
// conversation and puts the committed qty back on the shelf (ledger row
// beside it); a handler replay releases nothing twice.
func TestStaffRejectReleasesStock(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-reject-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "bkash")
		fh.send("confirm koren")
		fh.drain()
		convID := convIDsOf(t, e, tenantA, chanA, psid)[0]
		verID, _, _, _ := verificationOf(t, e, tenantA, convID)
		if got := stockOf(t, e, tenantA, variantBlueM); got != 19 {
			t.Fatalf("stock before reject = %d, want 19", got)
		}

		if !enqueueStaff(t, e, tenantA, verID, events.ActionReject, time.Now()) {
			t.Fatal("reject enqueue deduplicated away")
		}
		drainKind(t, e, fh.c, fh.h.HandleStaffAction, events.TypeStaffAction)

		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid); st != o.StateClosedTimeout {
			t.Fatalf("after reject = %s, want closed_timeout", st)
		}
		if ps, fs, _ := orderStatesOf(t, e, tenantA, convID); ps != "failed" || fs != "cancelled" {
			t.Errorf("order = (%s, %s), want (failed, cancelled)", ps, fs)
		}
		if _, status, _, _ := verificationOf(t, e, tenantA, convID); status != "rejected" {
			t.Errorf("verification = %s, want rejected", status)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != 20 {
			t.Errorf("stock after reject = %d, want 20 (released)", got)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND reason = 'payment_release' AND delta = 1`); n != 1 {
			t.Errorf("release movements = %d, want 1", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE '%cancel%'`, convID); n != 1 {
			t.Errorf("customer reject messages = %d, want 1", n)
		}

		callStaffDirect(t, fh, tenantA, verID, events.ActionReject)
		if got := stockOf(t, e, tenantA, variantBlueM); got != 20 {
			t.Errorf("stock after reject replay = %d, want 20 (released once)", got)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND reason = 'payment_release'`); n != 1 {
			t.Errorf("release movements after replay = %d, want 1", n)
		}
	})
}

// TestVerificationExpiry: the expiry job releases stock exactly like a
// reject — and is a no-op once staff already confirmed.
func TestVerificationExpiry(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		forceExpiry := func() {
			execTenant(t, e, tenantA,
				`UPDATE jobs SET run_at = now() - interval '1 second' WHERE tenant_id = $1 AND kind = $2 AND status = 'queued'`,
				tenantA, o.KindPaymentExpire)
		}

		// Expire a pending verification: released, order failed, closed.
		psid1 := "psid-expire1-" + uuid.NewString()
		fh1 := newFlowHarness(t, e, tenantA, chanA, psid1)
		flowAPurchaseOn(fh1, "bkash")
		fh1.send("confirm koren")
		fh1.drain()
		conv1 := convIDsOf(t, e, tenantA, chanA, psid1)[0]
		forceExpiry()
		drainKind(t, e, fh1.c, fh1.h.HandlePaymentExpire, o.KindPaymentExpire)

		if _, st, _ := convByPsid(t, e, tenantA, chanA, psid1); st != o.StateClosedTimeout {
			t.Fatalf("after expiry = %s, want closed_timeout", st)
		}
		if ps, _, _ := orderStatesOf(t, e, tenantA, conv1); ps != "failed" {
			t.Errorf("expired order payment_state = %s, want failed", ps)
		}
		if _, status, _, _ := verificationOf(t, e, tenantA, conv1); status != "rejected" {
			t.Errorf("expired verification = %s, want rejected", status)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != 20 {
			t.Errorf("stock after expiry = %d, want 20 (released)", got)
		}

		// Confirm first, then let the expiry fire: nothing moves.
		psid2 := "psid-expire2-" + uuid.NewString()
		fh2 := newFlowHarness(t, e, tenantA, chanA, psid2)
		flowAPurchaseOn(fh2, "bkash")
		fh2.send("confirm koren")
		fh2.drain()
		conv2 := convIDsOf(t, e, tenantA, chanA, psid2)[0]
		verID, _, _, _ := verificationOf(t, e, tenantA, conv2)
		if !enqueueStaff(t, e, tenantA, verID, events.ActionConfirm, time.Now()) {
			t.Fatal("confirm enqueue deduplicated away")
		}
		drainKind(t, e, fh2.c, fh2.h.HandleStaffAction, events.TypeStaffAction)
		forceExpiry()
		drainKind(t, e, fh2.c, fh2.h.HandlePaymentExpire, o.KindPaymentExpire)

		if ps, _, _ := orderStatesOf(t, e, tenantA, conv2); ps != "payment_confirmed" {
			t.Errorf("confirmed-then-expired order = %s, want payment_confirmed (late expiry is a no-op)", ps)
		}
		if got := stockOf(t, e, tenantA, variantBlueM); got != 19 {
			t.Errorf("stock after late expiry = %d, want 19 (sale stands)", got)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM stock_movements WHERE tenant_id = $1 AND reason = 'payment_release'`); n != 1 {
			t.Errorf("release movements = %d, want exactly the first expiry's 1", n)
		}
	})
}

// TestClosedWindowConfirmArmsPendingNews: a confirm landing after the
// customer's window closed is not sent — it arms pending_news, and the
// customer's next inbound message (a fresh conversation after the
// terminal confirmed state) delivers it.
func TestClosedWindowConfirmArmsPendingNews(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-arm-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		flowAPurchaseOn(fh, "bkash")
		fh.send("confirm koren")
		fh.drain()
		convID := convIDsOf(t, e, tenantA, chanA, psid)[0]
		verID, _, _, _ := verificationOf(t, e, tenantA, convID)
		_, _, orderNo := orderStatesOf(t, e, tenantA, convID)

		// The tap lands 25 h after the customer's last inbound: closed.
		late := time.Now().Add(25 * time.Hour)
		if !enqueueStaff(t, e, tenantA, verID, events.ActionConfirm, late) {
			t.Fatal("confirm enqueue deduplicated away")
		}
		drainKind(t, e, fh.c, fh.h.HandleStaffAction, events.TypeStaffAction)

		// Commerce moved; the customer message did not send — it armed.
		if ps, _, _ := orderStatesOf(t, e, tenantA, convID); ps != "payment_confirmed" {
			t.Fatalf("order = %s, want payment_confirmed even when the send arms", ps)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND direction = 'out' AND text LIKE '%Payment confirm%'`); n != 0 {
			t.Errorf("confirm messages sent while closed = %d, want 0", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM pending_news WHERE tenant_id = $1 AND kind = 'payment_confirmed' AND status = 'armed' AND payload->>'text' LIKE $2`,
			"%"+orderNo+"%"); n != 1 {
			t.Fatalf("armed pending_news = %d, want 1 naming the order", n)
		}

		// The next inbound message delivers it (on the new conversation
		// Flow B opens after the terminal confirmed state).
		fh.send("ki khobor?", fake.Step{Reply: "Assalamu Alaikum!"})
		fh.drain()
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM pending_news WHERE tenant_id = $1 AND kind = 'payment_confirmed' AND status = 'delivered'`); n != 1 {
			t.Fatalf("delivered pending_news = %d, want 1", n)
		}
		ids := convIDsOf(t, e, tenantA, chanA, psid)
		if len(ids) != 2 {
			t.Fatalf("conversations = %d, want 2 (the delivery rides the new conversation)", len(ids))
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE '%Payment confirm%'`,
			ids[1]); n != 1 {
			t.Errorf("delivered confirm messages on the new conversation = %d, want 1", n)
		}
	})
}

// lastInboundOf reads the conversation's newest inbound arrival (the
// messaging-window anchor the staff.send checks).
func lastInboundOf(t *testing.T, e env, tenant, conv uuid.UUID) time.Time {
	t.Helper()
	var at time.Time
	queryTenantRow(t, e, tenant,
		`SELECT max(created_at) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'in'`,
		[]any{tenant, conv}, &at)
	return at
}

// TestStaffActionWindowEvaluatedAtExecution (review round 1): the window
// is judged when core EXECUTES the staff.action job, not when staff
// tapped. Tapped at 23h59 (in-window) but consumed at 24h01 (queue lag /
// restart): the confirm must arm pending_news, not send past the window.
// The in-window control (executed at the tap time) still sends.
func TestStaffActionWindowEvaluatedAtExecution(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		// purchaseAwaiting runs one bkash purchase to awaiting_verification
		// on its own harness and returns the pieces the cases need.
		purchaseAwaiting := func(psid string) (*flowHarness, uuid.UUID, uuid.UUID, string) {
			fh := newFlowHarness(t, e, tenantA, chanA, psid)
			flowAPurchaseOn(fh, "bkash")
			fh.send("confirm koren")
			fh.drain()
			convID := convIDsOf(t, e, tenantA, chanA, psid)[0]
			verID, _, _, _ := verificationOf(t, e, tenantA, convID)
			_, _, orderNo := orderStatesOf(t, e, tenantA, convID)
			return fh, convID, verID, orderNo
		}
		confirmSent := func(conv uuid.UUID, orderNo string) int {
			return countRows(t, e, tenantA,
				`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE $3`,
				conv, "%Payment confirm%")
		}

		// Control: tapped 23h59 after the last inbound, executed then
		// (real clock at drain) — inside the window, so it sends.
		fh1, conv1, ver1, _ := purchaseAwaiting("psid-lagctl-" + uuid.NewString())
		last1 := lastInboundOf(t, e, tenantA, conv1)
		if !enqueueStaff(t, e, tenantA, ver1, events.ActionConfirm, last1.Add(23*time.Hour+59*time.Minute)) {
			t.Fatal("control confirm enqueue deduplicated away")
		}
		drainKind(t, e, fh1.c, fh1.h.HandleStaffAction, events.TypeStaffAction)
		if n := confirmSent(conv1, ""); n != 1 {
			t.Fatalf("in-window confirm messages = %d, want 1 (sent)", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM pending_news WHERE tenant_id = $1 AND kind = 'payment_confirmed' AND status = 'armed'`); n != 0 {
			t.Fatalf("armed news after the in-window control = %d, want 0", n)
		}

		// Queue lag: tapped 23h59, executed 24h01 (fake clock) — closed at
		// execution, so it arms instead of sending.
		fh2, conv2, ver2, orderNo2 := purchaseAwaiting("psid-lag-" + uuid.NewString())
		last2 := lastInboundOf(t, e, tenantA, conv2)
		if !enqueueStaff(t, e, tenantA, ver2, events.ActionConfirm, last2.Add(23*time.Hour+59*time.Minute)) {
			t.Fatal("lag confirm enqueue deduplicated away")
		}
		clock := newFakeClock()
		clock.Set(last2.Add(24*time.Hour + time.Minute))
		fh2.h.Debouncer = o.NewDebouncer(redisFor(t), 10*time.Millisecond, clock)
		drainKind(t, e, fh2.c, fh2.h.HandleStaffAction, events.TypeStaffAction)

		if ps, _, _ := orderStatesOf(t, e, tenantA, conv2); ps != "payment_confirmed" {
			t.Fatalf("lagged order = %s, want payment_confirmed (commerce still decides)", ps)
		}
		if n := confirmSent(conv2, orderNo2); n != 0 {
			t.Errorf("lagged confirm messages sent past the window = %d, want 0", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM pending_news WHERE tenant_id = $1 AND kind = 'payment_confirmed' AND status = 'armed' AND payload->>'text' LIKE $2`,
			"%"+orderNo2+"%"); n != 1 {
			t.Errorf("armed news after lagged execution = %d, want 1", n)
		}
	})
}

// TestClosedWindowTurnReplyArmsPendingNews: a turn reply whose inbound
// arrived over a window ago is not sent (no row, no job) — it arms
// pending_news instead; the turn row still records the reply.
func TestClosedWindowTurnReplyArmsPendingNews(t *testing.T) {
	eachOwner(t, func(t *testing.T, e env) {
		psid := "psid-closed-" + uuid.NewString()
		fh := newFlowHarness(t, e, tenantA, chanA, psid)
		fh.h.TurnRunner = scriptedRunner(fake.Step{Reply: "Assalamu Alaikum! Panjabi ache."})

		old := time.Now().Add(-25 * time.Hour)
		ev, err := events.New(events.TypeMessageIn, tenantA, chanA,
			events.MessageInKey("mock", chanA, "mid-"+uuid.NewString()), old,
			events.MessageIn{ConversationRef: "psid:" + psid, Text: "panjabi ache?"})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := events.Encode(ev)
		if err != nil {
			t.Fatal(err)
		}
		enqueueEvent(t, e, tenantA, raw, ev.DedupeKey)
		fh.drain()

		convID, st, _ := convByPsid(t, e, tenantA, chanA, psid)
		if st != o.StateGreeting {
			t.Fatalf("state = %s, want greeting (the turn still ran)", st)
		}
		reply, _, _, _, _ := latestTurn(t, e, tenantA, convID)
		if reply != "Assalamu Alaikum! Panjabi ache." {
			t.Errorf("turn reply = %q, want the scripted reply recorded", reply)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out'`, convID); n != 0 {
			t.Errorf("outbound rows = %d, want 0 (closed window arms instead of sending)", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM jobs WHERE tenant_id = $1 AND kind = 'message.out' AND payload->'payload'->>'text' LIKE '%Panjabi ache%'`); n != 0 {
			t.Errorf("message.out jobs for the reply = %d, want 0", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM pending_news WHERE tenant_id = $1 AND kind = 'reply' AND status = 'armed' AND payload->>'text' LIKE '%Panjabi ache%'`); n != 1 {
			t.Fatalf("armed reply news = %d, want 1", n)
		}

		// The customer's next (in-window) message delivers it.
		fh.send("dhonnobad", fake.Step{Reply: "Apnakeo dhonnobad."})
		fh.drain()
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM pending_news WHERE tenant_id = $1 AND kind = 'reply' AND status = 'delivered'`); n != 1 {
			t.Fatalf("delivered reply news = %d, want 1", n)
		}
		if n := countRows(t, e, tenantA,
			`SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out' AND text LIKE '%Panjabi ache%'`, convID); n != 1 {
			t.Errorf("delivered reply messages = %d, want 1", n)
		}
	})
}
