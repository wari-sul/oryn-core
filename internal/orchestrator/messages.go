package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/window"
)

// Messages persistence (§8 T9): core persists every inbound and outbound
// message in `messages` — the test inbox reads them — and the outbound row's
// message.out enqueue is part of the turn's outcome transaction. Inbound rows
// carry the EVENT's arrival time as created_at, never now(): the ordering of
// the conversation's `answered_through` marker (flow.go) hangs on that, so a
// replayed earlier attempt never reshuffles the batch.

// persistInbound writes the inbound messages row. The
// (channel_account_id, channel_msg_id) unique is the webhook-replay dedupe:
// the insert stays inside the caller's transaction, so a rolled-back turn
// leaves no row and a replayed message keeps the one row it inserted first.
func persistInbound(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, convID uuid.UUID) error {
	mid, err := channelMsgID(ev)
	if err != nil {
		return err
	}
	var media pgtype.Text
	if msg.MediaRef != nil {
		media = pgtype.Text{String: *msg.MediaRef, Valid: *msg.MediaRef != ""}
	}
	if _, err := db.New(tx).InsertMessage(ctx, db.InsertMessageParams{
		TenantID:         ev.TenantID,
		ConversationID:   convID,
		ChannelAccountID: ev.ChannelAccountID,
		Direction:        "in",
		ChannelMsgID:     mid,
		ContentType:      "text",
		Text:             pgtype.Text{String: msg.Text, Valid: msg.Text != ""},
		MediaRef:         media,
		CreatedAt:        pgtype.Timestamptz{Time: ev.ReceivedAt, Valid: true},
	}); err != nil {
		return fmt.Errorf("orchestrator: persist inbound message: %w", err)
	}
	return nil
}

// channelMsgID extracts the msg part of the message.in dedupe key
// ("<channel>:<account>:msg:<msg_id>", §7.1) — the row's channel_msg_id, so a
// platform message id maps to at most one row per account.
func channelMsgID(ev events.Event) (pgtype.Text, error) {
	_, rest, ok := strings.Cut(ev.DedupeKey, ":")
	if !ok {
		return pgtype.Text{}, fmt.Errorf("orchestrator: dedupe key %q has no channel prefix", ev.DedupeKey)
	}
	id, ok := strings.CutPrefix(rest, ev.ChannelAccountID.String()+":msg:")
	if !ok || id == "" {
		return pgtype.Text{}, fmt.Errorf("orchestrator: dedupe key %q is not <channel>:<account>:msg:<msg_id>", ev.DedupeKey)
	}
	return pgtype.Text{String: id, Valid: true}, nil
}

// persistOutbound writes the reply's messages row and enqueues the message.out
// gateway job (§7.1 payload; dedupe key out:<message_id> — the row's own id),
// both inside the turn's outcome transaction. A retried turn never double-sends:
// the outcome transaction rolls back, and a replay's fresh message id re-runs
// through the same transaction once.
//
// Window enforcement before a send lives HERE, in the core (§8 T10; the
// gateway never reads conversations): when the customer's messaging window
// is closed at now — last inbound + the handler's window (internal/window,
// Messenger 24 h) — the reply is NOT sent: no messages row, no message.out
// job. Instead it is armed as pending_news and delivered on the customer's
// next inbound message (deliverPendingNews). The agent_turns row still
// records the reply (finishTurn writes it first), so the debug pane shows
// what would have been sent.
//
// An empty reply writes nothing (a message.out payload must carry text): a
// truncated turn stays recorded on its agent_turns row without a send task.
// Returns the outbound row's id (Nil when armed or empty).
//
// Every reply path ends here (the agent runner's text, the scripted flow
// replies, a handover message, an escalation text, tenant-authored config
// text), so this is where no em dash is guaranteed to reach the customer:
// the text is normalised once, before the row, the payload and any arming.
func (h *Handler) persistOutbound(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, convID uuid.UUID, reply string, now time.Time) (uuid.UUID, error) {
	if reply == "" {
		return uuid.Nil, nil
	}
	customerID, err := db.New(tx).GetConversationContext(ctx, db.GetConversationContextParams{TenantID: ev.TenantID, ID: convID})
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: load conversation customer for outbound: %w", err)
	}
	mid, _, err := h.dispatchOutbound(ctx, tx, outboundParams{
		tenant: ev.TenantID, channelAccount: ev.ChannelAccountID,
		convID: convID, customerID: customerID.CustomerID,
		convRef: msg.ConversationRef, text: reply, kind: "reply", now: now,
	})
	return mid, err
}

// outboundParams is one customer-facing send (or arming): the conversation it
// lands on, the customer it belongs to and the arm kind when the window is
// closed (the kind names the news for the debug/log record: "reply",
// "payment_confirmed", "payment_rejected", "payment_expired").
type outboundParams struct {
	tenant         uuid.UUID
	channelAccount uuid.UUID
	convID         uuid.UUID
	customerID     uuid.UUID
	convRef        string
	text           string
	kind           string
	now            time.Time
}

// dispatchOutbound sends text to the customer now — messages row +
// message.out enqueue in tx — or, when the messaging window is closed,
// arms it as pending_news instead (no row, no job). force skips the window
// check: pending-news delivery rides the inbound that reopened the window,
// so a processing delay past the window must not re-arm what is delivering.
// Returns the sent row's id (Nil when armed or empty) and whether it sent.
// An empty text neither sends nor arms.
func (h *Handler) dispatchOutbound(ctx context.Context, tx pgx.Tx, p outboundParams) (uuid.UUID, bool, error) {
	return h.dispatchOutboundForce(ctx, tx, p, false)
}

