package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
)

// replyScript is a minimal in-code scripted provider for Runner tests —
// RunTurn only needs the providers.Provider interface.
type replyScript struct {
	steps []providers.Response
	n     int
}

func toolStep(tc providers.ToolCall) providers.Response {
	return providers.Response{ToolCalls: []providers.ToolCall{tc}}
}

func (p *replyScript) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	if p.n >= len(p.steps) {
		return providers.Response{Text: "done"}, nil
	}
	r := p.steps[p.n]
	p.n++
	return r, nil
}

func smallConfig() agentcfg.Config {
	cfg := agentcfg.DefaultConfig()
	cfg.Agent.Name = "Rina"
	cfg.Agent.Disclosure = "ami AI assistant"
	cfg.Agent.Greeting = "Assalamu Alaikum!"
	cfg.Commerce.DeliveryCharge.Flat = 60
	return cfg
}

func runnerOf(p providers.Provider) *Runner {
	return &Runner{Provider: p, ProviderName: "fake", Model: "fake-scripted"}
}

// TestRunnerGuardrailReplacesReply: the reply's price claim with no source
// anywhere in the turn replaces the WHOLE reply and records the trip; the
// config's flat fee is a source, so a ৳60 claim must NOT trip.
func TestRunnerGuardrailReplacesReply(t *testing.T) {
	res, err := runnerOf(&replyScript{steps: []providers.Response{
		{Text: "Flash Sale Panjabi for ৳1,500 today only!"}, // fabricated: no tool ran
	}}).Run(context.Background(), smallConfig(),
		[]providers.Message{{Role: providers.RoleUser, Content: "koto?"}}, nil, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Truncated || res.Reply != GuardrailFallbackText {
		t.Fatalf("reply = %q (truncated %v), want the fallback text", res.Reply, res.Truncated)
	}
	if res.Guardrail["tripped"] != true {
		t.Fatalf("guardrail = %v, want {tripped: true}", res.Guardrail)
	}

	res, err = runnerOf(&replyScript{steps: []providers.Response{
		{Text: "Delivery charge: ৳60 flat."},
	}}).Run(context.Background(), smallConfig(), nil, nil, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Guardrail["tripped"] != false || res.Reply == GuardrailFallbackText {
		t.Fatalf("flat-fee claim tripped: %+v / %q", res.Guardrail, res.Reply)
	}
}

// TestRunnerTurnRecord: the runner fills everything agent_turns needs.
func TestRunnerTurnRecord(t *testing.T) {
	res, err := runnerOf(&replyScript{steps: []providers.Response{
		{Text: "Assalamu Alaikum! Which variant?"},
	}}).Run(context.Background(), smallConfig(),
		[]providers.Message{{Role: providers.RoleUser, Content: "koto?@"}}, nil, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "fake" || res.Model != "fake-scripted" || res.LatencyMS < 0 {
		t.Fatalf("turn record incomplete: %+v", res)
	}
	if len(res.SystemPromptSHA256) != 64 {
		t.Fatalf("system prompt hash = %q, want a sha256 hex string", res.SystemPromptSHA256)
	}
	if len(res.Request) != 3 || res.Request[0].Role != providers.RoleSystem ||
		res.Request[1].Role != providers.RoleUser || res.Request[2].Role != providers.RoleAssistant {
		t.Fatalf("request = %+v, want [system, user, assistant]", res.Request)
	}
	if !strings.Contains(res.Request[0].Content, "Store information (reference only") {
		t.Fatal("the prompt was not built through BuildPrompt")
	}
}

// TestRunnerToolResultsBackClaims: claims backed by the turn's tool results
// pass; the executor stub's result carries the numbers it printed.
func TestRunnerToolResultsBackClaims(t *testing.T) {
	res, err := runnerOf(&replyScript{steps: []providers.Response{
		toolStep(providers.ToolCall{ID: "c1", Name: "catalog_lookup", Arguments: json.RawMessage(`{"text":"panjabi"}`)}),
		{Text: "Sale price ৳1,290 — which size?"},
	}}).Run(context.Background(), smallConfig(), nil,
		func(ctx context.Context, _ pgx.Tx, _, _ uuid.UUID, _ string, _ json.RawMessage) (string, error) {
			return `{"found":true,"variants":[{"sku":"PJB-BLU-M","sale_price":"1290.00"}]}`, nil
		}, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Guardrail["tripped"] != false {
		t.Fatalf("backed claim tripped: %+v", res.Guardrail)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "catalog_lookup" || res.ToolCalls[0].Result == "" {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
}

// TestRunnerStatePassThrough: extra guardrail sources (the state's quote,
// passed by the orchestrator) back claims too.
func TestRunnerStatePassThrough(t *testing.T) {
	res, err := runnerOf(&replyScript{steps: []providers.Response{
		{Text: "Total ৳1,350 with delivery."},
	}}).Run(context.Background(), smallConfig(), nil, nil,
		[]string{`{"quote":{"total":1350,"delivery_charge":60}}`}, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Guardrail["tripped"] != false || res.Reply != "Total ৳1,350 with delivery." {
		t.Fatalf("state source failed to back the claim: %+v / %q", res.Guardrail, res.Reply)
	}
}

// TestRunnerDefaultMaxSteps: an unset MaxSteps gets DefaultMaxSteps (8).
func TestRunnerDefaultMaxSteps(t *testing.T) {
	res, err := runnerOf(&alwaysCalls{}).Run(context.Background(), smallConfig(), nil,
		func(ctx context.Context, _ pgx.Tx, _, _ uuid.UUID, _ string, _ json.RawMessage) (string, error) {
			return "{}", nil
		}, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || len(res.ToolCalls) != DefaultMaxSteps {
		t.Fatalf("truncated=%v calls=%d, want %d", res.Truncated, len(res.ToolCalls), DefaultMaxSteps)
	}
}

// TestRunnerNilProvider: a nil provider is a construction bug — an error, never a
// nil dereference.
func TestRunnerNilProvider(t *testing.T) {
	var runner *Runner
	if _, err := runner.Run(context.Background(), smallConfig(), nil, nil, nil, CallContext{}); err == nil {
		t.Fatal("nil provider ran")
	}
}

// TestLatencyMeasured: the runner measures the whole turn, provider wait
// included.
func TestLatencyMeasured(t *testing.T) {
	res, err := runnerOf(&slowReply{}).Run(context.Background(), smallConfig(), nil, nil, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.LatencyMS < 20 {
		t.Fatalf("latency = %dms, want the ~40ms turn measured", res.LatencyMS)
	}
}

type slowReply struct{}

func (slowReply) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	time.Sleep(40 * time.Millisecond)
	return providers.Response{Text: "hi"}, nil
}

// TestRunnerStripsEmDash: a provider reply with an em dash leaves the runner
// without one, in the reply and in the transcript's final assistant message;
// the guardrail's fallback text is covered too.
func TestRunnerStripsEmDash(t *testing.T) {
	res, err := runnerOf(&replyScript{steps: []providers.Response{
		{Text: "we don't carry jeans \u2014 we sell shirts, 10\u201420 days"},
	}}).Run(context.Background(), smallConfig(),
		[]providers.Message{{Role: providers.RoleUser, Content: "jeans ache?"}}, nil, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	const want = "we don't carry jeans, we sell shirts, 10-20 days"
	if res.Reply != want {
		t.Fatalf("reply = %q, want %q", res.Reply, want)
	}
	last := res.Request[len(res.Request)-1]
	if last.Role != providers.RoleAssistant || last.Content != want {
		t.Fatalf("transcript tail = %+v, want the normalised assistant reply", last)
	}

	// Guardrail trip: the fallback text replaces the reply and is clean too.
	res, err = runnerOf(&replyScript{steps: []providers.Response{
		{Text: "Flash Sale Panjabi for ৳1,500 \u2014 today only!"},
	}}).Run(context.Background(), smallConfig(), nil, nil, nil, CallContext{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Guardrail["tripped"] != true || strings.Contains(res.Reply, "\u2014") {
		t.Fatalf("tripped reply = %q (%v), want a trip with no em dash", res.Reply, res.Guardrail)
	}
	if strings.Contains(res.Request[len(res.Request)-1].Content, "\u2014") {
		t.Fatalf("transcript still carries an em dash: %q", res.Request[len(res.Request)-1].Content)
	}
}
