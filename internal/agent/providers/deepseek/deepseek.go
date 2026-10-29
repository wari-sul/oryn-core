// Package deepseek is the OpenAI-compatible demo provider (BUILD-PLAN §8 T7,
// v1.6 addition): chat completions with tools against api.deepseek.com,
// env-gated. It is the only provider that talks to the network; tests use an
// httptest.Server — never a live call.
//
// Written-in-stone API details (researched, do not "fix"):
//   - the model id comes from DEEPSEEK_MODEL (DEEPSEEK_MODEL=deepseek-flash
//     in .env.example); deepseek-chat/deepseek-reasoner were retired in July
//     2026 and are NEVER a fallback — an empty model is a construction error;
//   - tool_choice MUST be "auto": a required or named tool choice returns
//     HTTP 400 in thinking mode.
package deepseek

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// Defaults (§11): the key and model come from the environment — the code has
// no model default, because a retired-model default would silently degrade
// every demo.
const (
	DefaultBaseURL  = "https://api.deepseek.com"
	DefaultTimeout  = 30 * time.Second
	DefaultRetryGap = 100 * time.Millisecond
)

// Client calls the DeepSeek chat-completions endpoint. Build with New — the
// zero struct is not usable.
type Client struct {
	BaseURL  string
	Model    string
	HTTP     *http.Client
	RetryGap time.Duration // pause between the two attempts

	apiKey string
}

// String never prints the key.
func (c *Client) String() string { return "deepseek(" + c.Model + "@" + c.BaseURL + ")" }

// New builds a client: the key and model are required at construction — a
// misconfigured provider must fail at startup, not on the first message.
func New(baseURL, apiKey, model string) (*Client, error) {
	if apiKey == "" {
		return nil, errors.New("deepseek: DEEPSEEK_API_KEY is not set")
	}
	if model == "" {
		return nil, errors.New("deepseek: DEEPSEEK_MODEL is not set")
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		Model:    model,
		HTTP:     &http.Client{Timeout: DefaultTimeout},
		RetryGap: DefaultRetryGap,
		apiKey:   apiKey,
	}, nil
}

// Error is the typed outcome of a failed call. Retryable marks transport
// timeouts, HTTP 429 and HTTP 5xx (a blip worth one retry); everything else —
// a 4xx such as 400 (a malformed request is the runtime's bug, not a network
// condition) and client-side parse failures — is not retriable. Attempts
// counts the HTTP requests the call made: 1 when the first attempt failed
// finally, 2 after the (single) retry.
type Error struct {
	Status    int
	Body      string
	Retryable bool
	Attempts  int
	Err       error
}

func (e *Error) Error() string {
	kind := "non-retryable"
	if e.Retryable {
		kind = "retryable"
	}
	return fmt.Sprintf("deepseek: %s error (status %d, attempts %d): %v — body %s", kind, e.Status, e.Attempts, e.Err, e.Body)
}

func (e *Error) Unwrap() error { return e.Err }

// Complete POSTs {base}/v1/chat/completions with the OpenAI-shaped messages
// and tools, and parses choices[0].message. When tools are present the
// request pins tool_choice to "auto" (never "required" — a 400 trap in
// thinking mode); with no tools it omits both fields. Exactly one retry
// happens when the first attempt hits a timeout, 429 or 5xx; every other 4xx
// yields immediately.
func (c *Client) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	if c.HTTP == nil {
		return providers.Response{}, errors.New("deepseek: client is not usable — build with New")
	}
	// tool_choice insists on a tools field: with an empty tool list (the
	// production wiring until T8 registers tools) it must be omitted, or the
	// API answers 400.
	toolChoice := ""
	if len(tools) > 0 {
		toolChoice = "auto"
	}
	body, err := json.Marshal(request{
		Model:      c.Model,
		Messages:   wireMessages(msgs),
		Tools:      wireTools(tools),
		ToolChoice: toolChoice,
	})
	if err != nil {
		return providers.Response{}, fmt.Errorf("deepseek: encode request: %w", err)
	}

	resp, first := c.call(ctx, body)
	if first == nil {
		return resp, nil
	}
	if !first.Retryable {
		return providers.Response{}, first
	}
	// Exactly one retry — on a timeout, 429 or 5xx only.
	if err := ctx.Err(); err != nil {
		return providers.Response{}, err
	}
	if c.RetryGap > 0 {
		select {
		case <-ctx.Done():
			return providers.Response{}, ctx.Err()
		case <-time.After(c.RetryGap):
		}
	}
	resp2, err2 := c.call(ctx, body)
	if err2 != nil {
		err2.Attempts = 2
		return providers.Response{}, err2
	}
	return resp2, nil
}

