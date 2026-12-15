package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// Flow turns (T9, BUILD-PLAN §8): the mapping of one classified customer
// message onto the frozen §7.3 machine. The structure is deliberate —
//
//   - the DETERMINISTIC branches (handover, Flow B status, the sold-out
//     waitlist, the affirm→order_commit) decide in code and never run the
//     LLM: the machine owns every move (§4 rule 5), stock/price/order facts
//     come only from tool results in conversations.state, and §7.4's
//     code-enforced config (payment routes, handover) is applied here;
//   - everything else runs the T7 agent turn, and resolveTurnEvents
//     (intent.go) transduces the turn's tool calls into the machine events
//     the call RESULTS prove.
//
// The whole outcome — state transition, agent_turns row, outbound messages
// row, message.out enqueue — commits in the caller's ONE transaction
// (CONCEPT §8.1). The one exception is order_commit's own micro-transaction,
// which commits earlier by design and replays idempotently (the
// `order:<conversation_id>` key) when the outcome fails and the turn retries.

// replyProvider and replyModel label the code-decided turns' agent_turns rows
// (no provider ran for a deterministic branch).
const (
	replyProvider = "orchestrator"
	replyModel    = "deterministic"
)

// flowTurn runs the T9 turn for one batch-closing message.in job on the
// conversation already loaded FOR UPDATE, and returns the outcome label.
func (h *Handler) flowTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv) (string, error) {
	var state map[string]any
	if err := json.Unmarshal(conv.State, &state); err != nil {
		return OutcomeError, fmt.Errorf("orchestrator: conversation state unreadable: %w", err)
	}
	now := h.Debouncer.Clock.Now()

	// An escalated conversation records the message and stays quiet:
	// ensureConversation only routes here inside the conversation's
	// handover.quiet_minutes (§7.4), so any state of escalated at this point
	// is a quiet-window record — no transition, no reply, no turn row.
	if conv.StateName == StateEscalated {
		if err := persistInbound(ctx, tx, ev, msg, conv.ID); err != nil {
			return OutcomeError, err
		}
		return OutcomeQuiet, nil
	}

	// Absorption: the conversation's answered_through marker (the arrival
	// time its last answering turn recorded). A re-run of an already-answered
	// batch member lands here: its row joins the record behind the marker,
	// nothing else happens. The marker is per-conversation state, so the
	// same test is what keeps the burst tests' "version stays 1" honest.
	if marker := answeredThroughOf(state); !marker.IsZero() && !ev.ReceivedAt.After(marker) {
		if err := persistInbound(ctx, tx, ev, msg, conv.ID); err != nil {
			return OutcomeError, err
		}
		return OutcomeAbsorbed, nil
	}

	// The inbound row first (this job's own message), then the full
	// unanswered batch behind the PRE-turn marker — the list fills
	// agent_turns.in_message_ids.
	if err := persistInbound(ctx, tx, ev, msg, conv.ID); err != nil {
		return OutcomeError, err
	}

	// Pending news (§4.8, T10): armed good news delivers on this inbound —
	// the message that reopened the window — inside this turn's
	// transaction, before the turn's own reply. Rolled back with a failed
	// turn, so the retry delivers.
	if err := h.deliverPendingNews(ctx, tx, ev.TenantID, conv.CustomerID, ev.ChannelAccountID, conv.ID, msg.ConversationRef, now); err != nil {
		return OutcomeError, err
	}

	inMessageIDs, err := db.New(tx).ListUnansweredInbound(ctx, db.ListUnansweredInboundParams{
		TenantID:        ev.TenantID,
		ConversationID:  conv.ID,
		AnsweredThrough: pgtype.Timestamptz{Time: answeredThroughOf(state), Valid: true},
	})
	if err != nil {
		return OutcomeError, fmt.Errorf("orchestrator: list unanswered inbound: %w", err)
	}

	cfg, version, pinned, err := pinnedConfig(ctx, tx, ev, state)
	if err != nil {
		return OutcomeError, err
	}

	cursor := conv.StateName
	intent := Classify(msg.Text)

	// The open verification, when awaiting one (T10): the customer's next
	// message while awaiting_verification carries the transaction id the
	// stub records against it. Loaded before the branch order so the case
	// below stays one line; a missing row (pre-T10 conversation) falls
	// through to the LLM turn exactly as before.
	var pendingVer *db.GetPendingVerificationForConversationRow
	if cursor == StateAwaitingVerification {
		if ver, err := db.New(tx).GetPendingVerificationForConversation(ctx, db.GetPendingVerificationForConversationParams{
			TenantID: ev.TenantID, ConversationID: uuid.NullUUID{UUID: conv.ID, Valid: true},
		}); err == nil {
			pendingVer = &ver
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return OutcomeError, fmt.Errorf("orchestrator: load pending verification: %w", err)
		}
	}

	// Branch order matters: handover outranks everything (§7.4 — a person
	// takes over), the sold-out branch outranks status/affirm (a moment-to-
	// moment state, waitlist first), status outranks affirm (a checkout
	// question is not a confirmation), and affirm commits last. The txn
	// branch sits with status: while awaiting verification the customer's
	// words are the transaction id, not a new intent to classify.
	switch {
	case !TerminalStates()[cursor] && HandoverKeyword(msg.Text, cfg.Handover.Keywords):
		return h.handoverTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now)
	case cursor == StateSoldOut:
		return h.waitlistTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now, EventWaitlistJoined)
	case cursor == StateWaitlistOffer:
		// Documented heuristic: the waitlist offer expires through a message
		// rather than a TTL worker in Sprint 1 — any next message closes.
		return h.waitlistTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now, EventTimeout)
	case intent.Status:
		return h.statusTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now)
	case pendingVer != nil:
		return h.txnTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now, pendingVer)
	case cursor == StateCheckoutCollect && intent.Affirm && commitReady(state):
		return h.commitOrderTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now)
	}
	return h.llmTurn(ctx, tx, ev, msg, conv, cfg, version, pinned, cursor, state, inMessageIDs, now)
}

