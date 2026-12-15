// Payment verification action (T10; BUILD-PLAN §8 card T10): the minimal
// console action on an order — confirm / reject its pending payment
// verification. It emits the same staff.action event (§7.1, dedupe
// staff:<verification_id>) the simulator injects, enqueued in the tenant's
// transaction; the core's staff.action consumer applies it. No staff
// inbox, no verification queue UI — two buttons in the debug pane and the
// JSON API below.
//
// Auth is the console guard's, unchanged: bearer ADMIN_TOKEN or a live
// session cookie, and cookie-authenticated state-changing requests must
// pass the CSRF checks (HX-Request + same-origin Origin). Everything runs
// under WithTenant with the tenant named explicitly; an order outside the
// path tenant reads as not found.
package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

// errOrderNotFound / errNoPendingVerification name emitStaffAction's two
// refusal outcomes (the API maps them to 404 / 409; the page re-renders
// the debug pane either way).
var (
	errOrderNotFound         = errors.New("console: order not found in this tenant")
	errNoPendingVerification = errors.New("console: order has no pending payment verification")
)

// registerPaymentRoutes wires the payment-action API and the debug-pane
// form endpoint.
func registerPaymentRoutes(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("POST /api/tenants/{tenant}/orders/{order}/payment-action", s.guard(s.paymentActionAPI))
	mux.HandleFunc("POST /t/{tenant}/c/{conv}/orders/{order}/payment-action", s.guard(s.paymentActionPage))
}

// emitStaffAction enqueues the staff.action decision for orderID's newest
// pending verification, inside one WithTenant transaction. The §7.1 dedupe
// key (staff:<verification_id>) makes a second tap a duplicate enqueue,
// not a second decision: duplicated reports that the first tap's job
// already stands. A non-Nil convID additionally binds the order to its
// conversation (the page route: {order} must belong to {conv} — a mismatch
// reads as not-found, never as another conversation's action).
func (s *Server) emitStaffAction(ctx context.Context, tenant, convID, orderID uuid.UUID, action, staffRef string) (verID uuid.UUID, duplicated bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		orderQ := `SELECT 1 FROM orders WHERE tenant_id = $1 AND id = $2`
		orderArgs := []any{tenant, orderID}
		if convID != uuid.Nil {
			orderQ += ` AND conversation_id = $3`
			orderArgs = append(orderArgs, convID)
		}
		var one int
		if err := tx.QueryRow(ctx, orderQ, orderArgs...).Scan(&one); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errOrderNotFound
			}
			return err
		}
		var vid uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT id FROM payment_verifications
			WHERE tenant_id = $1 AND order_id = $2 AND status = 'pending'
			ORDER BY created_at DESC, id DESC LIMIT 1`,
			tenant, orderID).Scan(&vid); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNoPendingVerification
			}
			return err
		}
		verID = vid
		// staff.action carries no channel account (§7.1 — the consumer
		// resolves it from the conversation's customer).
		ev, err := events.New(events.TypeStaffAction, tenant, uuid.Nil,
			events.StaffActionKey(vid), time.Now(),
			events.StaffAction{Action: action, VerificationID: vid, StaffRef: staffRef})
		if err != nil {
			return fmt.Errorf("console: encode staff.action: %w", err)
		}
		payload, err := events.Encode(ev)
		if err != nil {
			return fmt.Errorf("console: encode staff.action: %w", err)
		}
		_, inserted, err := queue.Enqueue(ctx, tx, tenant, events.TypeStaffAction, payload, events.StaffActionKey(vid), time.Time{})
		if err != nil {
			return fmt.Errorf("console: enqueue staff.action: %w", err)
		}
		duplicated = !inserted
		return nil
	})
	return verID, duplicated, err
}

// orderIDParam parses the {order} path value.
func orderIDParam(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("order"))
	if err != nil || id == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path order is not a uuid", nil)
		return uuid.Nil, false
	}
	return id, true
}

// paymentActionAPI is POST .../orders/{order}/payment-action with body
// {"action": "confirm"|"reject"} → 200 {ok, action, verification_id,
// duplicate}. Unknown order → 404; no pending verification → 409.
func (s *Server) paymentActionAPI(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	orderID, ok := orderIDParam(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body too large", nil)
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, `body must be {"action": "confirm"|"reject"}: `+err.Error(), nil)
		return
	}
	if req.Action != events.ActionConfirm && req.Action != events.ActionReject {
		writeErr(w, http.StatusBadRequest, `action must be "confirm" or "reject"`, nil)
		return
	}
	verID, duplicated, err := s.emitStaffAction(r.Context(), tenant, uuid.Nil, orderID, req.Action, createdBy(r))
	switch {
	case errors.Is(err, errOrderNotFound):
		writeErr(w, http.StatusNotFound, "no such order", nil)
	case errors.Is(err, errNoPendingVerification):
		writeErr(w, http.StatusConflict, "this order has no pending payment verification", nil)
	case err != nil:
		s.fail(w, err)
	default:
		s.log.Info("console: payment action enqueued", "tenant_id", tenant, "order_id", orderID, "action", req.Action, "verification_id", verID, "duplicate", duplicated)
		writeJSON(w, http.StatusOK, struct {
			OK             bool      `json:"ok"`
			Action         string    `json:"action"`
			VerificationID uuid.UUID `json:"verification_id"`
			Duplicate      bool      `json:"duplicate"`
		}{true, req.Action, verID, duplicated})
	}
}

// paymentActionPage is the debug-pane form's endpoint (form field action=
// confirm|reject): the same emitStaffAction, then the debug fragment for
// HTMX swaps (a plain form post redirects back to the conversation).
func (s *Server) paymentActionPage(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	conv, err := uuid.Parse(r.PathValue("conv"))
	if err != nil || conv == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path conversation is not a uuid", nil)
		return
	}
	orderID, ok := orderIDParam(w, r)
	if !ok {
		return
	}
	if _, _, err := s.loadConv(r.Context(), tenant, conv); err != nil {
		s.dbErr(w, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable form", nil)
		return
	}
	action := r.FormValue("action")
	if action != events.ActionConfirm && action != events.ActionReject {
		writeErr(w, http.StatusBadRequest, `action must be "confirm" or "reject"`, nil)
		return
	}
	_, _, err = s.emitStaffAction(r.Context(), tenant, conv, orderID, action, createdBy(r))
	switch {
	case errors.Is(err, errOrderNotFound):
		writeErr(w, http.StatusNotFound, "no such order", nil)
		return
	case errors.Is(err, errNoPendingVerification):
		writeErr(w, http.StatusConflict, "this order has no pending payment verification", nil)
		return
	case err != nil:
		s.fail(w, err)
		return
	}
	s.log.Info("console: payment action enqueued", "tenant_id", tenant, "order_id", orderID, "action", action)
	if r.Header.Get("HX-Request") == "" {
		http.Redirect(w, r, "/t/"+tenant.String()+"/c/"+conv.String(), http.StatusSeeOther)
		return
	}
	turns, err := s.loadTurns(r.Context(), tenant, conv)
	if err != nil {
		s.fail(w, err)
		return
	}
	order, err := s.loadOrder(r.Context(), tenant, conv)
	if err != nil {
		s.fail(w, err)
		return
	}
	data := map[string]any{"Turns": turns, "TenantID": tenant.String(), "ConvID": conv.String()}
	if order != nil {
		data["Order"] = order
	}
	s.renderFragment(w, "debug", data)
}
