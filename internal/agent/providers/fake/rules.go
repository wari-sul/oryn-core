package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"gopkg.in/yaml.v3"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
)

// Rules is the deterministic rules-mode provider (FAKE_MODE=rules): a small
// table (fixtures/fake_rules.yaml) that turns free test-inbox text into the
// reply or tool call a human walking Flow A by hand would make the agent say.
//
// Rules evaluate top-to-bottom on the LOWERCASED last user message; the first
// match wins. pattern list = AND; any_of list = OR; a plain string is a
// substring match; an entry may be {regex: ...} matched on the lowercased
// message. A rule is either tool+args or reply, never both.
type Rules struct {
	rules  []rule
	reply  string // fallback reply when no rule matches
	called atomic.Int64
}

type rule struct {
	match matcher
	tool  string
	args  map[string]any
	reply string
}

// matcher decides one rule's pattern against the lowercased message.
// match returns the matched entry's replacement text for {{hit}}: the plain
// string, or for a regex entry the matched substring.
type matcher interface {
	match(lower string) (hit string, ok bool)
}

// substrEntry is one pattern entry: a plain string or a compiled regex.
type substrEntry struct {
	sub string
	re  *regexp.Regexp
}

func (e substrEntry) match(lower string) (string, bool) {
	if e.re != nil {
		if hit := e.re.FindString(lower); hit != "" {
			return hit, true
		}
		return "", false
	}
	return e.sub, strings.Contains(lower, e.sub)
}

// andMatcher: every entry must match (a pattern list).
type andMatcher []substrEntry

func (m andMatcher) match(lower string) (string, bool) {
	for _, e := range m {
		if _, ok := e.match(lower); !ok {
			return "", false
		}
	}
	// hit: the first entry's matched text (AND lists set no meaningful hit).
	return m[0].match(lower)
}

// orMatcher: the first matching entry wins (an any_of list) — {{hit}} is that
// entry's matched text.
type orMatcher []substrEntry

func (m orMatcher) match(lower string) (string, bool) {
	for _, e := range m {
		if hit, ok := e.match(lower); ok {
			return hit, true
		}
	}
	return "", false
}

// LoadRules decodes the fixtures/fake_rules.yaml format. It is strict about
// shape (every rule needs a pattern or any_of, exactly one of tool/reply,
// args only alongside a tool, a valid regex) — a malformed rules file is a
// startup error, never a silent half-deck.
func LoadRules(data []byte) (*Rules, error) {
	var raw struct {
		Rules []struct {
			Pattern any            `yaml:"pattern"`
			AnyOf   any            `yaml:"any_of"`
			Tool    string         `yaml:"tool"`
			Args    map[string]any `yaml:"args"`
			Reply   string         `yaml:"reply"`
		} `yaml:"rules"`
		Fallback struct {
			Reply string `yaml:"reply"`
		} `yaml:"fallback"`
	}
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("fake: decode rules: %w", err)
	}
	rules := make([]rule, 0, len(raw.Rules))
	for i, r := range raw.Rules {
		m, err := decodeMatcher(r.Pattern, r.AnyOf)
		if err != nil {
			return nil, fmt.Errorf("fake: rule %d: %w", i, err)
		}
		var tool string
		var args map[string]any
		switch {
		case r.Tool == "" && r.Reply == "":
			return nil, fmt.Errorf("fake: rule %d has neither tool nor reply", i)
		case r.Tool != "" && r.Reply != "":
			return nil, fmt.Errorf("fake: rule %d has both tool and reply", i)
		case r.Reply != "" && r.Args != nil:
			return nil, fmt.Errorf("fake: rule %d has reply and args", i)
		case r.Tool != "":
			tool, args = r.Tool, r.Args
		}
		rules = append(rules, rule{match: m, tool: tool, args: args, reply: r.Reply})
	}
	return &Rules{rules: rules, reply: raw.Fallback.Reply}, nil
}