// llmTurn runs the T7 agent turn and maps its tool-call results onto the
// machine (flowTurn's fallback branch).
func (h *Handler) llmTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	cfg agentcfg.Config, version int, pinned bool, cursor State, state map[string]any, inMessageIDs []uuid.UUID, now time.Time) (string, error) {

	ts, err := h.runAgentTurn(ctx, tx, ev, msg, conv, cfg, version)
	if err != nil {
		return OutcomeError, err
	}

	// The turn's own machine application (the escalate tool) already moved
	// and saved the row: its state is final, the flow adds no save and the
	// quiet window takes over from here (escalated_at is in the applier's
	// blob). Nothing narrower may be merged on top.
	if ts.movedByTurn {
		if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs,
			string(conv.StateName), string(ts.movedTo), ts.result.Reply, ts.result); err != nil {
			return OutcomeError, err
		}
		return OutcomeTurned, nil
	}

	fresh := ts.freshState
	evs, _, matched := resolveTurnEvents(cursor, parseTurnCalls(ts.result.ToolCalls), msg.Text, catalogVariantsOf(fresh))
	if matched != "" {
		narrowSnapshot(fresh, matched)
	}
	storeCheckoutContact(ts.result.ToolCalls, fresh)
	blob, err := prepareState(fresh, version, pinned, ev.ReceivedAt)
	if err != nil {
		return OutcomeError, err
	}
	cursorFinal, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, evs, now)
	if err != nil {
		return OutcomeError, err
	}
	if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs,
		string(cursor), string(cursorFinal), ts.result.Reply, ts.result); err != nil {
		return OutcomeError, err
	}
	return OutcomeTurned, nil
}

