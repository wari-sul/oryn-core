// Package tools (T8) implements the tool registry and the five sprint tools
// of BUILD-PLAN §7.2 (contracts FROZEN). Every tool runs inside the
// caller's already tenant-scoped transaction (the queue consumer / the
// handler's own turn transaction): reads and writes ride the same
// transaction so tool-committed effects (the A3-6 price snapshot, the
// checkout quote, order_commit's whole write set) commit atomically with
// whatever the caller is doing. Every query names its tenant explicitly
// (A3-5).
//
// order_commit is orchestrator-invoked and is NEVER returned by
// VisibleTools (§7.2 A3-6) — the LLM-visible set is exactly catalog_lookup,
// stock_check, checkout_collect and escalate.
package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// The five tool names (snake_case; function-calling APIs do not allow '.', §7.2).
const (
	ToolCatalogLookup   = "catalog_lookup"
	ToolStockCheck      = "stock_check"
	ToolCheckoutCollect = "checkout_collect"
	ToolOrderCommit     = "order_commit"
	ToolEscalate        = "escalate"
)

// CurrencyBDT is the Sprint 1 currency constant in §7.2 (quote and receipt).
const CurrencyBDT = "BDT"

// ToolFunc is one tool invocation: it receives the caller's transaction (the
// tool never commits it) and the conversation context, and returns the
// tool-role JSON string (an error string becomes the tool result the provider
// phrases around — agent.RunTurn).
type ToolFunc func(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, args json.RawMessage) (string, error)

// EscalateApplier applies the §7.3 escalated transition for one conversation
// inside the caller's transaction. It is injected at registry construction
// because the state machine itself lives in internal/orchestrator — the
// orchestrator wires its own machine access here, which keeps the imports
// one-way (orchestrator → tools). applied is false when the machine refuses
// (the conversation is already terminal or already escalated): the tool still
// answers {"ok":true}, per the T8 card.
type EscalateApplier func(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID) (applied bool, err error)

// Registry dispatches the five §7.2 tools. Immutable after construction —
// tool calls run concurrently inside the turn loop.
type Registry struct {
	tools    map[string]ToolFunc
	escalate EscalateApplier
}

// NewRegistry builds the registry with every registered tool. The escalate
// state applier is optional at construction (zero args → the escalate tool
// refuses with an error until wired); the orchestrator wiring always passes
// one.
func NewRegistry(escalate ...EscalateApplier) *Registry {
	r := &Registry{tools: map[string]ToolFunc{
		ToolCatalogLookup:   catalogLookup,
		ToolStockCheck:      stockCheck,
		ToolCheckoutCollect: checkoutCollect,
		ToolOrderCommit:     orderCommit,
	}}
	if len(escalate) > 0 && escalate[0] != nil {
		r.escalate = escalate[0]
		r.tools[ToolEscalate] = func(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, args json.RawMessage) (string, error) {
			return escalateTool(r.escalate, ctx, tx, tenantID, convID, args)
		}
	}
	if _, ok := r.tools[ToolEscalate]; !ok {
		r.tools[ToolEscalate] = func(ctx context.Context, _ pgx.Tx, _ uuid.UUID, _ uuid.UUID, _ json.RawMessage) (string, error) {
			return "", fmt.Errorf("tools: escalate: no state applier wired (the orchestrator owns the escalated transition)")
		}
	}
	return r
}

// Execute runs one tool call by name. An unknown name is an error — the
// runner records it as the tool result and the provider phrases around it.
func (r *Registry) Execute(ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, name string, args json.RawMessage) (string, error) {
	if r == nil {
		return "", fmt.Errorf("tools: nil registry")
	}
	fn, ok := r.tools[name]
	if !ok {
		return "", fmt.Errorf("tools: unknown tool %q", name)
	}
	return fn(ctx, tx, tenantID, convID, args)
}

// VisibleTools lists the LLM-visible tool definitions (§7.2): exactly the
// four customer-flow tools. order_commit is EXCLUDED — it is
// orchestrator-invoked and never offered to the provider (A3-6).
func VisibleTools() []providers.ToolDef {
	return []providers.ToolDef{
		{
			Name:        ToolCatalogLookup,
			Description: "Find a product in this store. With query_type=sku, look up exactly one variant by its full SKU (e.g. PJB-BLU-M); with query_type=text, search product titles. Returns the matched product and its variants with their prices. ALWAYS call this before stating any price.",
			Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query_type": {"type": "string", "enum": ["sku", "text"]},
    "sku": {"type": "string", "description": "the exact variant SKU, when query_type is sku"},
    "text": {"type": "string", "description": "words from the product title, when query_type is text"}
  },
  "required": ["query_type"]
}`),
		},
		{
			Name:        ToolStockCheck,
			Description: "Check the live stock count for one variant (by variant id, as returned by catalog_lookup). Returns the quantity available right now. Always check before promising availability.",
			Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "variant_id": {"type": "string", "format": "uuid"}
  },
  "required": ["variant_id"]
}`),
		},
		{
			Name:        ToolCheckoutCollect,
			Description: "Validate the customer's checkout details (name, phone, address, quantity, payment method) and compute the official quote server-side. Call it once you have all of the customer's details; state totals ONLY from the returned quote.",
			Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string"},
    "phone": {"type": "string", "description": "Bangladeshi mobile, e.g. 01712345678"},
    "address": {"type": "string"},
    "qty": {"type": "integer", "minimum": 1},
    "payment_method": {"type": "string", "description": "one of the payment methods the store config offers"}
  },
  "required": ["name", "phone", "address", "qty", "payment_method"]
}`),
		},
		{
			Name:        ToolEscalate,
			Description: "Hand this conversation over to a human agent. Provide a short reason and a summary of the conversation so far. The conversation goes to a person; do not quote prices or take orders afterwards.",
			Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "reason": {"type": "string"},
    "summary": {"type": "string"}
  },
  "required": ["reason", "summary"]
}`),
		},
	}
}