// decodeMatcher accepts:
//   - string                                  → one substring entry
//   - [entry, ...]                            → AND
//   - {any_of: [entry, ...]}                  → OR
//     an entry is a string or {regex: "..."}.
func decodeMatcher(pattern, anyOf any) (matcher, error) {
	switch {
	case pattern != nil && anyOf != nil:
		return nil, fmt.Errorf("pattern and any_of are both set — a rule has one")
	case pattern == nil && anyOf == nil:
		return nil, fmt.Errorf("no pattern or any_of")
	case anyOf != nil:
		entries, err := decodeEntries(anyOf, "any_of")
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("any_of has no entries")
		}
		return orMatcher(entries), nil
	default:
		switch p := pattern.(type) {
		case string:
			if p == "" {
				return nil, fmt.Errorf("pattern is empty")
			}
			return andMatcher{substrEntry{sub: p}}, nil
		case []any:
			entries, err := decodeEntries(p, "pattern")
			if err != nil {
				return nil, err
			}
			if len(entries) == 0 {
				return nil, fmt.Errorf("pattern has no entries")
			}
			return andMatcher(entries), nil
		case map[string]any:
			if v, ok := p["any_of"]; ok {
				entries, err := decodeEntries(v, "any_of")
				if err != nil {
					return nil, err
				}
				if len(entries) == 0 {
					return nil, fmt.Errorf("any_of has no entries")
				}
				return orMatcher(entries), nil
			}
			return nil, fmt.Errorf("pattern map has no any_of key")
		default:
			return nil, fmt.Errorf("pattern is %T, want string, list or {any_of: [...]}", p)
		}
	}
}

func decodeEntries(v any, where string) ([]substrEntry, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is %T, want a list of entries", where, v)
	}
	out := make([]substrEntry, 0, len(list))
	for i, e := range list {
		switch entry := e.(type) {
		case string:
			if entry == "" {
				return nil, fmt.Errorf("%s entry %d is empty", where, i)
			}
			out = append(out, substrEntry{sub: entry})
		case map[string]any:
			if len(entry) != 1 {
				return nil, fmt.Errorf("%s entry %d is a map with %d keys, want exactly {regex: \"...\"}", where, i, len(entry))
			}
			if re, ok := entry["regex"]; ok {
				pattern, ok := re.(string)
				if !ok {
					return nil, fmt.Errorf("%s entry %d: regex is %T, want a string", where, i, re)
				}
				compiled, err := regexp.Compile(pattern)
				if err != nil {
					return nil, fmt.Errorf("%s entry %d: regex %q: %w", where, i, pattern, err)
				}
				out = append(out, substrEntry{re: compiled})
				continue
			}
			return nil, fmt.Errorf("%s entry %d is a map without {regex: ...}; unknown keys are not accepted", where, i)
		default:
			return nil, fmt.Errorf("%s entry %d is %T, want a string or {regex: \"...\"}", where, i, e)
		}
	}
	return out, nil
}

// Complete evaluates the rules against the last user message. Tool calls are
// emitted with sequential fake ids; template variables ({{msg}}, {{hit}},
// {{phone}}, {{name}}, {{address}}) are substituted before the args go out.
// A nonexistent rules table or a message with no user turn (and no fallback)
// yields the ClosingReply so a conversation never stalls.
func (r *Rules) Complete(ctx context.Context, msgs []providers.Message, tools []providers.ToolDef) (providers.Response, error) {
	var raw string
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == providers.RoleUser {
			raw = msgs[i].Content
			break
		}
	}
	if r == nil || len(r.rules) == 0 && r.reply == "" {
		return providers.Response{Text: ClosingReply}, nil
	}
	lower := strings.ToLower(raw)
	for _, rl := range r.rules {
		hit, ok := rl.match.match(lower)
		if !ok {
			continue
		}
		vars := templateVars(lower, raw, hit)
		if rl.tool != "" {
			args, err := substituteArgs(rl.args, vars)
			if err != nil {
				return providers.Response{}, fmt.Errorf("fake: rule args for %s: %w", rl.tool, err)
			}
			n := r.called.Add(1)
			return providers.Response{
				ToolCalls: []providers.ToolCall{{
					ID:        fmt.Sprintf("fake_call_%d", n),
					Name:      rl.tool,
					Arguments: args,
				}},
			}, nil
		}
		return providers.Response{Text: substitute(rl.reply, vars)}, nil
	}
	fallback := r.reply
	if fallback == "" {
		fallback = ClosingReply
	}
	return providers.Response{Text: fallback}, nil
}

