package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// DefaultMaxSteps is the tool-call loop's step budget: one Complete call
// counts one step. A provider that keeps asking for tool calls is cut off
// with Truncated: true and what it produced so far.
const DefaultMaxSteps = 8

// Executor runs one tool call — the real tool registry in T8's wiring. The
// T8 signature extension gives the executor the turn's transaction and
// conversation context: state-persisting tools (the A3-6 price snapshot, the
// checkout quote, order_commit) write through the SAME transaction the turn
// commits with, atomically with agent_turns. The result string becomes the
// tool-role message's content.
type Executor func(
	ctx context.Context,
	// tx is the caller's already tenant-scoped transaction (the tool never
	// commits it).
	tx pgx.Tx,
	tenantID, convID uuid.UUID,
	name string,
	args json.RawMessage,
) (result string, err error)

// ToolRunner is the loop-side shape the runner binds the Executor to (the
// runner carries the per-turn CallContext into it).
type ToolRunner func(ctx context.Context, name string, args json.RawMessage) (result string, err error)

// CallContext is the per-turn context the runner hands the executor with:
// everything the tools need that is not the call itself.
type CallContext struct {
	Tx               pgx.Tx
	TenantID, ConvID uuid.UUID
}

// ToolCallRecord is one executed tool call as it lands in the turn result
// and in agent_turns.tool_calls.
type ToolCallRecord struct {
	Name       string          `json:"name"`
	Args       json.RawMessage `json:"args"`
	Result     string          `json:"result"`
	DurationMS int64           `json:"ms"`
}

// TurnResult is one agent turn's full outcome: what the provider said, what
// tools ran and took, the guardrail's verdict, and everything agent_turns
// records (§6).
type TurnResult struct {
	// Reply is the final customer-facing text — the guardrail-fixed text when
	// it tripped (checked by the Runner).
	Reply string
	// Truncated is true when maxSteps ran out before the provider stopped
	// asking for tool calls; Reply is then the last text (often empty) and
	// the caller decides what to answer.
	Truncated bool

	ToolCalls []ToolCallRecord
	Guardrail map[string]any

	Provider string
	Model    string

	LatencyMS        int64
	PromptTokens     int
	CompletionTokens int

	SystemPromptSHA256 string
	Request            []providers.Message
}

// RunTurn runs the tool-call loop (T7): starts with the prompt messages;
// each step calls the provider once, appends the assistant message, invokes
// the executor for every tool call and appends the tool-result messages;
// stops when the provider returns no tool calls (the final text) or after
// maxSteps steps (Truncated: true, with whatever exists). maxSteps <= 0
// means DefaultMaxSteps.
//
// RunTurn does NOT run the guardrail — the Runner applies it over the whole
// set of sources after the loop. Latency/tokens/name fields are left to the
// caller to enrich.
func RunTurn(ctx context.Context, p providers.Provider, tools []providers.ToolDef, maxSteps int, msgs []providers.Message, ex ToolRunner) (TurnResult, error) {
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}
	res := TurnResult{}
	msgs = append([]providers.Message(nil), msgs...) // never mutate the caller's prompt
	for step := 0; step < maxSteps; step++ {
		resp, err := p.Complete(ctx, msgs, tools)
		if err != nil {
			return res, fmt.Errorf("agent: provider %s (step %d): %w", providerName(p, res), step+1, err)
		}
		res.PromptTokens += resp.Tokens.Prompt
		res.CompletionTokens += resp.Tokens.Completion

		if len(resp.ToolCalls) == 0 {
			msgs = append(msgs, providers.Message{Role: providers.RoleAssistant, Content: resp.Text})
			res.Reply = resp.Text
			res.Request = msgs
			return res, nil
		}

		assistant := providers.Message{Role: providers.RoleAssistant, Content: resp.Text, ToolCalls: resp.ToolCalls}
		msgs = append(msgs, assistant)
		for _, tc := range resp.ToolCalls {
			record := ToolCallRecord{Name: tc.Name, Args: json.RawMessage(tc.Arguments)}
			start := time.Now()
			result, err := ex(ctx, tc.Name, tc.Arguments)
			record.DurationMS = time.Since(start).Milliseconds()
			if err != nil {
				// A tool error is itself a recorded tool result (the provider
				// sees the error message and phrases around it) — the loop
				// keeps going.
				result = "error: " + err.Error()
			}
			record.Result = result
			res.ToolCalls = append(res.ToolCalls, record)
			msgs = append(msgs, providers.Message{
				Role:       providers.RoleTool,
				Content:    result,
				ToolCallID: tc.ID,
				Name:       tc.Name,
			})
		}
	}
	res.Truncated = true
	res.Request = msgs
	return res, nil
}

// providerName is used in a loop error before the runner enriched the result.
func providerName(p providers.Provider, res TurnResult) string {
	if res.Provider != "" {
		return res.Provider
	}
	if named, ok := p.(interface{ String() string }); ok {
		return named.String()
	}
	return fmt.Sprintf("%T", p)
}
