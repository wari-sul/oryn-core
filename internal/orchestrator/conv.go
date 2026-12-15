package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
)

// Conv is one row of conversations, loaded for a turn.
type Conv struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	CustomerID uuid.UUID
	StateName  State
	State      json.RawMessage
	Version    int32
}

// ErrVersionConflict is returned when a save's WHERE version = expected matched
// no row: another transaction changed the conversation concurrently. The
// caller retries the whole turn — it must not write anything else in that
// transaction after this.
var ErrVersionConflict = errors.New("orchestrator: conversation version conflict")

// EnsureCustomerAndConversation runs on the first inbound message of a
// (channelaccount, sender) pair: under the tenant's transaction it upserts the
// customer and returns (creating when none exists) the customer's open
// conversation — one whose state_name is outside the §7.3 terminal set. A
// conversation is the natural turn unit; T9's Flow B opens the next one after
// a terminal state, so here "no open conversation ⇒ new" is the whole rule.
//
// A transaction-level advisory lock on the customer identity serializes the
// pair's creation: two concurrent first messages for the same otherwise-new
// customer would otherwise each create their own conversation and their
// messages could not be ordered into one turn.
// ensureConfigPin resolves the tenant's active config version for a new
// conversation (§7.4/CONCEPT §15: every conversation pins the version it
// starts with, so rules never change mid-checkout — the turn reads it from
// conversations.state). Fails closed: no settings row means the turn retries
// rather than running with an unpinned config.
func ensureConfigPin(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (int, error) {
	var version int
	if err := tx.QueryRow(ctx, `
		SELECT version FROM tenant_settings WHERE tenant_id = $1`, tenantID).Scan(&version); err != nil {
		return 0, fmt.Errorf("orchestrator: read active config version: %w", err)
	}
	if version < 1 {
		return 0, fmt.Errorf("orchestrator: tenant %s has no active config version", tenantID)
	}
	return version, nil
}

// ensured is the routing decision of one inbound message: the conversation
// the turn runs on, the customer row behind it, and whether this call created
// the conversation (the debounce key stays on the customer identity until the
// first commit).
type ensured struct {
	convID     uuid.UUID
	customerID uuid.UUID
	created    bool
}

// ensureConversation routes T9 (Flow A/B groundwork + §7.4 handover rule):
// a transaction-scoped capture —
//   - the customer identity's advisory lock serializes the pair's writes;
//   - upsert the customer;
//   - the customer's LATEST conversation decides: an open one is reused; an
//     escalated one is reused only inside its glued handover.quiet_minutes
//     window (a person is meant to take over — the inbound is recorded there
//     without a reply); a terminal state (or an escalated one past its
//     window) opens a fresh 'new' conversation — Flow B's new-conversation
//     rule (§7.3 terminal set: confirmed / closed_soldout / escalated /
//     closed_timeout).
//
// arrival stamps the conversation's created_at (and last_msg_at on creation);
// now is the injected clock the quiet-window math compares against (both
// "now-ish" in production; tests pass distinct values deliberately).
func (h *Handler) ensureConversation(ctx context.Context, tx pgx.Tx, ev events.Event, externalID string, displayName *string) (ensured, error) {
	return ensureConversation(ctx, tx, ev.TenantID, ev.ChannelAccountID, externalID, displayName, ev.ReceivedAt, h.Debouncer.Clock.Now())
}

func ensureConversation(ctx context.Context, tx pgx.Tx, tenantID, channelAccountID uuid.UUID, externalID string, displayName *string, arrival, now time.Time) (ensured, error) {
	if externalID == "" {
		return ensured{}, errors.New("orchestrator: empty external_id")
	}
	identity := channelAccountID.String() + ":" + externalID
	// 64-bit hashtextextended key (not the 32-bit hashtext): unrelated
	// identities colliding at 32 bits would otherwise block each other.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))", identity); err != nil {
		return ensured{}, fmt.Errorf("orchestrator: customer identity lock: %w", err)
	}

	customerID, err := upsertCustomer(ctx, tx, tenantID, channelAccountID, externalID, displayName)
	if err != nil {
		return ensured{}, err
	}

	// The customer's latest conversation, whatever its state (T9's Flow B
	// rule reads the row the previous turn settled on — the earliest open one
	// grew multiple simultaneous singles once terminal transitions landed).
	var (
		convID    uuid.UUID
		stateName string
		stateBlob []byte
	)
	err = tx.QueryRow(ctx, `
		SELECT id, state_name, COALESCE(state, '{}'::jsonb) AS state
		FROM conversations
		WHERE tenant_id = $1 AND customer_id = $2
		ORDER BY created_at DESC, id DESC
		LIMIT 1`, tenantID, customerID).Scan(&convID, &stateName, &stateBlob)
	switch {
	case err == nil:
		if !TerminalStates()[State(stateName)] {
			return ensured{convID, customerID, false}, nil
		}
		// escalated is terminal — but a message inside the conversation's
		// §7.4 quiet window is Recorded on it (no turn): reuse it only there.
		if State(stateName) == StateEscalated {
			quiet, err := quietWindowOpen(ctx, tx, tenantID, stateBlob, now)
			if err != nil {
				return ensured{}, err
			}
			if quiet {
				return ensured{convID, customerID, false}, nil
			}
		}
	case errors.Is(err, pgx.ErrNoRows):
		// no conversation yet — create below
	default:
		return ensured{}, fmt.Errorf("orchestrator: find conversation: %w", err)
	}

	created_, err := createConversation(ctx, tx, tenantID, customerID, arrival)
	if err != nil {
		return ensured{}, err
	}
	return ensured{convID: created_, customerID: customerID, created: true}, nil
}

