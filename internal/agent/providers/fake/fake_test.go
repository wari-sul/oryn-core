package fake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// repoRoot is the module root: fixture paths resolve from this file's own
// location, so the tests run whatever the test invocation's directory is.
var repoRoot = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../../.."))
}()

func fixturePath(name string) string { return filepath.Join(repoRoot, "fixtures", name) }

func ctx() context.Context { return context.Background() }

// --- Scripted mode ---

// TestScriptedSequence: a scripted provider returns the exact tool/reply
// sequence of an in-code script, in order (acceptance 1).
func TestScriptedSequence(t *testing.T) {
	s := NewScripted([]Step{
		{Tool: "catalog_lookup", Args: map[string]any{"query_type": "text", "text": "panjabi"}},
		{Reply: "We have blue M or L — ৳1,290."},
		{Tool: "stock_check", Args: map[string]any{"variant_id": "v1"}},
	})
	tools := []providers.ToolDef{{Name: "catalog_lookup", Schema: json.RawMessage("{}")}}

	r1, err := s.Complete(ctx(), nil, tools)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Text != "" || len(r1.ToolCalls) != 1 {
		t.Fatalf("step 1 = %+v, want exactly one tool call", r1)
	}
	if r1.ToolCalls[0].Name != "catalog_lookup" || r1.ToolCalls[0].ID == "" {
		t.Fatalf("step 1 tool call = %+v, want catalog_lookup with an id", r1.ToolCalls[0])
	}
	var args map[string]any
	if err := json.Unmarshal(r1.ToolCalls[0].Arguments, &args); err != nil {
		t.Fatalf("step 1 args are not JSON: %v", err)
	}
	if args["text"] != "panjabi" || args["query_type"] != "text" {
		t.Fatalf("step 1 args = %v, want the scripted text query", args)
	}

	r2, err := s.Complete(ctx(), nil, tools)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Text != "We have blue M or L — ৳1,290." || r2.ToolCalls != nil {
		t.Fatalf("step 2 = %+v, want the scripted reply and no tool call", r2)
	}

	r3, err := s.Complete(ctx(), nil, tools)
	if err != nil {
		t.Fatal(err)
	}
	if len(r3.ToolCalls) != 1 || r3.ToolCalls[0].Name != "stock_check" {
		t.Fatalf("step 3 = %+v, want stock_check", r3)
	}

	// Exhausted → the harmless closing reply, and it stays that way.
	for range 2 {
		r4, err := s.Complete(ctx(), nil, tools)
		if err != nil {
			t.Fatal(err)
		}
		if r4.Text != ClosingReply || r4.ToolCalls != nil {
			t.Fatalf("exhausted = %+v, want the closing reply", r4)
		}
	}
}

// TestScriptedFromFile: the shipped demo script loads and its steps come out
// in order (the demo-check provider, T14): six steps over the first three
// Flow A lines; the affirm commits deterministically (T9), so the script
// stops at the quote confirmation and anything past step 6 is ClosingReply.
func TestScriptedFromFile(t *testing.T) {
	data, err := os.ReadFile(fixturePath("demo_script.yaml"))
	if err != nil {
		t.Fatalf("read %s: %v", fixturePath("demo_script.yaml"), err)
	}
	s, err := NewScriptedFromYAML(data)
	if err != nil {
		t.Fatalf("decode %s: %v", fixturePath("demo_script.yaml"), err)
	}
	want := []struct {
		tool  string
		reply string
	}{
		{tool: "catalog_lookup"},
		{reply: "Which size would you like — M or L?"},
		{tool: "stock_check"},
		{reply: "in stock"},
		{tool: "checkout_collect"},
		{reply: "total ৳1,350"},
	}
	for i, step := range want {
		r, err := s.Complete(ctx(), nil, nil)
		if err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}
		switch {
		case step.tool != "":
			if r.Text != "" || len(r.ToolCalls) != 1 || r.ToolCalls[0].Name != step.tool {
				t.Fatalf("step %d = %+v, want tool %s", i+1, r, step.tool)
			}
		default:
			if !strings.Contains(r.Text, step.reply) || r.ToolCalls != nil {
				t.Fatalf("step %d = %+v, want a reply containing %q", i+1, r, step.reply)
			}
		}
	}
	if r, err := s.Complete(ctx(), nil, nil); err != nil || r.Text != ClosingReply {
		t.Fatalf("after 6 steps = (%+v, %v), want the closing reply", r, err)
	}
}

