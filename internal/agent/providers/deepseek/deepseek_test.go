package deepseek

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// chatBody mirrors what the provider must POST (asserted in the tool-call
// test).
func newClient(t *testing.T, base string, opts ...func(*Client)) *Client {
	t.Helper()
	c, err := New(base, "test-key", "deepseek-flash")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.RetryGap = 0 // tests assert the retry, not the pause
	for _, o := range opts {
		o(c)
	}
	return c
}

func readBody(r io.Reader) (map[string]any, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// completionBody builds a chat-completions response body.
func completionBody(text string, toolCalls ...map[string]any) string {
	msg := map[string]any{"content": text}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	out, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": msg}},
		"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 3},
	})
	return string(out)
}

func toolCall(id, name, args string) map[string]any {
	return map[string]any{
		"id":   id,
		"type": "function",
		"function": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
}

// TestToolCallParsing: the parsed Response carries content, every tool call's
// id/name/arguments (the arguments JSON string becomes a raw JSON document),
// and the usage block. The request asserts the OpenAI wire shape and
// tool_choice "auto" with tools present (never "required" — a 400 trap in
// thinking mode).
func TestToolCallParsing(t *testing.T) {
	var reqBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		var err error
		reqBody, err = readBody(r.Body)
		if err != nil {
			t.Errorf("body: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		if reqBody["model"] != "deepseek-flash" {
			t.Errorf("model = %v", reqBody["model"])
		}
		if reqBody["tool_choice"] != "auto" {
			t.Errorf("tool_choice = %v, want \"auto\" (required is a 400 trap)", reqBody["tool_choice"])
		}
		msgs, _ := reqBody["messages"].([]any)
		if len(msgs) != 3 {
			t.Errorf("sent %d messages, want 3 (the loop feeds tool results back)", len(msgs))
		} else if role := msgs[2].(map[string]any)["role"]; role != "tool" {
			t.Errorf("message[2] role = %v", role)
		}
		if tools, _ := reqBody["tools"].([]any); len(tools) != 1 {
			t.Errorf("sent %v tools, want the one registered tool", tools)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(completionBody("", toolCall("call_9", "stock_check", `{"variant_id":"v1"}`))))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL)
	msgs := []providers.Message{
		{Role: providers.RoleSystem, Content: "You are Rina."},
		{Role: providers.RoleUser, Content: "stock koto?"},
		{Role: providers.RoleTool, ToolCallID: "call_8", Name: "catalog_lookup", Content: `{"found":true}`},
	}
	tools := []providers.ToolDef{{Name: "stock_check", Description: "look up stock"}}
	resp, err := c.Complete(context.Background(), msgs, tools)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Text != "" {
		t.Errorf("text = %q", resp.Text)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_9" || resp.ToolCalls[0].Name != "stock_check" {
		t.Fatalf("tool calls = %+v", resp.ToolCalls)
	}
	if string(resp.ToolCalls[0].Arguments) != `{"variant_id":"v1"}` {
		t.Fatalf("arguments = %s", resp.ToolCalls[0].Arguments)
	}
	if resp.Tokens.Prompt != 11 || resp.Tokens.Completion != 3 {
		t.Fatalf("usage = %+v", resp.Tokens)
	}
}

// TestToolChoiceOnlyWithTools (round 2 finding): tool_choice may only ride
// along with a tools field — the API can reject tool_choice "auto" with no
// tools, and the production wiring passes an empty tool list until T8. The
// request key is asserted structurally (map presence), not by string match.
func TestToolChoiceOnlyWithTools(t *testing.T) {
	var reqRaw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("body: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		reqRaw = raw
		_, _ = w.Write([]byte(completionBody("ok")))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL)

	// Empty tool list: neither tools nor tool_choice in the JSON body.
	if _, err := c.Complete(context.Background(), nil, nil); err != nil {
		t.Fatalf("Complete (no tools): %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(reqRaw, &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if _, present := body["tool_choice"]; present {
		t.Errorf("tool_choice sent with an empty tool list: body %s", reqRaw)
	}
	if _, present := body["tools"]; present {
		t.Errorf("tools sent with an empty tool list: body %s", reqRaw)
	}

	// Tools present: tool_choice "auto" must be there.
	if _, err := c.Complete(context.Background(), nil, []providers.ToolDef{
		{Name: "stock_check", Description: "look up stock"},
	}); err != nil {
		t.Fatalf("Complete (with tools): %v", err)
	}
	if err := json.Unmarshal(reqRaw, &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if got, present := body["tool_choice"]; !present || got != "auto" {
		t.Errorf("tool_choice = %v (present %v), want \"auto\"", got, present)
	}
}

// TestEmptyArgumentsMeansEmptyObject: some servers omit arguments; the
// provider normalizes "" to a valid `{}` argument document.
func TestEmptyArgumentsMeansEmptyObject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(completionBody("ok", toolCall("c1", "escalate", ""))))
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)
	resp, err := c.Complete(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.ToolCalls[0].Arguments) != "{}" {
		t.Fatalf("arguments = %q", resp.ToolCalls[0].Arguments)
	}
}