// templateVars derives the loader's template variables from the message:
// phone from a match of the BD-phone shape, name/address after their markers
// (whole message when a marker is absent — degrade gracefully, never error).
func templateVars(lower, raw, hit string) map[string]string {
	vars := map[string]string{
		"msg":     raw,
		"hit":     hit,
		"phone":   "",
		"name":    raw,
		"address": raw,
	}
	if m := phoneRe.FindStringIndex(lower); m != nil {
		vars["phone"] = lower[m[0]:m[1]]
	}
	vars["name"] = fieldAfter(lower, raw, "name", true)
	vars["address"] = fieldAfter(lower, raw, "address", false)
	return vars
}

// phoneRe is the BD-phone shape the rules match (rule 3's regex) and the
// loader cuts fields on — kept in one place so a rules-file change stays in
// one file.
var phoneRe = regexp.MustCompile(`01[3-9]\d{8}`)

// fieldAfter extracts the text after the marker in the message:
//   - name (shortField): to the first of phone match / comma / next marker
//   - address: to the end of the message
//
// When the marker is absent the WHOLE message is returned — a degraded field
// is better than an error in rules mode (the fixture's contract). Byte-case
// messages whose lowered form has a different byte length (a rare Unicode
// case-fold) also degrade to the whole message: lower↔raw indices then do
// not line up.
func fieldAfter(lower, raw, marker string, shortField bool) string {
	if len(lower) != len(raw) {
		return raw
	}
	start := strings.Index(lower, marker)
	if start < 0 {
		return raw
	}
	start += len(marker)

	// Cut points in raw's byte space, all ≥ start; keep the earliest.
	cut := len(raw)
	at := func(i int, ok bool) {
		if ok && i >= start && i < cut {
			cut = i
		}
	}
	if m := phoneRe.FindStringIndex(lower); m != nil {
		at(m[0], true)
	}
	if comma := strings.IndexAny(lower[start:], ",，;；"); comma >= 0 && shortField {
		at(start+comma, true)
	}
	if next := strings.Index(lower[start:], "address"); next >= 0 {
		at(start+next, true)
	}
	sub := strings.TrimLeft(raw[start:cut], " :：,，-")
	return strings.TrimRight(sub, " \t.:；;")
}

// substituteArgs substitutes the template variables in every string value of
// the rule's args and marshals the result to JSON. It builds a copy — the
// loaded rule's args are shared between calls and must never be rewritten
// (a substituted {{hit}} would otherwise stick for later messages).
func substituteArgs(args map[string]any, vars map[string]string) (json.RawMessage, error) {
	if args == nil {
		return json.RawMessage("{}"), nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok {
			v = substitute(s, vars)
		}
		out[k] = v
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal args: %w", err)
	}
	return b, nil
}

// substitute replaces {{var}} in a single left-to-right pass, so a
// substituted value is never rescanned (a {{placeholder}} inside the user
// message — and therefore inside {{hit}}, {{name}}, … — survives verbatim)
// and the result does not depend on map iteration order. Unknown
// placeholders pass through unchanged (the loader never errors on a rule's
// text).
func substitute(s string, vars map[string]string) string {
	pairs := make([]string, 0, len(vars)*2)
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		pairs = append(pairs, "{{"+name+"}}", vars[name])
	}
	return strings.NewReplacer(pairs...).Replace(s)
}