// call performs one HTTP request and parses the response; a nil *Error means
// a parsed success.
func (c *Client) call(ctx context.Context, body []byte) (providers.Response, *Error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return providers.Response{}, &Error{Attempts: 1, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpResp, err := c.HTTP.Do(req)
	if err != nil {
		// A caller-cancelled context rides in as ctx.Err() — not a provider
		// failure (and the loop above already returned it before any retry).
		retryable := ctx.Err() == nil
		return providers.Response{}, &Error{Retryable: retryable, Attempts: 1, Err: err}
	}
	defer httpResp.Body.Close()
	data, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return providers.Response{}, &Error{Retryable: ctx.Err() == nil, Status: httpResp.StatusCode, Attempts: 1, Err: err}
	}
	if httpResp.StatusCode != http.StatusOK {
		return providers.Response{}, &Error{
			Status:    httpResp.StatusCode,
			Body:      truncate(string(data)),
			Retryable: httpResp.StatusCode == http.StatusTooManyRequests || httpResp.StatusCode >= 500,
			Attempts:  1,
		}
	}
	resp, usage, err := parseCompletion(data)
	if err != nil {
		return providers.Response{}, &Error{Attempts: 1, Err: err}
	}
	resp.Tokens = providers.Tokens{Prompt: usage.Prompt, Completion: usage.Completion}
	return resp, nil
}

// truncate caps an error body so a server page never floods a log line.
func truncate(s string) string {
	const limit = 256
	if len(s) > limit {
		return s[:limit] + "…"
	}
	return s
}

// --- Wire shapes (OpenAI chat-completions format) ---

type request struct {
	Model      string        `json:"model"`
	Messages   []wireMessage `json:"messages"`
	Tools      []wireTool    `json:"tools,omitempty"`
	ToolChoice string        `json:"tool_choice,omitempty"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type wireToolCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Function wireFnCall `json:"function"`
}

type wireFnCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string      `json:"type"`
	Function wireToolDef `json:"function"`
}

type wireToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type completion struct {
	Choices []struct {
		Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// wireMessages converts the runtime's messages to the OpenAI wire shape; a
// tool call's raw-JSON arguments become the JSON *string* the API takes.
func wireMessages(msgs []providers.Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		w := wireMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, Name: m.Name}
		for _, tc := range m.ToolCalls {
			args := string(tc.Arguments)
			if args == "" {
				args = "{}"
			}
			w.ToolCalls = append(w.ToolCalls, wireToolCall{
				ID: tc.ID, Type: "function",
				Function: wireFnCall{Name: tc.Name, Arguments: args},
			})
		}
		out = append(out, w)
	}
	return out
}

// wireTools converts tool definitions; tools are omitted entirely when the
// list is empty (production wiring offers no tools until T8 registers them).
func wireTools(tools []providers.ToolDef) []wireTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]wireTool, 0, len(tools))
	for _, t := range tools {
		schema := t.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{}`)
		}
		out = append(out, wireTool{
			Type:     "function",
			Function: wireToolDef{Name: t.Name, Description: t.Description, Parameters: schema},
		})
	}
	return out
}

// parseCompletion reads choices[0].message and the usage block; arguments
// come back as a JSON string and must decode to a JSON document (an empty
// string means "no arguments").
func parseCompletion(data []byte) (providers.Response, providers.Tokens, error) {
	var c completion
	if err := json.Unmarshal(data, &c); err != nil {
		return providers.Response{}, providers.Tokens{}, fmt.Errorf("decode chat completion: %w", err)
	}
	if len(c.Choices) == 0 {
		return providers.Response{}, providers.Tokens{}, fmt.Errorf("chat completion has no choices")
	}
	msg := c.Choices[0].Message
	var usage providers.Tokens
	usage.Prompt, usage.Completion = c.Usage.PromptTokens, c.Usage.CompletionTokens
	resp := providers.Response{Text: msg.Content}
	for _, tc := range msg.ToolCalls {
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		if !json.Valid([]byte(args)) {
			return providers.Response{}, providers.Tokens{}, fmt.Errorf("tool call %s: arguments %q is not JSON", tc.ID, args)
		}
		resp.ToolCalls = append(resp.ToolCalls, providers.ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: json.RawMessage(args),
		})
	}
	return resp, usage, nil
}
