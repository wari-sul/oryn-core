// Package providers defines the LLM-provider seam used by the agent runtime:
// a minimal standard OpenAI-shaped interface so the fake provider (tests, CI)
// and the DeepSeek provider (demos) share one turn loop.
package providers

import (
	"context"
	"encoding/json"
)

// Provider is one complete LLM call: it receives the whole message list
// (system first, the tool results included) and the tool definitions the
// provider may call, and returns the assistant's reply text and/or tool calls.
// Implementations own the transport; the runtime owns the loop (T8 registers
// the real tools — until then the production wiring passes no tools at all,
// and order_commit is never offered, §7.2 A3-6).
type Provider interface {
	Complete(ctx context.Context, msgs []Message, tools []ToolDef) (Response, error)
}

// Roles: "system" | "user" | "assistant" | "tool".
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ToolCall is one tool invocation the provider returned (OpenAI tool_calls
// shape; the deepseek server sends arguments as a JSON *string*, the fake
// provider sends a JSON object — both normalize to a raw JSON document here).
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Message is the standard OpenAI chat message: a system/user/assistant/tool
// turn. Tool results use RoleTool with ToolCallID (and Name) set; assistant
// messages that asked for tools carry ToolCalls. The JSON tags spell the
// OpenAI wire keys — agent_turns.request records this shape.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// Response is one Complete call's outcome.
type Response struct {
	Text      string
	ToolCalls []ToolCall

	// Tokens is the provider-reported usage (prompt/completion). The fake
	// provider reports zeros — the real counts are best-effort numbers, not a
	// guarantee.
	Tokens Tokens
}

// Tokens is the per-call usage accounting.
type Tokens struct {
	Prompt     int
	Completion int
}

// ToolDef is one tool definition handed to the provider (OpenAI function
// format on the wire: {name, description, parameters}).
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}
