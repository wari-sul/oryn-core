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
	"github.com/wari-sul/orhis-agent-v2-backend/internal/tools"
)

// guardrailStateKeys are the conversations.state keys whose content passes
// through as guardrail sources: the A3-6 price snapshot and the latest
// checkout_collect quote. T9 owns persisting them (and clears a quote when
// checkout_collect fails) — in T7 they are usually absent and nothing is
// read except these keys, so a reply can never borrow numbers from unrelated
// state (such as the config pin).
var guardrailStateKeys = []string{"price_snapshot", "quote", "price"}

// turnState is what the turn hands back to the handler's outcome writes.
type turnState struct {
	// result is the turn's record (already guardrail-checked), for logging.
	result agent.TurnResult
	// stateJSON is the conversation's state WITH this turn's tool writes
	// (the A3-6 snapshot, the quote) and the resolved config pin restored —
	// re-read from the row inside the outcome transaction, never rebuilt
	// from the turn's pre-tool copy: a tool merge that the save would
	// otherwise overwrite.
	stateJSON json.RawMessage
	// configVersion is the turn's pinned version for agent_turns.
	configVersion int
	// movedByTurn is set when the turn's own tools moved the conversation
	// row inside this transaction (an escalate applier's machine
	// application): the row already carries the final state and version, so
	// the handler must not save again on top of it.
	movedByTurn bool
	movedTo     State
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

	// The turn: prompt from the pinned config, provider loop, the REAL tool
	// registry (T8) — all four LLM-visible tools run through the turn's
	// transaction; escalate changes state through this very handler's
	// machine applier (the frozen §7.3 names stay in this package).
	registry := tools.NewRegistry(h.escalateViaMachine)
	result, err := h.TurnRunner.Run(ctx, cfg,
		[]providers.Message{{Role: providers.RoleUser, Content: msg.Text}},
		registry.Execute, sources, agent.CallContext{
			Tx: tx, TenantID: ev.TenantID, ConvID: conv.ID,
		})
	if err != nil {
		return out, fmt.Errorf("orchestrator: agent turn (config v%d): %w", version, err)
	}

	// Re-read the conversation row inside this transaction: the turn's
	// tools may have merged state (price snapshot, quote) or MOVED the row
	// entirely (an escalate). Either way the row is the truth — the
	// pre-tool copy loses the merges, and a moved row must not be saved
	// again on top of.
	fresh, err := Load(ctx, tx, ev.TenantID, conv.ID)
	if err != nil {
		return out, fmt.Errorf("orchestrator: reload conversation after turn: %w", err)
	}

	// One agent_turns row per turn (§6) — the debug pane's record; T9 fills
	// in_message_ids from the batch's persisted messages and adds the
	// outbound message and the message.out enqueue to this same outcome.
	// state_after is the state the outcome ends in: the handler's machine
	// move (stateAfter), or the turn's own application when it moved the
	// row itself (an escalate mid-turn).
	stateFinal := stateAfter
	if fresh.StateName != conv.StateName {
		stateFinal = fresh.StateName
	}
	if err := insertAgentTurn(ctx, tx, ev, conv, version, string(conv.StateName), string(stateFinal), result); err != nil {
		return out, err
	}

	out.result = result
	out.configVersion = version
	if fresh.StateName != conv.StateName {
		// This transaction moved the row during the turn: its state and
		// version bump stand (escalate); the handler skips its own save.
		out.movedByTurn = true
		out.movedTo = fresh.StateName
		out.stateJSON = fresh.State
		return out, nil
	}

	// The state for the handler's save: the row's CURRENT blob (tool merges
	// intact), with the resolved pin restored when the conversation
	// pre-dates T15's pinning.
	var freshState map[string]any
	if err := json.Unmarshal(fresh.State, &freshState); err != nil {
		return out, fmt.Errorf("orchestrator: conversation state unreadable after turn: %w", err)
	}
	if !pinned {
		freshState["config_version"] = version
	}
	blob, err := json.Marshal(freshState)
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
