package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

func toolResultSource(result string) string { return result }

// TestGuardrailBlocksFabricatedPrice (acceptance 2): a reply claiming
// "৳1,500" with no source carrying "1500" is replaced WHOLE by the fallback.
func TestGuardrailBlocksFabricatedPrice(t *testing.T) {
	reply := "Buy now! PJB-BLU-M is only ৳1,500 today — stock 99 pcs."
	// The catalog snapshot says 1290, the quote 1350, the fee 60: nothing
	// backs 1500 (and "99 pcs" is fabricated too).
	sources := []string{
		toolResultSource(`{"found":true,"variants":[{"sku":"PJB-BLU-M","price":"1850.00","sale_price":"1290.00"}]}`),
		`{"total":1350,"delivery_charge":60}`,
		SourceFee(60),
	}
	fixed, tripped := CheckGuardrail(reply, sources)
	if !tripped {
		t.Fatal("a fully fabricated price passed the guardrail")
	}
	if fixed != GuardrailFallbackText {
		t.Fatalf("fixed = %q, want the whole reply replaced with %q", fixed, GuardrailFallbackText)
	}

	// The claims the sources DO back sail through: 1290 from the snapshot,
	// 1350 from the quote, 60 from the config fee.
	ok, trip := CheckGuardrail("Sale price ৳1,290 today; with delivery the total is ৳1,350 (৳60 fee).", sources)
	if trip || ok != "Sale price ৳1,290 today; with delivery the total is ৳1,350 (৳60 fee)." {
		t.Fatalf("backed reply replaced: %q trip=%v", ok, trip)
	}
}

// TestGuardrailNestedDigits: a claim must be backed as digits, and a nested
// digit run must not accidentally whitewash an unbacked claim.
func TestGuardrailNestedDigits(t *testing.T) {
	// "৳1,500" vs sources whose digit runs (joined) contain 1500.
	if _, trip := CheckGuardrail("Only ৳1,500!", []string{"order 0985, price 1,500"}); trip {
		t.Fatal("digits-backed claim was rejected")
	}
	// "৳2,500" vs the same sources: "2500" is not a substring — reject.
	if _, trip := CheckGuardrail("Total ৳2,500", []string{"order 0985, price 1,500"}); !trip {
		t.Fatal("an unbacked claim passed (digits must match)")
	}
}

// TestGuardrailEmpty: no numeric claim, no trip, no change.
func TestGuardrailEmpty(t *testing.T) {
	text := "Assalamu Alaikum! Which variant would you like?"
	fixed, tripped := CheckGuardrail(text, nil)
	if tripped || fixed != text {
		t.Fatalf("plain greeting = (%q, %v), want unchanged", fixed, tripped)
	}
	fixed, tripped = CheckGuardrail("hi", nil)
	if tripped || fixed != "hi" {
		t.Fatalf("plain hi = (%q, %v), want unchanged", fixed, tripped)
	}
}

// alwaysCalls is the max-steps cutoff's provider: every Complete returns one
// more tool call, never text.
type alwaysCalls struct{ calls int }

func (p *alwaysCalls) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	p.calls++
	return providers.Response{ToolCalls: []providers.ToolCall{{
		ID:        "c" + string(rune('a'+p.calls)),
		Name:      "stock_check",
		Arguments: json.RawMessage(`{"variant_id":"v"}`),
	}}}, nil
}

// fakeExecutor records its calls.
type fakeExecutor struct {
	calls []string
}

func (e *fakeExecutor) run(ctx context.Context, name string, args json.RawMessage) (string, error) {
	e.calls = append(e.calls, name)
	return `{"ok":true,"qty_available":20}`, nil
}

// TestRunTurnMaxStepsCutoff (acceptance 3): a provider that never stops
// asking for tool calls stops after maxSteps with Truncated true.
func TestRunTurnMaxStepsCutoff(t *testing.T) {
	const max = 3
	p := &alwaysCalls{}
	ex := &fakeExecutor{}
	res, err := RunTurn(context.Background(), p, []providers.ToolDef{{Name: "stock_check"}}, max,
		[]providers.Message{{Role: providers.RoleUser, Content: "koto ase?"}}, ex.run)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Fatal("a never-ending provider ended without Truncated")
	}
	if p.calls != max {
		t.Errorf("provider called %d times, want %d", p.calls, max)
	}
	if len(res.ToolCalls) != max || len(ex.calls) != max {
		t.Fatalf("recorded %d/%d tool calls, want %d each", len(res.ToolCalls), len(ex.calls), max)
	}
	for i, tc := range res.ToolCalls {
		if tc.Name != "stock_check" {
			t.Errorf("record %d name = %s", i, tc.Name)
		}
		if got, _ := json.Marshal(tc.Args); string(got) != `{"variant_id":"v"}` {
			t.Errorf("record %d args = %s", i, got)
		}
		if tc.Result != `{"ok":true,"qty_available":20}` {
			t.Errorf("record %d result = %s", i, tc.Result)
		}
		if tc.DurationMS < 0 {
			t.Errorf("record %d duration = %d", i, tc.DurationMS)
		}
	}
}

