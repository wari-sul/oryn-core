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

// TestGuardrailClaims: every spelling of a claim is checked, and only a whole
// number of equal value in a source backs it (#42, T20 acceptance).
func TestGuardrailClaims(t *testing.T) {
	sources := []string{
		`{"price_snapshot":{"a0000000-0000-4000-8000-000000000e01":{"price":1850.5,"sale_price":1290}}}`,
		`{"attrs":{"size":"৪২"},"sizes":[38,40],"qty_available":20,"list_price":"1,50,000.00"}`,
		"qty 1 for 29 taka",
		SourceFee(60),
	}
	for _, tc := range []struct {
		reply string
		trips bool
	}{
		// fabricated, in every spelling
		{"৳9999", true},
		{"9999৳", true},
		{"9999tk", true},
		{"9999 Tk", true},
		{"tk9999", true},
		{"Tk. 9999", true},
		{"BDT: 9999", true},
		{"9999 takar moto", true},
		{"dam 9999", true},
		{"দাম ৯৯৯৯", true},
		{"৯,৯৯৯ টাকা", true},
		{"টাকা ৯৯৯৯", true},
		{"স্টক ৫", true},
		{"৫ পিস", true},
		{"stock: 5", true},
		{"Price: **9999**", true},
		{"**9999** taka", true},
		// digits that are there, but not as that number
		{"129 taka", true},           // across "1" and "29" (#42)
		{"price 29060", true},        // across two numbers
		{"price 90", true},           // inside 1290
		{"price 4000", true},         // inside the UUID
		{"price 3840", true},         // across a JSON array
		{"৳1290.50", true},           // another amount
		{"৳1850", true},              // 1850.5 rounded down
		{"size 42 price 9999", true}, // the backed 42 must not hide 9999
		{"৳1,290, ekhon 9999 taka", true},
		// backed
		{"৳1,290", false},
		{"1290৳", false},
		{"1290.00 taka", false},
		{"দাম ১,২৯০ টাকা", false},
		{"৳1850.50", false},
		{"tk 1,50,000", false},
		{"delivery ৳60, stock 20 pcs.", false},
		{"size 42 price 1290", false},
		{"price 38, price 40", false},
		{"size 7 ৳1290", false}, // the ৳ belongs to 1290
		// not a money/stock claim
		{"Road 3, House 12, 01712345678", false},
		{"apnar order 9999", false},
		{"blue M is in stock. 3 colours ache", false},
	} {
		fixed, tripped := CheckGuardrail(tc.reply, sources)
		want := tc.reply
		if tc.trips {
			want = GuardrailFallbackText
		}
		if tripped != tc.trips || fixed != want {
			t.Errorf("%q: tripped = %v, reply %q; want %v", tc.reply, tripped, fixed, tc.trips)
		}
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