// handoverTurn applies the §7.4 handover rule in code: a configured keyword
// (checked first — a person is meant to take over) moves the conversation to
// escalated and sends handover.message. escalated_at anchors the quiet
// window the ensure step and the quiet branch read back.
func (h *Handler) handoverTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	cfg agentcfg.Config, version int, pinned bool, cursor State, state map[string]any, inMessageIDs []uuid.UUID, now time.Time) (string, error) {

	state["escalated_at"] = now.Format(time.RFC3339)
	blob, err := prepareState(state, version, pinned, ev.ReceivedAt)
	if err != nil {
		return OutcomeError, err
	}
	final, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, []Event{EventEscalate}, now)
	if err != nil {
		return OutcomeError, err
	}
	if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs, string(cursor), string(final),
		cfg.Handover.Message, deterministicResult(msg, cfg.Handover.Message, nil, 0)); err != nil {
		return OutcomeError, err
	}
	return OutcomeTurned, nil
}

// waitlistTurn applies the sold-out branch deterministically:
// sold_out → waitlist_offer (any message joins), waitlist_offer →
// closed_soldout (the message-driven expiry of the offer's TTL).
func (h *Handler) waitlistTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	cfg agentcfg.Config, version int, pinned bool, cursor State, state map[string]any, inMessageIDs []uuid.UUID, now time.Time, evnt Event) (string, error) {

	blob, err := prepareState(state, version, pinned, ev.ReceivedAt)
	if err != nil {
		return OutcomeError, err
	}
	final, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, []Event{evnt}, now)
	if err != nil {
		return OutcomeError, err
	}
	reply := "Jitta ta shesh hoye geche — apnake waitlist e rekhechhi."
	if evnt == EventTimeout {
		reply = "Waitlist note kore rekhechhi, abar stock ashle khobor dibbo."
	}
	if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs, string(cursor), string(final),
		reply, deterministicResult(msg, reply, nil, 0)); err != nil {
		return OutcomeError, err
	}
	return OutcomeTurned, nil
}

// statusTurn is Flow B, read-only (§8 T9): the customer's latest order is
// reported from the orders row; no machine event, no order changes. A
// customer without an order is asked for the order number. From 'new' the
// turn still greets first (§7.3: the first open turn moves new → greeting).
func (h *Handler) statusTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	cfg agentcfg.Config, version int, pinned bool, cursor State, state map[string]any, inMessageIDs []uuid.UUID, now time.Time) (string, error) {

	var reply string
	order, err := db.New(tx).GetLatestOrderByCustomer(ctx, db.GetLatestOrderByCustomerParams{
		TenantID: ev.TenantID, CustomerID: conv.CustomerID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		reply = "Amar kono order khuje pacchi na ei account e — order number ta ditte paren, dekheya dicchhi."
	case err != nil:
		return OutcomeError, fmt.Errorf("orchestrator: load latest order: %w", err)
	default:
		var totals struct {
			Total float64 `json:"total"`
		}
		_ = json.Unmarshal(order.Totals, &totals)
		reply = fmt.Sprintf("Order %s er khobor: fulfillment %s, payment %s, mote %.2f BDT.",
			order.OrderNo, order.FulfillmentState, order.PaymentState, totals.Total)
	}

	events := []Event{}
	if cursor == StateNew {
		events = append(events, EventGreeted)
	}
	blob, err := prepareState(state, version, pinned, ev.ReceivedAt)
	if err != nil {
		return OutcomeError, err
	}
	final, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, events, now)
	if err != nil {
		return OutcomeError, err
	}
	if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs, string(cursor), string(final),
		reply, deterministicResult(msg, reply, nil, 0)); err != nil {
		return OutcomeError, err
	}
	return OutcomeTurned, nil
}

