package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// escalate — §7.2: request {reason, summary}; response {ok}. The stub tool of
// the card: it hands the conversation to a person by applying the §7.3
// escalated transition — via the applier the ORCHESTRATOR wires into the
// registry (the state machine owns commerce state, §4 rule 5; the frozen
// names live in internal/orchestrator, so the applier is injected instead of
// an import: orchestrator → tools stays one-way). Already-terminal
// conversations answer {ok} without a transition, per the T8 card.
func escalateTool(apply EscalateApplier, ctx context.Context, tx pgx.Tx, tenantID, convID uuid.UUID, args json.RawMessage) (string, error) {
	var a struct {
		Reason  string `json:"reason"`
		Summary string `json:"summary"`
	}
	if err := decodeArgs(ToolEscalate, args, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Reason) == "" || strings.TrimSpace(a.Summary) == "" {
		return "", fmt.Errorf("tools: escalate: reason and summary are required")
	}
	if apply == nil {
		return "", fmt.Errorf("tools: escalate: no state applier wired (the orchestrator owns the escalated transition)")
	}
	if _, err := apply(ctx, tx, tenantID, convID); err != nil {
		return "", fmt.Errorf("tools: escalate: %w", err)
	}
	return `{"ok":true}`, nil
}
