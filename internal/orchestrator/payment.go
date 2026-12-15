package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// Payment verification decisions (T10): a staff.action event (§7.1 — the
// simulator injects it, the console's minimal order action emits the same
// event) confirms or rejects a payment_verifications row; the payment
// expiry job (enqueued when the conversation enters awaiting_verification,
// run_at = now + the handler's payment TTL) rejects on timeout. All three
// ride the one fenced path below: the first decision wins, a replay is a
// no-op, and the customer hears the outcome over the messaging window —
// sent now when open, armed as pending_news when closed (§4.8).

// KindPaymentExpire is the queue kind of the verification expiry job. Its
// payload is plain JSON {verification_id, order_id} (an internal job like
// the removed order.followup, not a §7.1 event).
const KindPaymentExpire = "payment.expire"

// paymentExpirePayload is KindPaymentExpire's job payload.
type paymentExpirePayload struct {
	VerificationID string `json:"verification_id"`
	OrderID        string `json:"order_id"`
}

// verificationDecision is one outcome applied to a pending verification.
type verificationDecision string

const (
	decisionConfirm verificationDecision = "confirm"
	decisionReject  verificationDecision = "reject"
	decisionExpire  verificationDecision = "expire"
)

// HandleStaffAction processes one staff.action job (§7.1 payload
// {action, verification_id, staff_ref}; dedupe staff:<verification_id> —
// the first tap wins, a later tap for the same verification never reaches
// a consumer because the enqueue dedupes). It runs in the queue's
// tenant-scoped transaction for the job's tenant; the event's tenant must
// name the same tenant.
func (h *Handler) HandleStaffAction(ctx context.Context, tx pgx.Tx, job queue.Job) error {
	ev, err := events.Decode(job.Payload)
	if err != nil {
		return fmt.Errorf("orchestrator: staff.action decode: %w", err)
	}
	if ev.Type != events.TypeStaffAction {
		return fmt.Errorf("orchestrator: staff.action handler got %s event", ev.Type)
	}
	if ev.TenantID != job.TenantID {
		return fmt.Errorf("orchestrator: staff.action tenant %s does not match its job tenant %s", ev.TenantID, job.TenantID)
	}
	sa, err := ev.StaffAction()
	if err != nil {
		return fmt.Errorf("orchestrator: staff.action payload: %w", err)
	}
	decision := decisionReject
	if sa.Action == events.ActionConfirm {
		decision = decisionConfirm
	}
	// Send-time enforcement uses execution time, never only the tap time:
	// a confirm tapped inside the window (23h59) but consumed after it
	// closed (24h01, queue lag/restart) must arm pending_news, not send
	// past the window. max() keeps future-dated test/simulator events
	// (received_at ahead of the processing clock) behaving as stamped.
	at := ev.ReceivedAt
	if now := h.Debouncer.Clock.Now(); now.After(at) {
		at = now
	}
	return h.applyVerificationDecision(ctx, tx, ev.TenantID, sa.VerificationID, decision, at)
}

// HandlePaymentExpire processes one payment.expire job: the verification
// it names is rejected by timeout (stock released, order failed) — unless
// staff already decided it, in which case the late job is a no-op.
func (h *Handler) HandlePaymentExpire(ctx context.Context, tx pgx.Tx, job queue.Job) error {
	var p paymentExpirePayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return fmt.Errorf("orchestrator: payment.expire payload unreadable: %w", err)
	}
	verID, err := uuid.Parse(p.VerificationID)
	if err != nil || verID == uuid.Nil {
		return fmt.Errorf("orchestrator: payment.expire without a verification_id")
	}
	return h.applyVerificationDecision(ctx, tx, job.TenantID, verID, decisionExpire, h.Debouncer.Clock.Now())
}