// txnTurn records the transaction id while awaiting_verification (T10
// stub): the customer's whole trimmed message IS the txn id (the sprint
// takes the customer's word for it — screenshot/hash checks are v1 per
// CONCEPT §4.5). Deterministic, no transition: the first id recorded
// stands; a resend of the same id is acknowledged, a different one is
// refused (the recorded id never changes under staff review). An id
// another tenant-scoped verification already carries is rejected by the
// partial unique index (0008) — the customer is told, the verification
// stays without an id.
func (h *Handler) txnTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	cfg agentcfg.Config, version int, pinned bool, cursor State, state map[string]any, inMessageIDs []uuid.UUID, now time.Time,
	ver *db.GetPendingVerificationForConversationRow) (string, error) {

	txn := strings.TrimSpace(msg.Text)
	var reply string
	switch {
	case ver.TxnID.Valid && ver.TxnID.String == txn:
		reply = "Transaction ID " + txn + " already recorded — payment verification cholche, staff confirm korlei janabo."
	case ver.TxnID.Valid:
		reply = "Amra ager transaction ID tai rekhechhi — ekta verification e ekta ID e neya hoy."
	case txn == "":
		reply = "Payment er transaction ID ta pathan, staff verify korbe."
	default:
		// The update rides a savepoint: a duplicate txn id (23505 from
		// the 0008 partial unique index) aborts the statement's
		// subtransaction only — the turn continues and answers with the
		// duplicate reply instead of dying with the whole transaction.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: record txn id savepoint: %w", err)
		}
		n, uerr := db.New(sp).SetVerificationTxn(ctx, db.SetVerificationTxnParams{
			TenantID: ev.TenantID, ID: ver.ID,
			TxnID: pgtype.Text{String: txn, Valid: true},
		})
		if uerr != nil {
			_ = sp.Rollback(ctx)
			if pgCodeIs(uerr, "23505") {
				// unique_violation (0008): this txn id already belongs
				// to another verification in the tenant — rejected.
				reply = "Ei transaction ID ta agei bebohar hoyeche — onno ID pathan ba staff er sathe kotha bolun."
			} else {
				return OutcomeError, fmt.Errorf("orchestrator: record txn id: %w", uerr)
			}
		} else {
			if err := sp.Commit(ctx); err != nil {
				return OutcomeError, fmt.Errorf("orchestrator: record txn id commit: %w", err)
			}
			if n != 1 {
				reply = "Transaction ID ta record kora jayni — abar pathan."
			} else {
				reply = "Transaction ID record hoyeche — payment verification e ache, staff confirm korlei janabo."
			}
		}
	}

	blob, err := prepareState(state, version, pinned, ev.ReceivedAt)
	if err != nil {
		return OutcomeError, err
	}
	final, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, nil, now)
	if err != nil {
		return OutcomeError, err
	}
	if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs, string(cursor), string(final),
		reply, deterministicResult(msg, reply, nil, 0)); err != nil {
		return OutcomeError, err
	}
	return OutcomeTurned, nil
}

// pgCodeIs reports whether err is a Postgres error with exactly this SQLSTATE.
func pgCodeIs(err error, code string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == code
}