func (h *Handler) dispatchOutboundForce(ctx context.Context, tx pgx.Tx, p outboundParams, force bool) (uuid.UUID, bool, error) {
	if p.text == "" {
		return uuid.Nil, false, nil
	}
	text := agent.StripEmDash(p.text)
	if !force {
		last, err := lastInboundAt(ctx, tx, p.tenant, p.convID)
		if err != nil {
			return uuid.Nil, false, err
		}
		if !window.Open(last, p.now, h.windowDuration()) {
			if err := armPendingNews(ctx, tx, p, text); err != nil {
				return uuid.Nil, false, err
			}
			return uuid.Nil, false, nil
		}
	}
	mid := uuid.New()
	if _, err := db.New(tx).InsertMessage(ctx, db.InsertMessageParams{
		TenantID:         p.tenant,
		ConversationID:   p.convID,
		ChannelAccountID: p.channelAccount,
		Direction:        "out",
		ContentType:      "text",
		Text:             pgtype.Text{String: text, Valid: true},
		CreatedAt:        pgtype.Timestamptz{Time: p.now, Valid: true},
	}); err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: persist outbound message: %w", err)
	}
	out, err := events.New(events.TypeMessageOut, p.tenant, p.channelAccount, events.MessageOutKey(mid), p.now,
		events.MessageOut{ConversationRef: p.convRef, Text: text})
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: encode message.out: %w", err)
	}
	payload, err := events.Encode(out)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: encode message.out: %w", err)
	}
	if _, inserted, err := queue.Enqueue(ctx, tx, p.tenant, events.TypeMessageOut, payload, events.MessageOutKey(mid), time.Time{}); err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: enqueue message.out: %w", err)
	} else if !inserted {
		return uuid.Nil, false, fmt.Errorf("orchestrator: message.out dedupe key %q already used", events.MessageOutKey(mid))
	}
	return mid, true, nil
}

// lastInboundAt reads the conversation's newest inbound arrival (the window
// anchor). No inbound row yet reads as the zero time — closed.
func lastInboundAt(ctx context.Context, tx pgx.Tx, tenant, convID uuid.UUID) (time.Time, error) {
	max, err := db.New(tx).GetLastInboundAt(ctx, db.GetLastInboundAtParams{TenantID: tenant, ConversationID: convID})
	if err != nil {
		return time.Time{}, fmt.Errorf("orchestrator: read last inbound: %w", err)
	}
	if t, ok := max.(time.Time); ok {
		return t, nil
	}
	return time.Time{}, nil
}

// armPendingNews stores one closed-window send for delivery on the
// customer's next inbound message (§4.8). Payload carries the exact text
// (already em-dash-normalised) plus the conversation it belongs to.
func armPendingNews(ctx context.Context, tx pgx.Tx, p outboundParams, text string) error {
	payload, err := json.Marshal(map[string]any{
		"text":            text,
		"conversation_id": p.convID.String(),
	})
	if err != nil {
		return fmt.Errorf("orchestrator: encode pending news: %w", err)
	}
	if _, err := db.New(tx).InsertPendingNews(ctx, db.InsertPendingNewsParams{
		ID: uuid.New(), TenantID: p.tenant, CustomerID: p.customerID,
		ChannelAccountID: p.channelAccount, Kind: p.kind, Payload: payload,
	}); err != nil {
		return fmt.Errorf("orchestrator: arm pending news: %w", err)
	}
	return nil
}

// deliverPendingNews sends every armed pending_news row of this customer on
// this channel account (oldest first) and marks each delivered — the
// inbound that triggered it reopened the window, so sends force past the
// check. It runs inside the delivering turn's transaction: a rolled-back
// turn leaves the news armed for the retry. The messages rows land on the
// conversation the inbound routed to (the news is keyed by customer, and a
// confirmation after a terminal state arrives on the NEXT conversation).
func (h *Handler) deliverPendingNews(ctx context.Context, tx pgx.Tx, tenant, customerID, channelAccountID, convID uuid.UUID, convRef string, now time.Time) error {
	rows, err := db.New(tx).ListArmedPendingNews(ctx, db.ListArmedPendingNewsParams{
		TenantID: tenant, CustomerID: customerID, ChannelAccountID: channelAccountID,
	})
	if err != nil {
		return fmt.Errorf("orchestrator: list pending news: %w", err)
	}
	for _, row := range rows {
		var payload struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(row.Payload, &payload)
		if payload.Text != "" {
			if _, _, err := h.dispatchOutboundForce(ctx, tx, outboundParams{
				tenant: tenant, channelAccount: channelAccountID,
				convID: convID, customerID: customerID,
				convRef: convRef, text: payload.Text, kind: "pending_news", now: now,
			}, true); err != nil {
				return err
			}
		}
		if n, err := db.New(tx).MarkPendingNewsDelivered(ctx, db.MarkPendingNewsDeliveredParams{TenantID: tenant, ID: row.ID}); err != nil {
			return fmt.Errorf("orchestrator: mark pending news delivered: %w", err)
		} else if n != 1 {
			return fmt.Errorf("orchestrator: pending news %s was not armed on delivery", row.ID)
		}
	}
	return nil
}
