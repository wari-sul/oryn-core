package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
)

// guardrailStateKeys are the conversations.state keys whose content passes
// through as guardrail sources: the A3-6 price snapshot and the latest
// checkout_collect quote. T9 persists them (and a failed checkout_collect
// clears the quote) — in T7 they are usually absent and nothing is read
// except these keys, so a reply can never borrow numbers from unrelated
// state (such as the config pin).
var guardrailStateKeys = []string{"price_snapshot", "quote", "price"}

// pinnedConfig resolves the conversation's config version (§7.4) and loads
// the pinned agent config inside the turn's transaction: the version recorded
// in conversations.state at creation; a pre-T15 conversation without a pin
// reads the tenant's ACTIVE version once, here at the turn's start, and the
// resolved pin is written back with the turn's outcome (T15 rule). Fails
// closed: no settings row means the turn retries rather than running with an
// unpinned config.
func pinnedConfig(ctx context.Context, tx pgx.Tx, ev events.Event, state map[string]any) (agentcfg.Config, int, bool, error) {
	version, pinned := stateInt(state, "config_version")
	if !pinned {
		active, err := db.New(tx).GetActiveConfigVersion(ctx, ev.TenantID)
		if err != nil {
			return agentcfg.Config{}, 0, false, fmt.Errorf("orchestrator: resolve active config version: %w", err)
		}
		version = int(active)
	}
	cfg, err := agentcfg.Load(ctx, tx, ev.TenantID, version)
	if err != nil {
		return agentcfg.Config{}, 0, false, fmt.Errorf("orchestrator: load agent config v%d: %w", version, err)
	}
	return cfg, version, pinned, nil
}

// agentTurn is one agent runtime run: the pinned config's prompt, the
// provider loop with the REAL tool registry (T8), the guardrail, and the
// re-read row state the tools merged or moved — all inside the turn's own
// transaction. freshState carries the conversation state as a MAP (the row is
// the truth: a tool's merges — the A3-6 snapshot, the quote — and the
// resolved config pin are in there); movedByTurn says the turn's own tools
// MOVED the row (an escalate applier's machine application): such a row
// already carries its final state and version, so the flow must not save
// again on top of it.
type agentTurn struct {
	result      agent.TurnResult
	freshState  map[string]any
	movedByTurn bool
	movedTo     State
}

func (h *Handler) runAgentTurn(ctx context.Context, tx pgx.Tx, ev events.Event, msg events.MessageIn, conv Conv, cfg agentcfg.Config, version int) (*agentTurn, error) {
	// Guardrail sources from state (§8 T7: may be absent — pass through what
	// exists): the A3-6 price snapshot and the current quote.
	var state map[string]any
	if err := json.Unmarshal(conv.State, &state); err != nil {
		return nil, fmt.Errorf("orchestrator: conversation state unreadable: %w", err)
	}
	var sources []string
	for _, key := range guardrailStateKeys {
		if raw, ok := state[key]; ok {
			if b, err := json.Marshal(raw); err == nil {
				sources = append(sources, string(b))
			}
		}
	}

	// The turn: prompt from the pinned config, provider loop, the registry —
	// all four LLM-visible tools run through the turn's transaction; escalate
	// changes state through this very handler's machine applier (the frozen
	// §7.3 names stay in this package).
	registry := h.registry
	if registry == nil { // direct-constructed handlers (older tests) still get the real tools
		registry = tools.NewRegistry(h.escalateViaMachine)
	}
	result, err := h.TurnRunner.Run(ctx, cfg,
		[]providers.Message{{Role: providers.RoleUser, Content: msg.Text}},
		registry.Execute, sources, agent.CallContext{
			Tx: tx, TenantID: ev.TenantID, ConvID: conv.ID,
		})
	if err != nil {
		return nil, fmt.Errorf("orchestrator: agent turn (config v%d): %w", version, err)
	}

	// Re-read the conversation row inside this transaction: the turn's tools
	// may have merged state (price snapshot, quote) or MOVED the row entirely
	// (an escalate). Either way the row is the truth — the pre-tool copy
	// loses the merges, and a moved row must not be saved again on top of.
	fresh, err := Load(ctx, tx, ev.TenantID, conv.ID)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: reload conversation after turn: %w", err)
	}
	var freshState map[string]any
	if err := json.Unmarshal(fresh.State, &freshState); err != nil {
		return nil, fmt.Errorf("orchestrator: conversation state unreadable after turn: %w", err)
	}
	// The resolved pin is restored for pre-T15 rows; pinned rows keep what
	// the tools merged (mergeStateKey never rewrites the pin, and the map is
	// the unmarshal of the row blob that carries it).
	if _, present := freshState["config_version"]; !present {
		freshState["config_version"] = version
	}
	if fresh.StateName != conv.StateName {
		// This transaction moved the row during the turn: its state and
		// version bump stand (escalate); the flow skips its own save.
		return &agentTurn{result: result, freshState: freshState, movedByTurn: true, movedTo: fresh.StateName}, nil
	}
	return &agentTurn{result: result, freshState: freshState}, nil
}

// insertAgentTurn writes the turn's record row (§6 agent_turns) inside the
// outcome transaction: the request messages (system prompt included), the
// prompt hash, the tool calls, the guardrail verdict, the reply and the
// accounting, plus in_message_ids — the batch of inbound message rows this
// turn answered (T9 fills it from the messages persistence).
func insertAgentTurn(ctx context.Context, tx pgx.Tx, ev events.Event, conv Conv,
	configVersion int, inMessageIDs []uuid.UUID, stateBefore, stateAfter string, result agent.TurnResult) (uuid.UUID, error) {
	if inMessageIDs == nil {
		// A legacy turn owns no message rows: an empty ARRAY (not SQL NULL)
		// keeps cardinality reads well-defined.
		inMessageIDs = []uuid.UUID{}
	}
	request, err := json.Marshal(result.Request)
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: encode turn request: %w", err)
	}
	toolCalls, err := json.Marshal(result.ToolCalls)
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: encode turn tool calls: %w", err)
	}
	plain := func(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
	clamp := func(v int64) pgtype.Int4 { return pgtype.Int4{Int32: int32(min(v, int64(1<<31-1))), Valid: true} }
	var turnID uuid.UUID
	turnID, err = db.New(tx).InsertAgentTurn(ctx, db.InsertAgentTurnParams{
		TenantID:           ev.TenantID,
		ConversationID:     conv.ID,
		InMessageIds:       inMessageIDs,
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
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("orchestrator: insert agent_turns row: %w", err)
	}
	return turnID, nil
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