// commitOrderTurn is Flow A's affirm: the quote, the contact and exactly one
// price-snapshot variant are in conversations.state from the tools, the
// customer affirms, and the code commits — including the §7.4 payment_route
// branch the frozen machine spells (none → confirmed, else →
// awaiting_verification).
func (h *Handler) commitOrderTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	cfg agentcfg.Config, version int, pinned bool, cursor State, state map[string]any, inMessageIDs []uuid.UUID, now time.Time) (string, error) {
	snap, _ := state["price_snapshot"].(map[string]any)
	variantID := ""
	for id := range snap {
		variantID = id // exactly one — commitReady checked
	}
	var (
		quote struct {
			Qty                 int     `json:"qty"`
			PrepayAmount        float64 `json:"prepay_amount"`
			PaymentInstructions string  `json:"payment_instructions"`
		}
		contact struct {
			Name    string `json:"name"`
			Phone   string `json:"phone"`
			Address string `json:"address"`
		}
		method, _ = state["checkout_method"].(string)
	)
	if b, ok := findRaw(state, "quote"); ok {
		_ = json.Unmarshal(b, &quote)
	}
	if b, ok := findRaw(state, "contact"); ok {
		_ = json.Unmarshal(b, &contact)
	}
	argsRaw, err := json.Marshal(map[string]any{
		"conversation_id": conv.ID.String(),
		"variant_id":      variantID,
		"qty":             quote.Qty,
		"contact": map[string]any{
			"name": contact.Name, "phone": contact.Phone, "address": contact.Address,
		},
		"payment_method": method,
	})
	if err != nil {
		return OutcomeError, fmt.Errorf("orchestrator: encode order_commit args: %w", err)
	}

	// THE order_commit micro-transaction (CONCEPT §8.1): a separate pool tx
	// with its own tenant scope, committed before this outcome continues —
	// an outcome failure then leaves the order standing and a retried turn
	// replays the idempotent envelope (stock decremented exactly once).
	started := time.Now()
	var toolResult string
	toolErr := pgx.BeginFunc(ctx, h.Pool, func(mtx pgx.Tx) error {
		if err := store.WithTenant(ctx, mtx, ev.TenantID); err != nil {
			return fmt.Errorf("orchestrator: order_commit scope: %w", err)
		}
		var err error
		toolResult, err = h.registry.Execute(ctx, mtx, ev.TenantID, conv.ID, tools.ToolOrderCommit, argsRaw)
		return err
	})
	calls := []agent.ToolCallRecord{{Name: tools.ToolOrderCommit, Args: argsRaw, Result: toolResult, DurationMS: time.Since(started).Milliseconds()}}

	if errors.Is(toolErr, tools.ErrSoldOut) {
		// A result, not a data problem: the frozen machine has NO
		// checkout_collect + out_of_stock row, so the conversation stays where
		// it is and the deterministic reply asks for a retry. No transition.
		reply := "Dukkhito — jita ta sesh hoye geche. Abar ki hole amake bolben, check kore bolbo."
		blob, err := prepareState(state, version, pinned, ev.ReceivedAt)
		if err != nil {
			return OutcomeError, err
		}
		final, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, nil, now)
		if err != nil {
			return OutcomeError, err
		}
		if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs, string(cursor), string(final),
			reply, deterministicResult(msg, reply, calls, 0)); err != nil {
			return OutcomeError, err
		}
		return OutcomeTurned, nil
	}
	if toolErr != nil {
		return OutcomeError, fmt.Errorf("orchestrator: order_commit: %w", toolErr)
	}

	var env struct {
		OrderID          string `json:"order_id"`
		OrderNo          string `json:"order_no"`
		FulfillmentState string `json:"fulfillment_state"`
		Receipt          struct {
			Total float64 `json:"total"`
		} `json:"receipt_json"`
	}
	if err := json.Unmarshal([]byte(toolResult), &env); err != nil {
		return OutcomeError, fmt.Errorf("orchestrator: order_commit envelope unreadable: %w", err)
	}

	// The §7.4 payment_route branch: the chosen method's prepay rule decides
	// the machine's route (and the orders row's next payment_state).
	prepay := "none"
	for _, pm := range cfg.Commerce.PaymentMethods {
		if pm.Method == method {
			prepay = pm.Prepay
			break
		}
	}
	if prepay != "none" {
		// Only a prepay route moves the order's payment state forward; COD
		// stays awaiting_payment (§7.2's CHECK values) until verified off-band.
		if _, err := db.New(tx).UpdateOrderPaymentState(ctx, db.UpdateOrderPaymentStateParams{
			TenantID:       ev.TenantID,
			IdempotencyKey: "order:" + conv.ID.String(),
			PaymentState:   "awaiting_verification",
		}); err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: update order payment state: %w", err)
		}
		// T10: the verification opens against the committed order (A3-1
		// Option A) in this same outcome transaction, with its expiry job
		// riding along — plain-COD orders get neither and never expire.
		// A rolled-back outcome rolls both back; the retry replays
		// order_commit to the same order and opens them once. The amount
		// is the quote's prepay amount (full total or the delivery
		// charge, per the method's rule); the txn id arrives later.
		orderID, err := uuid.Parse(env.OrderID)
		if err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: order_commit envelope order_id %q unreadable: %w", env.OrderID, err)
		}
		verID := uuid.New()
		if _, err := db.New(tx).InsertPaymentVerification(ctx, db.InsertPaymentVerificationParams{
			ID: verID, TenantID: ev.TenantID, OrderID: orderID,
			TxnID: pgtype.Text{}, Amount: numForAmount(quote.PrepayAmount), ProofRef: pgtype.Text{},
		}); err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: open payment verification: %w", err)
		}
		state["payment_verification_id"] = verID.String()
		expPayload, _ := json.Marshal(map[string]any{
			"verification_id": verID.String(), "order_id": orderID.String(),
		})
		if _, inserted, err := queue.Enqueue(ctx, tx, ev.TenantID, KindPaymentExpire, expPayload,
			"payment-expire:"+verID.String(), now.Add(h.paymentTTL())); err != nil {
			return OutcomeError, fmt.Errorf("orchestrator: enqueue verification expiry: %w", err)
		} else if !inserted {
			return OutcomeError, fmt.Errorf("orchestrator: verification expiry for %s already enqueued", verID)
		}
	}
	route := Event(EventPaymentRouteNone)
	if prepay != "none" {
		route = Event(EventPaymentRoutePrepay)
	}

	var reply string
	if prepay == "none" {
		reply = fmt.Sprintf("Dhonnobad! Order %s confirm hoyeche — mote %.2f BDT cash on delivery.", env.OrderNo, env.Receipt.Total)
	} else {
		reply = fmt.Sprintf("Order %s ere %.2f BDT lagbe. %s", env.OrderNo, env.Receipt.Total, quote.PaymentInstructions)
	}
	blob, err := prepareState(state, version, pinned, ev.ReceivedAt)
	if err != nil {
		return OutcomeError, err
	}
	final, err := h.applyMachine(ctx, tx, ev, conv, blob, cursor, []Event{EventOrderCommitted, route}, now)
	if err != nil {
		return OutcomeError, err
	}
	if err := h.finishTurn(ctx, tx, ev, msg, conv, version, inMessageIDs, string(cursor), string(final),
		reply, deterministicResult(msg, reply, calls, 0)); err != nil {
		return OutcomeError, err
	}
	return OutcomeTurned, nil
}