// TestScriptedRejectsBadSteps: a script shape bug is a load error, never a
// runtime surprise.
func TestScriptedRejectsBadSteps(t *testing.T) {
	for name, yaml := range map[string]string{
		"neither":   "steps:\n  - {}\n",
		"both":      "steps:\n  - {tool: a, reply: b}\n",
		"empty":     "steps: []\n",
		"not-steps": "foo: bar\n",
	} {
		if _, err := NewScriptedFromYAML([]byte(yaml)); err == nil {
			t.Errorf("%s script loaded without error", name)
		}
	}
}

// --- Rules mode ---

func loadRules(t *testing.T) *Rules {
	t.Helper()
	data, err := os.ReadFile(fixturePath("fake_rules.yaml"))
	if err != nil {
		t.Fatalf("read %s: %v", fixturePath("fake_rules.yaml"), err)
	}
	r, err := LoadRules(data)
	if err != nil {
		t.Fatalf("decode %s: %v", fixturePath("fake_rules.yaml"), err)
	}
	return r
}

func ask(t *testing.T, r *Rules, text string) providers.Response {
	t.Helper()
	resp, err := r.Complete(ctx(), []providers.Message{{Role: providers.RoleUser, Content: text}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// wantTool/wantReply assert one rule's outcome for its representative
// message.
func wantTool(t testing.TB, resp providers.Response, name string) map[string]any {
	t.Helper()
	if resp.Text != "" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != name {
		t.Fatalf("response = %+v, want one %s tool call", resp, name)
	}
	var args map[string]any
	if err := json.Unmarshal(resp.ToolCalls[0].Arguments, &args); err != nil {
		t.Fatalf("%s args not JSON: %v", name, err)
	}
	return args
}

func wantReply(t testing.TB, resp providers.Response, part string) {
	t.Helper()
	if resp.ToolCalls != nil || !strings.Contains(resp.Text, part) {
		t.Fatalf("response = %+v, want a reply containing %q", resp, part)
	}
}

// TestRulesEachFires walks every rule in the shipped deck (acceptance 7) —
// first match wins top-to-bottom is what makes each representative message
// pick exactly one rule.
func TestRulesEachFires(t *testing.T) {
	r := loadRules(t)

	// Rule 1 — order status: the canned ask-for-ID reply.
	wantReply(t, ask(t, r, "amar order status kothay?"), "order ID")
	wantReply(t, ask(t, r, "where is my order"), "order ID")

	// Rule 2 — human/manager escalation with the message as the summary.
	resp := ask(t, r, "ekhon human er sathe kotha bolbo")
	args := wantTool(t, resp, "escalate")
	if args["reason"] != "customer requested a human agent" {
		t.Errorf("escalate reason = %v", args["reason"])
	}
	if args["summary"] != "ekhon human er sathe kotha bolbo" {
		t.Errorf("escalate summary = %v, want {{msg}} substituted", args["summary"])
	}

	// Rule 3 — phone AND address (pattern list = AND) → checkout_collect with
	// the fields cut from the message.
	resp = ask(t, r, "name Rahim Uddin 01712345678 address House 12, Road 3, Dhanmondi")
	args = wantTool(t, resp, "checkout_collect")
	if args["phone"] != "01712345678" {
		t.Errorf("checkout phone = %v", args["phone"])
	}
	if args["name"] != "Rahim Uddin" {
		t.Errorf("checkout name = %q, want the text after the name marker", args["name"])
	}
	if args["address"] != "House 12, Road 3, Dhanmondi" {
		t.Errorf("checkout address = %q, want the text after the address marker", args["address"])
	}
	if args["payment_method"] != "cod" || args["qty"] != float64(1) {
		t.Errorf("checkout args = %v, want 1 item as COD", args)
	}

	// Rule 4 — purchase intent: ask for the checkout fields (the status and
	// escalation rules do not shadow it).
	wantReply(t, ask(t, r, "ami ekta panjabi নেব"), "full name, phone number")
	wantReply(t, ask(t, r, "i want to order something"), "full name, phone number")

	// Rule 5 — variant question → ask which variant.
	wantReply(t, ask(t, r, "what size do you have?"), "Which variant would you like")

	// Rule 6 — product keyword/SKU, any_of = OR: the matched keyword becomes
	// {{hit}} in catalog_lookup's text query.
	args = wantTool(t, ask(t, r, "apne ki panjabi ache?"), "catalog_lookup")
	if args["text"] != "panjabi" || args["query_type"] != "text" {
		t.Errorf("catalog_lookup args = %v, want the matched keyword", args)
	}
	args = wantTool(t, ask(t, r, "PJB-BLU-M ase?"), "catalog_lookup")
	if args["text"] != "pjb-blu-m" {
		t.Errorf("SKU lookup hit = %v: the lowercased keyword must be the hit", args["text"])
	}

	// No rule matches: the canned fallback (acceptance 7's tail).
	wantReply(t, ask(t, r, "asduashd qww zzz gibberish"), "didn't quite get")
}

// TestRulesAnyOfIsOR pins the any_of semantics that rule 6 depends on: the
// alternatives never engulf the message, the first hit wins, and AND stays
// AND for pattern lists.
func TestRulesAnyOfIsOR(t *testing.T) {
	r := loadRules(t)
	// Only one of the alternatives matches in each of these messages.
	for _, msg := range []string{"manager", "supervisor choluk", "গল্প মানুষ নে"} {
		if _, err := r.Complete(ctx(), []providers.Message{{Role: providers.RoleUser, Content: msg}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	resp := ask(t, r, "supervisor")
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "escalate" {
		t.Fatalf("any_of single hit = %+v, want escalate", resp)
	}
	// A message matching NO alternative of rule 6 must not call the tool.
	if resp := ask(t, r, "shoes ache"); resp.ToolCalls != nil {
		t.Fatalf("no-handle message produced %+v, want the fallback reply", resp)
	}
}

// TestRulesTemplateDegrade: the name/address markers may be missing — the
// loader degrades to the whole message rather than erroring (the fixture's
// contract) and unknown placeholders pass through untouched.
func TestRulesTemplateDegrade(t *testing.T) {
	deck, err := LoadRules([]byte(strings.Join([]string{`
rules:
  - any_of: [phone]
    tool: checkout_collect
    args:
      name: "{{name}}"
      address: "{{address}}"
      phone: "{{phone}}"
      weird: "{{not_a_var}}"
`}, "\n")))
	if err != nil {
		t.Fatalf("load mini deck: %v", err)
	}
	args := wantTool(t, ask(t, deck, "01912345678 shesh phone"), "checkout_collect")
	if phone := args["phone"]; phone != "01912345678" {
		t.Errorf("phone = %v", phone)
	}
	if name := args["name"]; name != "01912345678 shesh phone" || name != args["address"] {
		t.Errorf("name = %q / address = %v, want both degraded to the whole message", args["name"], args["address"])
	}
	if args["weird"] != "{{not_a_var}}" {
		t.Errorf("weird = %v, want the unknown placeholder passed through", args["weird"])
	}
}

// TestRulesRejectsBadShape: malformed decks are startup errors — a rule with
// neither/both tool+reply, args on a reply rule, an unknown matcher shape, a
// bad regex, pattern and any_of together.
func TestRulesRejectsBadShape(t *testing.T) {
	for name, yaml := range map[string]string{
		"both tool and reply": "rules:\n  - any_of: [a]\n    tool: t\n    reply: r\n",
		"neither":             "rules:\n  - any_of: [a]\n",
		"reply and args":      "rules:\n  - any_of: [a]\n    reply: r\n    args:\n      k: v\n",
		"pattern+any_of":      "rules:\n  - pattern: a\n    any_of: [b]\n    reply: r\n",
		"empty matcher":       "rules:\n  - reply: r\n",
		"bad regex":           "rules:\n  - pattern: [{regex: \"(unclosed\"}]\n    reply: r\n",
		"unknown key":         "rules:\n  - any_of: [a]\n    reply: r\n    wat: 1\n",
		"unknown top key":     "rules: []\nnope: 1\n",
	} {
		if _, err := LoadRules([]byte(yaml)); err == nil {
			t.Errorf("%s: deck loaded without error", name)
		}
	}
}

// TestRulesSubstituteSinglePass: a matched hit may itself contain a
// {{placeholder}} (it comes from the user's message); the substitution reads
// the template once and never rescans what it substitutes, so such a hit
// lands verbatim regardless of which variable the map yields first.
func TestRulesSubstituteSinglePass(t *testing.T) {
	deck, err := LoadRules([]byte(strings.Join([]string{`
rules:
  - any_of: [{regex: "msg.*bye"}]
    reply: "got: {{hit}}"
`}, "\n")))
	if err != nil {
		t.Fatalf("load mini deck: %v", err)
	}
	resp := ask(t, deck, "msg {{name}} bye")
	if resp.Text != "got: msg {{name}} bye" {
		t.Errorf("resp.Text = %q, want the hit verbatim", resp.Text)
	}
}