// EnsureCustomerAndConversation routes one inbound message (the exported
// store-level helper; underlying T9 routing in ensureConversation): upsert
// the customer under the identity lock and find (or create in 'new') the
// conversation the message belongs to. One `now` stamps creation AND reads
// the quiet window — the handler passes the two clocks separately.
func EnsureCustomerAndConversation(ctx context.Context, tx pgx.Tx, tenantID, channelAccountID uuid.UUID, externalID string, displayName *string, now time.Time) (uuid.UUID, bool, error) {
	e, err := ensureConversation(ctx, tx, tenantID, channelAccountID, externalID, displayName, now, now)
	if err != nil {
		return uuid.Nil, false, err
	}
	return e.convID, e.created, nil
}

// quietWindowOpen reports whether the escalated conversation's §7.4 handover
// quiet window is still open: escalated_at (the applier's clock; a row
// without one predates the rule) + handover.quiet_minutes (from the
// conversation's PINNED config, version 0 resolving to the active one — the
// same resolution the turn uses) — against the injected `now`.
func quietWindowOpen(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, stateBlob []byte, now time.Time) (bool, error) {
	var state map[string]any
	if err := json.Unmarshal(stateBlob, &state); err != nil {
		return false, fmt.Errorf("orchestrator: escalated conversation state unreadable: %w", err)
	}
	raw, _ := state["escalated_at"].(string)
	escUtc, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		// No anchor (a pre-T9 escalated row): the window is long over — Flow
		// B opens a fresh conversation rather than guessing an answer.
		return false, nil
	}
	version, pinned := stateInt(state, "config_version")
	if !pinned {
		version = 0 // agentcfg.Load resolves the ACTIVE version for 0
	}
	cfg, err := agentcfg.Load(ctx, tx, tenantID, version)
	if err != nil {
		return false, fmt.Errorf("orchestrator: load agent config for the quiet window: %w", err)
	}
	// A zero-length window closes immediately.
	return escUtc.Add(time.Duration(cfg.Handover.QuietMinutes) * time.Minute).After(now), nil
}

