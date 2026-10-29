package orchestrator

import (
	"context"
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
// An empty reply writes nothing (a message.out payload must carry text): a
// truncated turn stays recorded on its agent_turns row without a send task.
// Returns the outbound row's id.
//
// Every reply path ends here (the agent runner's text, the scripted flow
// replies, a handover message, an escalation text, tenant-authored config
// text), so this is where no em dash is guaranteed to reach the customer:
// the text is normalised once, before the row and the message.out payload.
func persistOutbound(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, convID uuid.UUID, reply string, now time.Time) (uuid.UUID, error) {
	if reply == "" {
		return uuid.Nil, nil
	}
	reply = agent.StripEmDash(reply)
	mid := uuid.New()
	if _, err := db.New(tx).InsertMessage(ctx, db.InsertMessageParams{
		TenantID:         ev.TenantID,
		ConversationID:   convID,
		ChannelAccountID: ev.ChannelAccountID,
		Direction:        "out",
		ContentType:      "text",
		Text:             pgtype.Text{String: reply, Valid: true},
		CreatedAt:        pgtype.Timestamptz{Time: now, Valid: true},
	}); err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: persist outbound message: %w", err)
	}
	out, err := events.New(events.TypeMessageOut, ev.TenantID, ev.ChannelAccountID, events.MessageOutKey(mid), now,
		events.MessageOut{ConversationRef: msg.ConversationRef, Text: reply})
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: encode message.out: %w", err)
	}
	payload, err := events.Encode(out)
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: encode message.out: %w", err)
	}
	if _, inserted, err := queue.Enqueue(ctx, tx, ev.TenantID, events.TypeMessageOut, payload, events.MessageOutKey(mid), time.Time{}); err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: enqueue message.out: %w", err)
	} else if !inserted {
		return uuid.Nil, fmt.Errorf("orchestrator: message.out dedupe key %q already used", events.MessageOutKey(mid))
	}
	return mid, nil
}
