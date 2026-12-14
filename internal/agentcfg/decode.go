package agentcfg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// objectFields is the one place the §7.4 key set is written down: every object
// path maps to its allowed keys (unknown fields are rejected — never ignored).
// Paths ending in [] are arrays of objects; their elements carry the same key
// rule. Scalar arrays (required_fields, keywords, banned_topics) need no entry.
var objectFields = map[string]map[string]bool{
	"":                           {"schema": true, "agent": true, "business": true, "commerce": true, "knowledge": true, "handover": true, "guardrails": true},
	"agent":                      {"name": true, "disclosure": true, "tone": true, "emoji": true, "language": true, "greeting": true, "max_reply_chars": true},
	"business":                   {"store_name": true, "about": true, "hours": true, "service_area": true, "delivery_time": true},
	"commerce":                   {"payment_methods": true, "delivery_charge": true, "max_qty_per_order": true, "required_fields": true},
	"commerce.delivery_charge":   {"flat": true},
	"commerce.payment_methods[]": {"method": true, "prepay": true, "instructions": true},
	"knowledge":                  {"policies": true, "faq": true},
	"knowledge.policies":         {"returns": true, "exchange": true, "warranty": true},
	"knowledge.faq[]":            {"q": true, "a": true},
	"handover":                   {"keywords": true, "message": true, "quiet_minutes": true},
	"guardrails":                 {"banned_topics": true, "unknown_answer": true},
}

// arrayElements maps an array-of-objects field to its element-object schema
// path (the key in objectFields without the [] suffix — walkKeys decorates
// the reported path with the element's index).
var arrayElements = map[string]string{
	"commerce.payment_methods": "commerce.payment_methods",
	"knowledge.faq":            "knowledge.faq",
}

// Decode strictly parses a config document: ≤ MaxDocBytes whole, JSON typed
// against Config, no unknown field anywhere, then every §7.4 rule checked
// (zero-value defaults applied first). It returns the normalized config and
// every field-level problem, or a plain error for a structurally unreadable
// document (wrong envelope size, non-object root).
func Decode(data []byte) (Config, ValidationErrors, error) {
	if len(data) > MaxDocBytes {
		return Config{}, nil, fmt.Errorf("agentcfg: config document is %d bytes, limit is %d", len(data), MaxDocBytes)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		if te, ok := err.(*json.UnmarshalTypeError); ok && te.Field != "" {
			return Config{}, ValidationErrors{{
				Field:   te.Field,
				Message: fmt.Sprintf("cannot unmarshal %s where %s is expected", te.Value, te.Type),
			}}, nil
		}
		return Config{}, nil, fmt.Errorf("agentcfg: parse config: %w", err)
	}

	var doc any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil { // type errors already surfaced above
		return Config{}, nil, fmt.Errorf("agentcfg: re-decode config: %w", err)
	}
	var errs ValidationErrors
	walkKeys("", doc, &errs)
	if len(errs) > 0 {
		// Unknown fields are the structural problem: report them alone rather
		// than mixed with the rules' answers about a document that will not be
		// accepted either way.
		return cfg, errs, nil
	}

	norm, verrs := Validate(cfg)
	return norm, verrs, nil
}

// walkKeys rejects unknown JSON fields with the full path named
// ("agent.unknown", "commerce.payment_methods[0].foo").
func walkKeys(path string, v any, errs *ValidationErrors) {
	obj, ok := v.(map[string]any)
	if !ok {
		return // arrays of scalars and leaf values need no key walk
	}
	allowed := objectFields[baseOf(path)]
	if allowed == nil {
		return
	}
	for key, child := range obj {
		childPath := key
		if path != "" {
			childPath = path + "." + key
		}
		if !allowed[key] {
			*errs = append(*errs, ValidationError{Field: childPath, Message: "unknown field"})
			continue
		}
		switch child := child.(type) {
		case map[string]any:
			if _, known := objectFields[baseOf(childPath)]; known {
				walkKeys(childPath, child, errs)
			}
		case []any:
			if elemPath, known := arrayElements[baseOf(childPath)]; known {
				for i, el := range child {
					walkKeys(fmt.Sprintf("%s[%d]", elemPath, i), el, errs)
				}
			}
		}
	}
}

// baseOf strips a decoration index so "commerce.payment_methods[0]" resolves
// to the "commerce.payment_methods[]" schema entry.
func baseOf(path string) string {
	if i := strings.IndexByte(path, '['); i >= 0 {
		return path[:i] + "[]"
	}
	return path
}

// Encode normalizes and validates cfg, then marshals it — the incoming-bytes
// ceiling (Decode) and the persisted-bytes ceiling are both MaxDocBytes.
func Encode(cfg Config) ([]byte, error) {
	norm, errs := Validate(cfg)
	if len(errs) > 0 {
		return nil, errs
	}
	doc, err := json.Marshal(norm)
	if err != nil {
		return nil, fmt.Errorf("agentcfg: marshal config: %w", err)
	}
	if len(doc) > MaxDocBytes {
		return nil, fmt.Errorf("agentcfg: config document is %d bytes, limit is %d", len(doc), MaxDocBytes)
	}
	return doc, nil
}
