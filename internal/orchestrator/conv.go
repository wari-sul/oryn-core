package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Conv is one row of conversations, loaded for a turn.
type Conv struct {
	ID          uuid.UUID
	TenantID    uuid.UUID
	CustomerID  uuid.UUID
	StateName   State
	State       json.RawMessage
	Version     int32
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

func EnsureCustomerAndConversation(ctx context.Context, tx pgx.Tx, tenantID, channelAccountID uuid.UUID, externalID string, displayName *string, now time.Time) (conversationID uuid.UUID, created bool, err error) {
	if externalID == "" {
		return uuid.Nil, false, errors.New("orchestrator: empty external_id")
	}
	identity := channelAccountID.String() + ":" + externalID
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1::text))", identity); err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: customer identity lock: %w", err)
	}

	customerID, err := upsertCustomer(ctx, tx, tenantID, channelAccountID, externalID, displayName)
	if err != nil {
		return uuid.Nil, false, err
	}

	err = tx.QueryRow(ctx, `
		SELECT id FROM conversations
		WHERE tenant_id = $1 AND customer_id = $2
		  AND state_name NOT IN ('confirmed', 'closed_soldout', 'escalated', 'closed_timeout')
		ORDER BY created_at, id
		LIMIT 1`, tenantID, customerID).Scan(&conversationID)
	switch {
	case err == nil:
		return conversationID, false, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, false, fmt.Errorf("orchestrator: find open conversation: %w", err)
	}

	// A new conversation pins the tenant's active agent config version at
	// creation (§7.4); conversations exist only for seeded tenants, so a
	// missing row fails the turn instead of creating an unpinned conversation.
	configVersion, err := ensureConfigPin(ctx, tx, tenantID)
	if err != nil {
		return uuid.Nil, false, err
	}
	stateJSON, err := json.Marshal(struct {
		ConfigVersion int `json:"config_version"`
	}{ConfigVersion: configVersion})
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: marshal config pin: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO conversations (tenant_id, customer_id, state_name, state, version, last_msg_at)
		VALUES ($1, $2, $3, $4, 0, $5)
		RETURNING id`, tenantID, customerID, StateNew, stateJSON, now).Scan(&conversationID); err != nil {
		return uuid.Nil, false, fmt.Errorf("orchestrator: create conversation: %w", err)
	}
	return conversationID, true, nil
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
func TryLock(ctx context.Context, tx pgx.Tx, conversationID uuid.UUID) (bool, error) {
	var ok bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext($1::text))", conversationID.String()).Scan(&ok); err != nil {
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
		FOR UPDATE`, tenantID, conversationID).
		Scan(&c.ID, &c.TenantID, &c.CustomerID, &c.StateName, &stateBlob, &c.Version)
	if c.State == nil {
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