// scriptedProvider is a minimal in-code script for the loop's happy path.
type scriptedProvider struct {
	steps []providers.Response
	n     int
}

func (p *scriptedProvider) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	if p.n >= len(p.steps) {
		return providers.Response{Text: "done"}, nil
	}
	r := p.steps[p.n]
	p.n++
	return r, nil
}

// TestRunTurnSequence: the exact tool/reply sequence of an in-code script
// goes through the loop once — tool call → executor → tool message →
// final text (acceptance 1's loop half).
func TestRunTurnSequence(t *testing.T) {
	p := &scriptedProvider{steps: []providers.Response{
		{ToolCalls: []providers.ToolCall{{ID: "t1", Name: "catalog_lookup", Arguments: json.RawMessage(`{"text":"panjabi"}`)}}},
		{ToolCalls: []providers.ToolCall{{ID: "t2", Name: "stock_check", Arguments: json.RawMessage(`{"variant_id":"v"}`)}}},
		{Text: "Good news — in stock!", Tokens: providers.Tokens{Prompt: 12, Completion: 7}},
	}}
	ex := &fakeExecutor{}
	res, err := RunTurn(context.Background(), p, []providers.ToolDef{{Name: "catalog_lookup"}, {Name: "stock_check"}}, 0,
		[]providers.Message{{Role: providers.RoleUser, Content: "PJB-BLU-M ase?"}}, ex.run)
	if err != nil {
		t.Fatal(err)
	}
	if res.Truncated || res.Reply != "Good news — in stock!" {
		t.Fatalf("turn = %+v, want the final text", res)
	}
	if len(res.ToolCalls) != 2 || res.ToolCalls[0].Name != "catalog_lookup" || res.ToolCalls[1].Name != "stock_check" {
		t.Fatalf("tool calls = %+v, want catalog_lookup then stock_check", res.ToolCalls)
	}
	if res.PromptTokens != 12 || res.CompletionTokens != 7 {
		t.Fatalf("tokens = %d/%d, want the provider's report", res.PromptTokens, res.CompletionTokens)
	}
	// The request transcript ends with the final assistant text and grows
	// exactly [user, assistant, tool, assistant] deep.
	want := []string{
		providers.RoleUser,
		providers.RoleAssistant, // carried t1's tool call
		providers.RoleTool,
		providers.RoleAssistant, // carried t2's tool call
		providers.RoleTool,
		providers.RoleAssistant, // the final text
	}
	if len(res.Request) != len(want) {
		t.Fatalf("request roles = %d messages, want %d", len(res.Request), len(want))
	}
	for i, role := range want {
		if res.Request[i].Role != role {
			t.Fatalf("request[%d] role = %s, want %s", i, res.Request[i].Role, role)
		}
	}
	if res.Request[2].ToolCallID != "t1" || res.Request[4].ToolCallID != "t2" {
		t.Fatalf("tool result messages lost their ids: %v", res.Request)
	}
}

// TestRunTurnExecutorErrorIsAResult: a failing tool call records its error as
// the tool result and the loop continues (the provider phrases around it).
func TestRunTurnExecutorErrorIsAResult(t *testing.T) {
	p := &scriptedProvider{steps: []providers.Response{
		{ToolCalls: []providers.ToolCall{{ID: "t1", Name: "checkout_collect", Arguments: json.RawMessage(`{}`)}}},
		{Text: "Which address should I deliver to?"},
	}}
	res, err := RunTurn(context.Background(), p, nil, 0,
		[]providers.Message{{Role: providers.RoleUser, Content: "order korbo"}},
		func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			return "", context.Canceled
		})
	if err != nil {
		t.Fatal(err)
	}
	if res.Truncated || res.Reply != "Which address should I deliver to?" {
		t.Fatalf("turn = %+v", res)
	}
	if res.ToolCalls[0].Result == "" {
		t.Fatal("the failing tool call's result was dropped")
	}
}