// createConversation inserts and mints the 'new' conversation row: the
// tenant's ACTIVE agent config version pins it at creation (§7.4; the turn
// reads it from conversations.state thereafter). Fails closed: no settings
// row means the turn retries rather than running with an unpinned config.
func createConversation(ctx context.Context, tx pgx.Tx, tenantID, customerID uuid.UUID, arrival time.Time) (uuid.UUID, error) {
	configVersion, err := ensureConfigPin(ctx, tx, tenantID)
	if err != nil {
		return uuid.Nil, err
	}
	stateJSON, err := json.Marshal(struct {
		ConfigVersion int `json:"config_version"`
	}{ConfigVersion: configVersion})
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: marshal config pin: %w", err)
	}
	var convID uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO conversations (tenant_id, customer_id, state_name, state, version, last_msg_at)
		VALUES ($1, $2, $3, $4, 0, $5)
		RETURNING id`, tenantID, customerID, StateNew, stateJSON, arrival).Scan(&convID); err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: create conversation: %w", err)
	}
	return convID, nil
}

// upsertCustomer inserts the customer or, on conflict, returns the existing
// row's id (INSERT ... DO NOTHING fires without a RETURNING row, so the
// second-if-no-row SELECT names tenant explicitly — A3-5).
func upsertCustomer(ctx context.Context, tx pgx.Tx, tenantID, channelAccountID uuid.UUID, externalID string, displayName *string) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO customers (tenant_id, channel_account_id, external_id, display_name)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, channel_account_id, external_id) DO NOTHING
		RETURNING id`, tenantID, channelAccountID, externalID, displayName).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("orchestrator: upsert customer: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT id FROM customers
		WHERE tenant_id = $1 AND channel_account_id = $2 AND external_id = $3`,
		tenantID, channelAccountID, externalID).Scan(&id); err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: load customer after missed upsert: %w", err)
	}
	return id, nil
}

// TryLock takes the conversation's transaction-scoped advisory lock without
// waiting: pg_try_advisory_xact_lock releases it automatically at COMMIT or
// ROLLBACK, so a snoozed turn both yields quickly and never holds the lock.
// The key is the 64-bit hashtextextended (not the 32-bit hashtext): at scale
// unrelated conversations would otherwise collide and snooze each other.
func TryLock(ctx context.Context, tx pgx.Tx, conversationID uuid.UUID) (bool, error) {
	var ok bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1::text, 0))", conversationID.String()).Scan(&ok); err != nil {
		return false, fmt.Errorf("orchestrator: advisory lock: %w", err)
	}
	return ok, nil
}

// Load reads the conversation without taking the row lock: for checks that do
// not need to serialize the turn. Turn writes still go through LoadForUpdate +
// Save, whose version check catches a concurrent move between a plain read and
// the save.
func Load(ctx context.Context, tx pgx.Tx, tenantID, conversationID uuid.UUID) (Conv, error) {
	var c Conv
	var stateBlob []byte
	err := tx.QueryRow(ctx, `
		SELECT id, tenant_id, customer_id, state_name, state, version
		FROM conversations
		WHERE tenant_id = $1 AND id = $2`, tenantID, conversationID).
		Scan(&c.ID, &c.TenantID, &c.CustomerID, &c.StateName, &stateBlob, &c.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, fmt.Errorf("orchestrator: conversation %s not found (tenant %s): %w", conversationID, tenantID, pgx.ErrNoRows)
	}
	if err != nil {
		return c, fmt.Errorf("orchestrator: load conversation: %w", err)
	}
	c.State = json.RawMessage(stateBlob)
	return c, nil
}

// LoadForUpdate reads the conversation and holds its row lock for the turn
// (SELECT ... FOR UPDATE): concurrent turns then queue at Postgres instead of
// racing, on top of the advisory lock's fast path. tenantID is named
// explicitly (A3-5) and the row inherits the transaction's app.tenant_id (RLS).
func LoadForUpdate(ctx context.Context, tx pgx.Tx, tenantID, conversationID uuid.UUID) (Conv, error) {
	var c Conv
	var stateBlob []byte
	err := tx.QueryRow(ctx, `
		SELECT id, tenant_id, customer_id, state_name, state, version
		FROM conversations
		WHERE tenant_id = $1 AND id = $2
		FOR NO KEY UPDATE`, tenantID, conversationID).
		Scan(&c.ID, &c.TenantID, &c.CustomerID, &c.StateName, &stateBlob, &c.Version)
	// The scan's own blob decides: checking c.State (never scanned) would
	// always read nil and hand every turn an EMPTY state — the tool merges
	// (quote, snapshot), the config pin and the handover window invisible.
	if stateBlob == nil {
		c.State = json.RawMessage("{}")
	} else {
		c.State = json.RawMessage(stateBlob)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return c, fmt.Errorf("orchestrator: conversation %s not found (tenant %s): %w", conversationID, tenantID, pgx.ErrNoRows)
	}
	if err != nil {
		return c, fmt.Errorf("orchestrator: load conversation: %w", err)
	}
	return c, nil
}

// Save applies a transition: it writes the state name and state blob and
// increments version, guarded by WHERE version = expected. On a concurrent
// change the WHERE matches nothing and Save returns ErrVersionConflict with
// nothing written (the caller lets its transaction roll back and retries).
// lastMsgAt updates the conversation's last message timestamp.
func Save(ctx context.Context, tx pgx.Tx, tenantID, conversationID uuid.UUID, state State, stateJSON json.RawMessage, expectedVersion int32, lastMsgAt time.Time) error {
	if stateJSON == nil {
		stateJSON = json.RawMessage("{}")
	}
	tag, err := tx.Exec(ctx, `
		UPDATE conversations
		SET state_name = $1, state = $2::jsonb, version = version + 1, last_msg_at = $3
		WHERE tenant_id = $4 AND id = $5 AND version = $6`,
		state, stateJSON, lastMsgAt, tenantID, conversationID, expectedVersion)
	if err != nil {
		return fmt.Errorf("orchestrator: save conversation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrVersionConflict
	}
	return nil
}