// TestError400NonRetryable (acceptance 6): a 4xx fails immediately, with no
// second request, as a typed non-retryable error.
func TestError400NonRetryable(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":{"message":"bad tool choice"}}`, 400)
	}))
	defer srv.Close()

	c := newClient(t, srv.URL)
	resp, err := c.Complete(context.Background(), nil, nil)
	if err == nil || resp.Text != "" {
		t.Fatalf("Complete = (%+v, %v), want an error", resp, err)
	}
	var de *Error
	if !errors.As(err, &de) {
		t.Fatalf("error %v (%T) is not *deepseek.Error", err, err)
	}
	if de.Retryable {
		t.Errorf("400 marked retryable (%v)", err)
	}
	if de.Status != 400 || de.Attempts != 1 {
		t.Errorf("status/attempts = %d/%d, want 400/1", de.Status, de.Attempts)
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("error text %q hides the status", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("made %d requests, want exactly one", got)
	}
}

// TestError500RetriedOnce (acceptance 6): a 5xx is retried exactly once —
// here the retry also fails, so the second failure surfaces with Attempts 2.
func TestError500RetriedOnce(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "boom", 500)
	}))
	defer srv.Close()

	c := newClient(t, srv.URL)
	_, err := c.Complete(context.Background(), nil, nil)
	var de *Error
	if !errors.As(err, &de) || !de.Retryable || de.Status != 500 || de.Attempts != 2 {
		t.Fatalf("error = %v (%T), want a retryable 500 with attempts 2", err, err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("made %d requests, want exactly two", got)
	}
}

// TestError500SucceedsOnRetry: the retried request wins and its body parses.
func TestError500SucceedsOnRetry(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "cold start", 502)
			return
		}
		_, _ = w.Write([]byte(completionBody("We have blue M or L.")))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL)
	resp, err := c.Complete(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("retry path: %v", err)
	}
	if resp.Text != "We have blue M or L." || calls.Load() != 2 {
		t.Fatalf("resp=%+v calls=%d", resp, calls.Load())
	}
}

// TestTimeoutMapped (acceptance 6): a per-call timeout is a retryable error;
// the timeout fires per request (the retry gets its own full window), so a
// server that is simply slow twice produces the typed retryable error after
// exactly two attempts — and never a caller-cancelled context.
func TestTimeoutMapped(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(200 * time.Millisecond) // beyond the client's 50ms timeout, every time
	}))
	defer srv.Close()

	c := newClient(t, srv.URL, func(cl *Client) { cl.HTTP.Timeout = 50 * time.Millisecond })
	start := time.Now()
	_, err := c.Complete(context.Background(), nil, nil)
	if time.Since(start) > 2*time.Second {
		t.Errorf("two attempts took %s", time.Since(start))
	}
	var de *Error
	if !errors.As(err, &de) || !de.Retryable || de.Status != 0 || de.Attempts != 2 {
		t.Fatalf("error = %v (%T), want a retryable timeout with attempts 2", err, err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("made %d requests, want exactly two", got)
	}
}

// Test429Retried: a 429 rides the same single-retry rule as a 5xx.
func Test429Retried(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "slow down", 429)
			return
		}
		_, _ = w.Write([]byte(completionBody("hi")))
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)
	if resp, err := c.Complete(context.Background(), nil, nil); err != nil || resp.Text != "hi" {
		t.Fatalf("429 path = (%+v, %v)", resp, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("made %d requests, want two", calls.Load())
	}
}
