package console_test

// T10 console acceptance: the minimal order payment action confirms and
// rejects through the same staff.action event the simulator injects
// (asserted on the enqueued job's payload), and refuses without a session
// or without the CSRF headers. No consumer runs here — the orchestrator
// suite proves the handler side of the same event.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/console"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/storetest"
)

// seedChanA is tenant A's seeded mock channel account (catalog_seed.json).
var seedChanA = uuid.MustParse("a0000000-0000-4000-8000-000000000c01")

// eachOwnerI runs fn per owner model over the full-stack ienv harness.
func eachOwnerI(t *testing.T, fn func(t *testing.T, e *ienv)) {
	t.Helper()
	for _, owner := range storetest.Owners() {
		t.Run(string(owner), func(t *testing.T) {
			e, _, _ := newIEnv(t, owner, nil, false)
			fn(t, e)
		})
	}
}

// seedPendingOrder commits one awaiting_verification order with one
// pending verification for tenant (its seeded mock account must exist).
func seedPendingOrder(t *testing.T, e *ienv, tenant, channel uuid.UUID, suffix string) (convID, orderID, verID uuid.UUID) {
	t.Helper()
	err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
			return err
		}
		var cust uuid.UUID
		if err := tx.QueryRow(e.ctx, `INSERT INTO customers (tenant_id, channel_account_id, external_id)
			VALUES ($1, $2, $3) RETURNING id`, tenant, channel, "psid-pay-"+suffix).Scan(&cust); err != nil {
			return err
		}
		if err := tx.QueryRow(e.ctx, `INSERT INTO conversations (tenant_id, customer_id, state_name, state)
			VALUES ($1, $2, 'awaiting_verification', '{"config_version": 1}') RETURNING id`, tenant, cust).Scan(&convID); err != nil {
			return err
		}
		if err := tx.QueryRow(e.ctx, `INSERT INTO orders (tenant_id, order_no, customer_id, conversation_id,
			fulfillment_state, payment_state, payment_method, totals, address, phone, idempotency_key)
			VALUES ($1, $2, $3, $4, 'processing', 'awaiting_verification', 'bkash', '{}', '{}', '01712345678', $5)
			RETURNING id`, tenant, "ORD-PAY-"+suffix, cust, convID, "idem-pay-"+suffix).Scan(&orderID); err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `INSERT INTO payment_verifications (tenant_id, order_id, amount)
			VALUES ($1, $2, 1350) RETURNING id`, tenant, orderID).Scan(&verID)
	})
	if err != nil {
		t.Fatalf("seed pending order: %v", err)
	}
	return convID, orderID, verID
}

// staffJobs reads tenant's staff.action jobs' payloads (committed rows).
func staffJobs(t *testing.T, e *ienv, tenant uuid.UUID) []events.StaffAction {
	t.Helper()
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := store.WithTenant(e.ctx, tx, tenant); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(e.ctx, `SELECT payload FROM jobs WHERE tenant_id = $1 AND kind = $2 ORDER BY id`, tenant, events.TypeStaffAction)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []events.StaffAction
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		ev, err := events.Decode(raw)
		if err != nil {
			t.Fatalf("staff.action job payload does not decode: %v", err)
		}
		sa, err := ev.StaffAction()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, sa)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func paymentPath(tenant, order uuid.UUID) string {
	return "/api/tenants/" + tenant.String() + "/orders/" + order.String() + "/payment-action"
}

// postAction issues one bearer-authenticated JSON payment-action post and
// decodes the JSON reply.
func postAction(t *testing.T, e *ienv, tenant, order uuid.UUID, action string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"action": action})
	status, _, respBody := rawDo(t, &http.Client{Timeout: 10 * time.Second}, "POST", e.base+paymentPath(tenant, order),
		"application/json", map[string]string{"Authorization": "Bearer " + adminToken}, strings.NewReader(string(body)))
	var m map[string]any
	if err := json.Unmarshal([]byte(respBody), &m); err != nil {
		t.Fatalf("payment-action reply not JSON (%d): %s", status, respBody)
	}
	return status, m
}

