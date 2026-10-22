package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/agent/providers"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store/db"
)

// guardrailStateKeys are the conversations.state keys whose content passes
// through as guardrail sources: the A3-6 price snapshot and the latest
// checkout_collect quote. T9 owns persisting them (and clears a quote when
// checkout_collect fails) — in T7 they are usually absent and nothing is
// read except these keys, so a reply can never borrow numbers from unrelated
// state (such as the config pin).
var guardrailStateKeys = []string{"price_snapshot", "quote", "price"}

// notYetImplementedExecutor is T7's tool executor: every tool call is
// recorded and answered with the canned stub result (T8 registers the real
// tools; the §7.2 tool list handed to the provider stays EMPTY until then,
// so the only model able to hit this stub lives in tests).
var notYetImplementedExecutor agent.Executor = func(ctx context.Context, name string, args json.RawMessage) (string, error) {
	return fmt.Sprintf("tool %s is not yet implemented — T8 registers the real tools", name), nil
}

// turnState is what the T7 turn hands back to the handler's outcome writes.
type turnState struct {
	// result is the turn's record (already guardrail-checked), for logging.
	result agent.TurnResult
	// stateJSON merges the conversation's EXISTING state keys (the config
	// pin especially — T15 follow-up: merge, never replace) and restores the
	// pin when the conversation pre-dates T15's pinning.
	stateJSON json.RawMessage
	// configVersion is the turn's pinned version for agent_turns.
	configVersion int
}

// runAgentTurn resolves the conversation's pinned config (§7.4: the version
// recorded in conversations.state at creation; a pre-T15 conversation
// without a pin reads the tenant's ACTIVE version once, here at the turn's
// start, and the resolved pin is written with the same outcome
// transaction), builds the prompt, runs the provider loop with the stub
// executor, applies the guardrail and inserts the agent_turns row — all
// inside the turn's own transaction. stateAfter is the §7.3 name the
// conversation moves to in this same outcome (the frozen state machine owns
// the move — the agent runtime never does; §4 rule 5).
func (h *Handler) runAgentTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv, stateAfter State) (turnState, error) {
	out := turnState{configVersion: -1}

	var state map[string]any
	if len(conv.State) > 0 {
		if err := json.Unmarshal(conv.State, &state); err != nil {
			return out, fmt.Errorf("orchestrator: conversation state unreadable: %w", err)
		}
	}
	if state == nil {
		state = map[string]any{}
	}

	// The pinned config version: conversations.state.config_version; a
	// conversation created before T15 carries no pin and reads the tenant's
	// ACTIVE version (resolved once, at the turn's start, §7.4).
	version, pinned := stateInt(state, "config_version")
	if !pinned {
		active, err := db.New(tx).GetActiveConfigVersion(ctx, ev.TenantID)
		if err != nil {
			return out, fmt.Errorf("orchestrator: resolve active config version: %w", err)
		}
		version = int(active)
	}
	cfg, err := agentcfg.Load(ctx, tx, ev.TenantID, version)
	if err != nil {
		return out, fmt.Errorf("orchestrator: load agent config v%d: %w", version, err)
	}

	// Guardrail sources from state (§8 T7: may be absent — pass through what
	// exists): the A3-6 price snapshot and the current quote.
	var sources []string
	for _, key := range guardrailStateKeys {
		if raw, ok := state[key]; ok {
			if b, err := json.Marshal(raw); err == nil {
				sources = append(sources, string(b))
			}
		}
	}

	// The turn: prompt from the pinned config, provider loop, stub executor.
	result, err := h.TurnRunner.Run(ctx, cfg,
		[]providers.Message{{Role: providers.RoleUser, Content: msg.Text}},
		notYetImplementedExecutor, sources)
	if err != nil {
		return out, fmt.Errorf("orchestrator: agent turn (config v%d): %w", version, err)
	}

	// One agent_turns row per turn (§6) — the debug pane's record; T9 fills
	// in_message_ids from the batch's persisted messages and adds the
	// outbound message and the message.out enqueue to this same outcome.
	if err := insertAgentTurn(ctx, tx, ev, conv, version, string(conv.StateName), string(stateAfter), result); err != nil {
		return out, err
	}

	// Merge, never replace (T15 follow-up): the existing state keys survive —
	// the resolved pin is restored here when it was missing.
	out.result = result
	out.configVersion = version
	if !pinned {
		state["config_version"] = version
	}
	blob, err := json.Marshal(state)
	if err != nil {
		return out, fmt.Errorf("orchestrator: marshal merged state: %w", err)
	}
	out.stateJSON = blob
	return out, nil
}

// insertAgentTurn writes the turn's record row (§6 agent_turns) inside the
// outcome transaction: the request messages (system prompt included), the
// prompt hash, the tool calls, the guardrail verdict, the reply and the
// accounting.
func insertAgentTurn(ctx context.Context, tx pgx.Tx, ev events.Event, conv Conv,
	configVersion int, stateBefore, stateAfter string, result agent.TurnResult) error {
	request, err := json.Marshal(result.Request)
	if err != nil {
		return fmt.Errorf("orchestrator: encode turn request: %w", err)
	}
	toolCalls, err := json.Marshal(result.ToolCalls)
	if err != nil {
		return fmt.Errorf("orchestrator: encode turn tool calls: %w", err)
	}
	plain := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	clamp := func(v int64) pgtype.Int4 { return pgtype.Int4{Int32: int32(min(v, int64(1<<31-1))), Valid: true} }
	if err := db.New(tx).InsertAgentTurn(ctx, db.InsertAgentTurnParams{
		TenantID:           ev.TenantID,
		ConversationID:     conv.ID,
		InMessageIds:       []uuid.UUID{}, // the batch's messages — T9 persists inbound
		ConfigVersion:      pgtype.Int4{Int32: int32(configVersion), Valid: configVersion > 0},
		Provider:           plain(result.Provider),
		Model:              plain(result.Model),
		SystemPromptSha256: plain(result.SystemPromptSHA256),
		Request:            request,
		StateBefore:        plain(stateBefore),
		StateAfter:         plain(stateAfter),
		ToolCalls:          toolCalls,
		Guardrail:          marshalGuardrail(result.Guardrail),
		ReplyText:          plain(result.Reply),
		LatencyMs:          clamp(result.LatencyMS),
		PromptTokens:       clamp(int64(result.PromptTokens)),
		CompletionTokens:   clamp(int64(result.CompletionTokens)),
	}); err != nil {
		return fmt.Errorf("orchestrator: insert agent_turns row: %w", err)
	}
	return nil
}

// marshalGuardrail encodes the guardrail verdict (nil → the explicit
// {"tripped": false}, so a NULL never reads as "unknown" in the debug pane).
func marshalGuardrail(g map[string]any) []byte {
	b, err := json.Marshal(g)
	if err != nil || b == nil {
		return []byte(`{"tripped": false}`)
	}
	return b
}

// stateInt reads an integer stored in the state blob (encoding/json decodes
// every JSON number as float64).
func stateInt(state map[string]any, key string) (int, bool) {
	v, ok := state[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), n >= 1
	case json.Number:
		f, err := n.Float64()
		return int(f), err == nil && f >= 1
	}
	return 0, false
}
