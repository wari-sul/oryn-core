package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
)

// Runner is the per-turn agent execution the orchestrator handler hangs off
// the (already serialized and debounced) batch: it builds the prompt from
// the conversation's pinned config, runs the provider loop, applies the
// guardrail over every source, and returns the turn's full record for the
// agent_turns row. Immutable after construction — handler runs are
// concurrent, so a Runner must carry no per-turn state.
type Runner struct {
	Provider providers.Provider
	// Tools are the tool definitions offered to the provider. T8 registers
	// the real tools (tools.VisibleTools) — order_commit is NEVER offered to
	// the model (§7.2 A3-6).
	Tools []providers.ToolDef
	// MaxSteps caps the loop (0 → DefaultMaxSteps).
	MaxSteps int

	// ProviderName ("fake"/"deepseek") and Model name the turn for
	// agent_turns.
	ProviderName string
	Model        string
}

// Run performs one turn: cfg is the conversation's pinned config, history
// the prompt-side messages that are NOT the system prompt (the last user
// message in T7's wiring; T9 adds persisted history), ex the tool executor
// (the T8 registry; its CallContext carries the turn's transaction and
// conversation), and extraSources guardrail sources that pass through from
// conversations.state (the quote and A3-6 price snapshot may be absent in
// T7 — what exists is passed).
func (r *Runner) Run(ctx context.Context, cfg agentcfg.Config, history []providers.Message, ex Executor, extraSources []string, call CallContext) (TurnResult, error) {
	if r == nil || r.Provider == nil {
		return TurnResult{}, fmt.Errorf("agent: no provider configured")
	}
	msgs := BuildPrompt(cfg, history)
	sum := sha256.Sum256([]byte(msgs[0].Content))

	// Sources for the guardrail (§8 T7): the pinned config's flat delivery
	// charge is the ONE config figure a reply may quote (§7.4); the state
	// pass-throughs and every tool result join when they arrive (the
	// executor wrapper adds each result as it lands).
	live := make([]string, 0, len(extraSources)+1)
	live = append(live, SourceFee(cfg.Commerce.DeliveryCharge.Flat))
	live = append(live, extraSources...)
	start := time.Now()
	res, err := RunTurn(ctx, r.Provider, r.Tools, r.MaxSteps, msgs, func(ctx context.Context, name string, args json.RawMessage) (string, error) {
		result, err := ex(ctx, call.Tx, call.TenantID, call.ConvID, name, args)
		live = append(live, result)
		return result, err
	})
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		return res, err
	}
	res.Provider = r.ProviderName
	res.Model = r.Model
	res.SystemPromptSHA256 = hex.EncodeToString(sum[:])
	// res.Request is RunTurn's transcript (prompt + the whole loop) — the
	// runner only enriches it.

	// Guardrail over everything the reply could quote from: every tool
	// result's digits are already in live (the executor wrapper added them);
	// a claim with no source there replaces the WHOLE reply.
	fixed, tripped := CheckGuardrail(res.Reply, live)
	res.Guardrail = map[string]any{"tripped": tripped}
	if tripped {
		res.Guardrail["replaced_with"] = GuardrailFallbackText
		res.Reply = fixed
	}

	// No em dash ever reaches the customer, the stored message or the
	// transcript: normalise the final reply once, here, before the result
	// leaves the runner (the guardrail's fallback text included).
	res.Reply = StripEmDash(res.Reply)
	if n := len(res.Request); n > 0 && res.Request[n-1].Role == providers.RoleAssistant && len(res.Request[n-1].ToolCalls) == 0 {
		res.Request[n-1].Content = StripEmDash(res.Request[n-1].Content)
	}
	return res, nil
}