// TestPaymentActionEmitsStaffAction: bearer confirm enqueues the §7.1
// staff.action for the pending verification; a second tap dedupes; the
// debug-pane form (session + CSRF) rejects through the same emit path and
// re-renders the debug fragment.
func TestPaymentActionEmitsStaffAction(t *testing.T) {
	eachOwnerI(t, func(t *testing.T, e *ienv) {
		_, orderID, verID := seedPendingOrder(t, e, tenantA, seedChanA, "api1")

		status, m := postAction(t, e, tenantA, orderID, "confirm")
		if status != http.StatusOK {
			t.Fatalf("bearer confirm: status %d (%v), want 200", status, m)
		}
		if m["ok"] != true || m["action"] != "confirm" || m["verification_id"] != verID.String() || m["duplicate"] != false {
			t.Errorf("confirm response = %v, want ok/confirm/%s/not-duplicate", m, verID)
		}
		jobs := staffJobs(t, e, tenantA)
		if len(jobs) != 1 || jobs[0].VerificationID != verID || jobs[0].Action != events.ActionConfirm || jobs[0].StaffRef != "admin-api" {
			t.Fatalf("staff.action jobs = %+v, want one confirm for %s by admin-api", jobs, verID)
		}

		// Second tap: deduped by staff:<verification_id>, still 200.
		status, m = postAction(t, e, tenantA, orderID, "confirm")
		if status != http.StatusOK || m["duplicate"] != true {
			t.Errorf("second tap = (%d, %v), want (200, duplicate=true)", status, m)
		}
		if jobs := staffJobs(t, e, tenantA); len(jobs) != 1 {
			t.Errorf("staff.action jobs after second tap = %d, want 1", len(jobs))
		}

		// The debug-pane form: session cookie + CSRF headers, form field
		// action=reject → the same emit (staff_ref names the session) and
		// the re-rendered debug fragment.
		conv2, order2, ver2 := seedPendingOrder(t, e, tenantA, seedChanA, "api2")
		plain := &http.Client{Timeout: 10 * time.Second}
		cookie := jsonLogin(t, plain, e.base, adminToken)
		headers := csrfHeaders(e.base)
		headers["Cookie"] = console.SessionCookie + "=" + cookie
		formPath := "/t/" + tenantA.String() + "/c/" + conv2.String() + "/orders/" + order2.String() + "/payment-action"
		status, _, respBody := rawDo(t, plain, "POST", e.base+formPath,
			"application/x-www-form-urlencoded", headers, strings.NewReader("action=reject"))
		if status != http.StatusOK {
			t.Fatalf("form reject: status %d (%s), want 200", status, respBody)
		}
		if !strings.Contains(respBody, "ORD-PAY-api2") {
			t.Errorf("form reject reply is not the debug fragment: %.200s", respBody)
		}
		jobs = staffJobs(t, e, tenantA)
		found := false
		for _, j := range jobs {
			if j.VerificationID == ver2 && j.Action == events.ActionReject && j.StaffRef == "console-session" {
				found = true
			}
		}
		if !found {
			t.Errorf("form reject staff.action for %s by console-session missing from %+v", ver2, jobs)
		}
	})
}

// TestPaymentActionRefusesWithoutSessionOrCSRF: no credentials → 401 and
// nothing enqueued; a session cookie without the CSRF headers → 403 and
// nothing enqueued; with them → 200.
func TestPaymentActionRefusesWithoutSessionOrCSRF(t *testing.T) {
	eachOwnerI(t, func(t *testing.T, e *ienv) {
		_, orderID, verID := seedPendingOrder(t, e, tenantA, seedChanA, "csrf1")
		path := e.base + paymentPath(tenantA, orderID)
		plain := &http.Client{Timeout: 10 * time.Second}

		// No auth at all.
		status, _, _ := rawDo(t, plain, "POST", path, "application/json", nil,
			strings.NewReader(`{"action":"confirm"}`))
		if status != http.StatusUnauthorized {
			t.Fatalf("unauthenticated: status %d, want 401", status)
		}
		if jobs := staffJobs(t, e, tenantA); len(jobs) != 0 {
			t.Fatalf("staff.action jobs after unauthenticated post = %d, want 0", len(jobs))
		}

		cookie := jsonLogin(t, plain, e.base, adminToken)

		// Session cookie, no CSRF headers (no HX-Request, no Origin).
		status, _, _ = rawDo(t, plain, "POST", path, "application/json",
			map[string]string{"Cookie": console.SessionCookie + "=" + cookie},
			strings.NewReader(`{"action":"confirm"}`))
		if status != http.StatusForbidden {
			t.Fatalf("session without CSRF: status %d, want 403", status)
		}
		if jobs := staffJobs(t, e, tenantA); len(jobs) != 0 {
			t.Fatalf("staff.action jobs after CSRF-less post = %d, want 0", len(jobs))
		}

		// Session cookie with the CSRF headers → through, staff_ref names
		// the session.
		headers := csrfHeaders(e.base)
		headers["Cookie"] = console.SessionCookie + "=" + cookie
		status, _, respBody := rawDo(t, plain, "POST", path, "application/json", headers,
			strings.NewReader(`{"action":"confirm"}`))
		if status != http.StatusOK {
			t.Fatalf("session with CSRF: status %d (%s), want 200", status, respBody)
		}
		jobs := staffJobs(t, e, tenantA)
		if len(jobs) != 1 || jobs[0].VerificationID != verID || jobs[0].StaffRef != "console-session" {
			t.Fatalf("staff.action jobs = %+v, want one confirm for %s by console-session", jobs, verID)
		}
	})
}