// deterministicResult builds the agent.TurnResult a code-decided turn
// records: request = the customer message, no provider.
func deterministicResult(msg events.MessageIn, reply string, calls []agent.ToolCallRecord, ms int64) agent.TurnResult {
	if calls == nil {
		calls = []agent.ToolCallRecord{}
	}
	return agent.TurnResult{
		Reply:     reply,
		ToolCalls: calls,
		Guardrail: map[string]any{"tripped": false},
		Provider:  replyProvider,
		Model:     replyModel,
		LatencyMS: ms,
		Request:   []providers.Message{{Role: providers.RoleUser, Content: msg.Text}},
	}
}

// finishTurn writes the turn's shared tail inside the outcome transaction:
// the agent_turns row, the outbound messages row + message.out enqueue, and
// the transcript line.
func (h *Handler) finishTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv,
	version int, inMessageIDs []uuid.UUID, stateBefore, stateAfter, reply string, result agent.TurnResult) error {

	turnID, err := insertAgentTurn(ctx, tx, ev, conv, version, inMessageIDs, stateBefore, stateAfter, result)
	if err != nil {
		return err
	}
	if _, err := h.persistOutbound(ctx, tx, ev, msg, conv.ID, reply, h.Debouncer.Clock.Now()); err != nil {
		return err
	}
	h.writeTranscript(ev, conv.ID, turnID, stateBefore, stateAfter, msg.Text, reply, result.ToolCalls)
	return nil
}

