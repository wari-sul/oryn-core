// Package fake is the deterministic LLM provider: the default for tests and
// CI (BUILD-PLAN §8 T7) — no test touches the network.
//
// Two modes (FAKE_MODE): "rules" — a small deterministic rule table
// (fixtures/fake_rules.yaml) answering the free text typed into the test
// inbox without a DeepSeek key — and "scripted" — the exact sequence of
// replies/tool calls a test or demo supplies in code or loads from
// fixtures/demo_script.yaml (FAKE_SCRIPT).
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// Step is one scripted provider turn: exactly one tool call (Tool + Args) or
// exactly one reply text (Reply); Tool + Reply together are invalid.
type Step struct {
	Tool  string
	Args  map[string]any
	Reply string
}

// Scripted returns the steps of a script in order: the first Complete call
// returns the first step, the second the next, and so on. Thread-safe (the
// step index is mutex-guarded); when the steps are exhausted every further
// call returns ClosingReply, a harmless closing text so a longer conversation
// never stalls or errors.
type Scripted struct {
	mu    sync.Mutex
	steps []Step
	n     int
}

// ClosingReply is returned once a script's steps are gone.
const ClosingReply = "Thanks for chatting with us!"

// NewScripted builds a scripted provider from an in-code script (unit tests
// and T17's integration test build them directly).
func NewScripted(steps []Step) *Scripted {
	return &Scripted{steps: append([]Step(nil), steps...)}
}

// NewScriptedFromYAML loads the fixtures/demo_script.yaml format
// (steps: [{tool, args} | {reply}]); each step must be exactly one of the two.
func NewScriptedFromYAML(data []byte) (*Scripted, error) {
	steps, err := decodeScript(data)
	if err != nil {
		return nil, err
	}
	return NewScripted(steps), nil
}

// Complete returns the next scripted step in order, or ClosingReply once the
// steps run out. tools is accepted-and-ignored: a script already fixed what
// the "model" says.
func (s *Scripted) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	if s == nil || len(s.steps) == 0 {
		return providers.Response{Text: ClosingReply}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n >= len(s.steps) {
		return providers.Response{Text: ClosingReply}, nil
	}
	step := s.steps[s.n]
	s.n++
	if step.Reply != "" {
		return providers.Response{Text: step.Reply}, nil
	}
	args, err := json.Marshal(step.Args)
	if err != nil {
		return providers.Response{}, fmt.Errorf("fake: scripted step %d args: %w", s.n, err)
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	return providers.Response{
		ToolCalls: []providers.ToolCall{{
			ID:        fmt.Sprintf("call_%d", s.n),
			Name:      step.Tool,
			Arguments: args,
		}},
	}, nil
}

// decodeScript validates the YAML script: each step keys exactly one of
// tool/reply, with args only on a tool step.
func decodeScript(data []byte) ([]Step, error) {
	var raw struct {
		Steps []struct {
			Tool  *string        `yaml:"tool"`
			Args  map[string]any `yaml:"args"`
			Reply *string        `yaml:"reply"`
		} `yaml:"steps"`
	}
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(false)
	if err := dec.Decode(&raw); err != nil && err != io.EOF {
		return nil, fmt.Errorf("fake: decode scripted steps: %w", err)
	}
	if len(raw.Steps) == 0 {
		return nil, fmt.Errorf("fake: script has no steps")
	}
	steps := make([]Step, 0, len(raw.Steps))
	for i, st := range raw.Steps {
		switch {
		case st.Tool == nil && st.Reply == nil:
			return nil, fmt.Errorf("fake: scripted step %d has neither tool nor reply", i)
		case st.Tool != nil && st.Reply != nil:
			return nil, fmt.Errorf("fake: scripted step %d has both tool and reply", i)
		case st.Tool != nil && st.Args != nil:
			steps = append(steps, Step{Tool: *st.Tool, Args: st.Args})
		case st.Tool != nil:
			steps = append(steps, Step{Tool: *st.Tool})
		default:
			steps = append(steps, Step{Reply: *st.Reply})
		}
	}
	return steps, nil
}