// TestPaymentActionPageBindsOrderToConv (review round 1): the page route
// must not act on an order that does not belong to the path conversation —
// convA paired with orderB (same tenant) is a 404 and enqueues nothing;
// the correct pairing works.
func TestPaymentActionPageBindsOrderToConv(t *testing.T) {
	eachOwnerI(t, func(t *testing.T, e *ienv) {
		conv1, _, _ := seedPendingOrder(t, e, tenantA, seedChanA, "bind1")
		conv2, order2, ver2 := seedPendingOrder(t, e, tenantA, seedChanA, "bind2")

		plain := &http.Client{Timeout: 10 * time.Second}
		cookie := jsonLogin(t, plain, e.base, adminToken)
		headers := csrfHeaders(e.base)
		headers["Cookie"] = console.SessionCookie + "=" + cookie

		mismatched := "/t/" + tenantA.String() + "/c/" + conv1.String() + "/orders/" + order2.String() + "/payment-action"
		status, _, respBody := rawDo(t, plain, "POST", e.base+mismatched,
			"application/x-www-form-urlencoded", headers, strings.NewReader("action=confirm"))
		if status != http.StatusNotFound {
			t.Fatalf("mismatched conv/order: status %d (%s), want 404", status, respBody)
		}
		if jobs := staffJobs(t, e, tenantA); len(jobs) != 0 {
			t.Fatalf("staff.action jobs after mismatched post = %d, want 0", len(jobs))
		}

		matched := "/t/" + tenantA.String() + "/c/" + conv2.String() + "/orders/" + order2.String() + "/payment-action"
		status, _, respBody = rawDo(t, plain, "POST", e.base+matched,
			"application/x-www-form-urlencoded", headers, strings.NewReader("action=confirm"))
		if status != http.StatusOK {
			t.Fatalf("matched conv/order: status %d (%s), want 200", status, respBody)
		}
		jobs := staffJobs(t, e, tenantA)
		if len(jobs) != 1 || jobs[0].VerificationID != ver2 || jobs[0].Action != events.ActionConfirm {
			t.Fatalf("staff.action jobs = %+v, want one confirm for %s", jobs, ver2)
		}
	})
}

// TestPaymentActionRefusals: unknown order 404, cross-tenant order 404,
// bad action 400, no pending verification 409 — none enqueues a job.
func TestPaymentActionRefusals(t *testing.T) {
	eachOwnerI(t, func(t *testing.T, e *ienv) {
		_, orderID, _ := seedPendingOrder(t, e, tenantA, seedChanA, "ref1")

		if status, _ := postAction(t, e, tenantA, uuid.New(), "confirm"); status != http.StatusNotFound {
			t.Errorf("unknown order: status %d, want 404", status)
		}
		if status, _ := postAction(t, e, tenantB, orderID, "confirm"); status != http.StatusNotFound {
			t.Errorf("cross-tenant order: status %d, want 404", status)
		}
		if status, _ := postAction(t, e, tenantA, orderID, "hold"); status != http.StatusBadRequest {
			t.Errorf("bad action: status %d, want 400", status)
		}

		// Decide the verification in the DB (as the consumer would), then
		// the action has nothing pending to decide.
		if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
			if err := store.WithTenant(e.ctx, tx, tenantA); err != nil {
				return err
			}
			_, err := tx.Exec(e.ctx, `UPDATE payment_verifications SET status = 'confirmed' WHERE tenant_id = $1 AND order_id = $2`, tenantA, orderID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if status, _ := postAction(t, e, tenantA, orderID, "confirm"); status != http.StatusConflict {
			t.Errorf("no pending verification: status %d, want 409", status)
		}
		if jobs := staffJobs(t, e, tenantA); len(jobs) != 0 {
			t.Errorf("staff.action jobs after refusals = %d, want 0", len(jobs))
		}
	})
}