// applyVerificationDecision decides one pending verification exactly once:
// flip the verification, move the order's payment track, release the
// committed stock to the waitlist (§8.2 — the qty goes back on the shelf
// for the next buyer; the released conversation itself closes), move the
// conversation when it is still awaiting_verification, and tell the
// customer (or arm pending_news when the window is closed).
//
// Fences, outermost first: a non-pending verification is a replay (the
// first decision stands, nothing moves twice); the conversation's
// advisory lock serializes against its message turns (a busy lock snoozes
// the job uncounted); the status flips name status='pending'; the order
// move names payment_state='awaiting_verification'. The transaction
// commits all of it or none — a crash mid-decision retries cleanly.
func (h *Handler) applyVerificationDecision(ctx context.Context, tx pgx.Tx, tenant, verID uuid.UUID, decision verificationDecision, at time.Time) error {
	q := db.New(tx)
	ver, err := q.GetVerificationByID(ctx, db.GetVerificationByIDParams{TenantID: tenant, ID: verID})
	if errors.Is(err, pgx.ErrNoRows) {
		// A decision job for a verification that does not exist in this
		// tenant: retrying cannot fix it, but the queue's one outcome
		// rule counts it and dead-letters — loud, never silent.
		return fmt.Errorf("orchestrator: verification %s not found in tenant %s", verID, tenant)
	}
	if err != nil {
		return fmt.Errorf("orchestrator: load verification: %w", err)
	}
	if ver.Status != "pending" {
		return nil // replay: the first tap already decided this verification
	}
	ord, err := q.GetOrderForVerification(ctx, db.GetOrderForVerificationParams{TenantID: tenant, ID: ver.OrderID})
	if err != nil {
		return fmt.Errorf("orchestrator: load verification order: %w", err)
	}
	if !ord.ConversationID.Valid {
		return fmt.Errorf("orchestrator: order %s has no conversation to resume", ord.ID)
	}
	convID := ord.ConversationID.UUID

	acquired, err := TryLock(ctx, tx, convID)
	if err != nil {
		return err
	}
	if !acquired {
		return queue.Snooze(LockRetryDelay)
	}
	conv, err := LoadForUpdate(ctx, tx, tenant, convID)
	if err != nil {
		return fmt.Errorf("orchestrator: load verification conversation: %w", err)
	}

	// The decision flip: exactly one racer (staff tap vs expiry) takes it.
	var flipped int64
	if decision == decisionConfirm {
		flipped, err = q.ConfirmVerification(ctx, db.ConfirmVerificationParams{TenantID: tenant, ID: verID})
	} else {
		flipped, err = q.RejectVerification(ctx, db.RejectVerificationParams{TenantID: tenant, ID: verID})
	}
	if err != nil {
		return fmt.Errorf("orchestrator: decide verification: %w", err)
	}
	if flipped != 1 {
		return nil // decided by the other racer while we waited on the lock
	}

	// The order's payment track. Confirm keeps fulfillment where it is;
	// reject/expiry fail the payment and cancel fulfillment (CONCEPT
	// Flow A step 7: "the order fails").
	paymentState, fulfillmentState := "payment_confirmed", ord.FulfillmentState
	if decision != decisionConfirm {
		paymentState, fulfillmentState = "failed", "cancelled"
	}
	n, err := q.SetOrderStates(ctx, db.SetOrderStatesParams{
		TenantID: tenant, ID: ord.ID,
		PaymentState: paymentState, FulfillmentState: fulfillmentState,
		PaymentState_2: "awaiting_verification",
	})
	if err != nil {
		return fmt.Errorf("orchestrator: move order payment state: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("orchestrator: order %s is not awaiting_verification (fence matched %d rows)", ord.ID, n)
	}

	if decision != decisionConfirm {
		// Release the committed stock to the waitlist: qty back on the
		// shelf plus the ledger row that keeps the movement sum honest.
		// The waitlist itself lives in conversations.state (§6);
		// released stock is what its offers can sell again.
		items, err := q.ListOrderItemsByOrder(ctx, db.ListOrderItemsByOrderParams{TenantID: tenant, OrderID: ord.ID})
		if err != nil {
			return fmt.Errorf("orchestrator: list order items for release: %w", err)
		}
		for _, item := range items {
			released, err := q.ReleaseStock(ctx, db.ReleaseStockParams{TenantID: tenant, VariantID: item.VariantID, Qty: item.Qty})
			if err != nil {
				return fmt.Errorf("orchestrator: release stock: %w", err)
			}
			if released != 1 {
				return fmt.Errorf("orchestrator: stock row for variant %s missing on release", item.VariantID)
			}
			if err := q.InsertStockMovement(ctx, db.InsertStockMovementParams{
				TenantID: tenant, VariantID: item.VariantID, Delta: item.Qty,
				Reason: "payment_release",
				RefID:  uuid.NullUUID{UUID: ord.ID, Valid: true},
			}); err != nil {
				return fmt.Errorf("orchestrator: insert release movement: %w", err)
			}
		}
	}

	// Resume (or close) the conversation — only while it still waits for
	// this decision. A conversation that moved on meanwhile (handover
	// escalated it, say) keeps its state: the order decision above is the
	// commerce truth and stands either way.
	if conv.StateName == StateAwaitingVerification {
		var evnt Event = EventPaymentRejected
		if decision == decisionConfirm {
			evnt = EventPaymentConfirmed
		}
		to, err := Apply(conv.StateName, evnt)
		if err != nil {
			return fmt.Errorf("orchestrator: apply verification decision: %w", err)
		}
		if err := Save(ctx, tx, tenant, convID, to, conv.State, conv.Version, at); err != nil {
			return fmt.Errorf("orchestrator: save verification decision: %w", err)
		}
	}

	// Tell the customer — over the window, or armed when it is closed.
	ident, err := q.GetCustomerIdentity(ctx, db.GetCustomerIdentityParams{TenantID: tenant, ID: ord.CustomerID})
	if err != nil {
		return fmt.Errorf("orchestrator: load customer identity: %w", err)
	}
	var text, kind string
	switch decision {
	case decisionConfirm:
		text, kind = fmt.Sprintf("Payment confirm hoyeche! Order %s confirmed.", ord.OrderNo), "payment_confirmed"
	case decisionExpire:
		text, kind = fmt.Sprintf("Payment er somoy shesh hoye geche. Order %s cancel hoyeche.", ord.OrderNo), "payment_expired"
	default:
		text, kind = fmt.Sprintf("Dukkhito, payment confirm kora jayni. Order %s cancel hoyeche.", ord.OrderNo), "payment_rejected"
	}
	if _, _, err := h.dispatchOutbound(ctx, tx, outboundParams{
		tenant: tenant, channelAccount: ident.ChannelAccountID,
		convID: convID, customerID: ord.CustomerID,
		convRef: "psid:" + ident.ExternalID, text: text, kind: kind, now: at,
	}); err != nil {
		return err
	}
	return nil
}

// numForAmount encodes a money float as a numeric(12,2) parameter (the
// tools package's numFor, kept local: the orchestrator must not import
// tool internals for one cast).
func numForAmount(x float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%.2f", x))
	return n
}