// applyMachine moves the conversation through the turn's events with a
// save per transition (each guarded by the conversation's optimistic
// version), and always saves the blob — an eventless turn records its
// answered_through on the same state name.
//
// An illegal transition fails the turn LOUDLY (the whole outcome rolls
// back and the job retries): a refusal means the intent heuristic
// mis-mapped — never a silent skip.
func (h *Handler) applyMachine(ctx context.Context, tx pgx.Tx, ev events.Event, conv Conv,
	blob []byte, start State, events []Event, lastMsgAt time.Time) (State, error) {

	cursor := start
	version := conv.Version
	for _, e := range events {
		to, err := Apply(cursor, e)
		if err != nil {
			return cursor, fmt.Errorf("orchestrator: apply: %w", err)
		}
		if err := Save(ctx, tx, ev.TenantID, conv.ID, to, blob, version, lastMsgAt); err != nil {
			return cursor, fmt.Errorf("orchestrator: save after %s: %w", e, err)
		}
		cursor, version = to, version+1
	}
	if len(events) == 0 {
		if err := Save(ctx, tx, ev.TenantID, conv.ID, cursor, blob, version, lastMsgAt); err != nil {
			return cursor, fmt.Errorf("orchestrator: save outcome state: %w", err)
		}
	}
	return cursor, nil
}

// prepareState prepares the turn's saved state: the authority marker
// (answered_through, RFC3339Nano so sub-second arrivals order truthfully)
// and, for pre-T15 rows, the resolved config pin written back.
func prepareState(state map[string]any, version int, pinned bool, receivedAt time.Time) ([]byte, error) {
	state["answered_through"] = receivedAt.UTC().Format(time.RFC3339Nano)
	if !pinned {
		state["config_version"] = version
	}
	blob, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: encode conversation state: %w", err)
	}
	return blob, nil
}

// answeredThroughOf decodes the conversation's answered_through marker; a
// missing (or unparseable — never written by this package) marker reports the
// zero time: nothing answered yet.
func answeredThroughOf(state map[string]any) time.Time {
	s, ok := state["answered_through"].(string)
	if !ok {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// catalogVariantsOf decodes the catalog_variants list the catalog_lookup
// tool persists (its freshest answer is the list the customer answers).
func catalogVariantsOf(state map[string]any) catalogVariants {
	raw, ok := state["catalog_variants"]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var list catalogVariants
	if err := json.Unmarshal(b, &list); err != nil {
		return nil
	}
	return list
}

// narrowSnapshot pins the A3-6 price snapshot to exactly the variant the
// customer's message named: checkout_collect and order_commit need exactly
// one snapshot variant (a match found by the variant-answer heuristic).
func narrowSnapshot(state map[string]any, variantID string) {
	snap, ok := state["price_snapshot"].(map[string]any)
	if !ok {
		return
	}
	if entry, ok := snap[variantID]; ok {
		state["price_snapshot"] = map[string]any{variantID: entry}
	}
}

// storeCheckoutContact persists a successful checkout_collect's identity
// fields into the working state: §8 T9's commit reads `contact` and
// `checkout_method` from conversations.state (§8 stores the quote on the
// tool side, but not the contact). Latest call wins.
func storeCheckoutContact(calls []agent.ToolCallRecord, state map[string]any) {
	for i := len(calls) - 1; i >= 0; i-- {
		c := calls[i]
		if c.Name != tools.ToolCheckoutCollect {
			continue
		}
		var res struct {
			OK bool `json:"ok"`
		}
		if json.Unmarshal([]byte(c.Result), &res) != nil || !res.OK {
			continue
		}
		var args struct {
			Name          string `json:"name"`
			Phone         string `json:"phone"`
			Address       string `json:"address"`
			PaymentMethod string `json:"payment_method"`
		}
		if json.Unmarshal(c.Args, &args) != nil {
			continue
		}
		state["contact"] = map[string]any{
			"name": args.Name, "phone": args.Phone, "address": args.Address,
		}
		state["checkout_method"] = args.PaymentMethod
		return
	}
}

// commitReady reports the affirm-commit precondition: a stored quote, a
// stored contact, and exactly one price-snapshot variant — every number
// order_commit needs is a tool result already in conversations.state.
func commitReady(state map[string]any) bool {
	if _, ok := state["quote"]; !ok {
		return false
	}
	if _, ok := state["contact"]; !ok {
		return false
	}
	snap, _ := state["price_snapshot"].(map[string]any)
	return len(snap) == 1
}

// findRaw re-encodes one state key's value for decoding.
func findRaw(state map[string]any, key string) ([]byte, bool) {
	raw, ok := state[key]
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	return b, true
}
