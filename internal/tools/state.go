package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// decodeArgs unmarshals one tool call's arguments (the provider may send a
// JSON string or a missing body — both are invalid for a tool).
func decodeArgs(name string, raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return fmt.Errorf("tools: %s: empty arguments", name)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("tools: %s: invalid arguments: %v", name, err)
	}
	return nil
}

// numFloat converts a numeric(12,2) column to an engineering number for the
// JSON contracts (§7.2: prices are numbers in responses and totals).
func numFloat(n pgtype.Numeric) (float64, error) {
	if !n.Valid {
		return 0, nil
	}
	v, err := n.Float64Value()
	if err != nil {
		return 0, err
	}
	return round2(v.Float64), nil
}

// round2 keeps money at the numeric(12,2) resolution: a money sum of floats
// must not leak 1250.0000000002 into a contract field.
func round2(x float64) float64 {
	return math.Round(x*100) / 100
}

// saleUnit applies the §7.2 rule: the sale price wins when one is set,
// otherwise the regular price.
func saleUnit(price float64, salePrice *float64) float64 {
	if salePrice != nil {
		return *salePrice
	}
	return price
}

// priceEntry is one A3-6 snapshot variant — exactly the numbers
// order_commit reads (and the ONLY price source it accepts; the request
// carries no prices).
type priceEntry struct {
	Price     float64  `json:"price"`
	SalePrice *float64 `json:"sale_price,omitempty"`
}

// snapshotType is the conversations.state.price_snapshot merge key
// ({variant_id: {price, sale_price}}), A3-6.
type snapshotType map[string]priceEntry

// readState decodes the conversation's state blob inside the caller's
// transaction (tools write it with merges in the same transaction, so this
// read always sees the state the turn has built up — earlier tool results
// included, T9).
func readState(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID) (map[string]any, error) {
	blob, err := db.New(tx).GetConversationState(ctx, db.GetConversationStateParams{TenantID: tenantID, ID: convID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("tools: conversation %s not found (tenant %s)", convID, tenantID)
	}
	if err != nil {
		return nil, fmt.Errorf("tools: read conversation state: %w", err)
	}
	state := map[string]any{}
	if err := json.Unmarshal(blob, &state); err != nil {
		return nil, fmt.Errorf("tools: conversation state unreadable: %w", err)
	}
	return state, nil
}

// stateVersion is the conversation's pinned config version
// (conversations.state.config_version, §7.4). missing reports whether the pin
// is absent — a pre-T15 conversation; agentcfg.Load then resolves version 0
// to the tenant's ACTIVE version (the same resolution as the orchestrator's
// turn).
func stateVersion(state map[string]any) (version int, missing bool) {
	raw, ok := state["config_version"]
	if !ok {
		return 0, true
	}
	switch n := raw.(type) {
	case float64:
		return int(n), n < 1
	case json.Number:
		f, err := n.Float64()
		return int(f), err != nil || f < 1
	}
	return 0, true
}

// readSnapshot pulls the A3-6 price snapshot out of a state map. Absent
// snapshot: an empty one (order_commit refuses on an empty lookup instead).
func readSnapshot(state map[string]any, key string) snapshotType {
	snap := snapshotType{}
	if raw, ok := state[key]; ok {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &snap)
		}
	}
	return snap
}

// mergeStateKey merges ONE top-level key into conversations.state: the row's
// other keys — the config pin especially — survive untouched (T15 rule).
// Zero rows means the conversation row vanished under this tenant (RLS
// guarantees the tenant named its own): a hard error, not a silent skip.
func mergeStateKey(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, key string, value any) error {
	blob, err := json.Marshal(map[string]any{key: value})
	if err != nil {
		return fmt.Errorf("tools: encode state merge: %w", err)
	}
	n, err := db.New(tx).MergeConversationState(ctx, db.MergeConversationStateParams{
		TenantID: tenantID, StateMerge: blob, ID: convID,
	})
	if err != nil {
		return fmt.Errorf("tools: merge conversation state: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("tools: conversation %s not found while merging state (tenant %s)", convID, tenantID)
	}
	return nil
}

// clearStateKey removes ONE top-level key from conversations.state (a failed
// checkout_collect must never leave a stale quote as a guardrail source).
func clearStateKey(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, key string) error {
	n, err := db.New(tx).ClearConversationStateKey(ctx, db.ClearConversationStateKeyParams{
		TenantID: tenantID, StateKey: key, ID: convID,
	})
	if err != nil {
		return fmt.Errorf("tools: clear conversation state key: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("tools: conversation %s not found while clearing state (tenant %s)", convID, tenantID)
	}
	return nil
}
