package agentcfg

import (
	"fmt"
	"slices"
	"strings"
)

// ValidationError names the offending config field and why it is rejected.
// Field paths are dot-separated JSON paths, with an index on repeated items:
// "agent.disclosure", "commerce.payment_methods[1].prepay".
type ValidationError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (e ValidationError) Error() string { return fmt.Sprintf("%s: %s", e.Field, e.Message) }

// ValidationErrors is a field-level error list; Error joins the entries.
type ValidationErrors []ValidationError

func (es ValidationErrors) Error() string {
	msgs := make([]string, len(es))
	for i, e := range es {
		msgs[i] = e.Error()
	}
	return "agentcfg: invalid config: " + strings.Join(msgs, "; ")
}

// Enums and caps are the §7.4 contract; each rule names its field.
var (
	toneEnum          = map[string]bool{"friendly": true, "formal": true, "playful": true}
	emojiEnum         = map[string]bool{"none": true, "light": true, "rich": true}
	languageEnum      = map[string]bool{"auto": true, "bn": true, "banglish": true, "en": true}
	methodEnum        = map[string]bool{"cod": true, "bkash": true, "nagad": true, "bank": true}
	prepayEnum        = map[string]bool{"none": true, "delivery_charge": true, "full": true}
	unknownAnswerEnum = map[string]bool{"say_not_listed": true, "escalate": true}

	// required_fields ⊆ contactFields, and §7.4 mandates phone + address —
	// delivery needs them (checkout_collect's contract cannot widen).
	contactFields = map[string]bool{"name": true, "phone": true, "address": true}
)

// DefaultConfig is the platform's starting v1 config: the platform default
// disclosure copy (CONCEPT §12 — a config never presents the agent as human),
// plain COD at the sprint's default settings. Valid as saved.
func DefaultConfig() Config {
	return Config{
		Schema: Schema,
		Agent: Agent{
			Disclosure:    "ami AI assistant",
			Tone:          "friendly",
			Emoji:         "none",
			Language:      "auto",
			MaxReplyChars: 600,
		},
		Business: Business{},
		Commerce: Commerce{
			PaymentMethods: []PaymentMethod{{Method: "cod", Prepay: "none", Instructions: ""}},
			DeliveryCharge: DeliveryCharge{Flat: 60},
			MaxQtyPerOrder: 5,
			RequiredFields: []string{"name", "phone", "address"},
		},
		Knowledge: Knowledge{Policies: Policies{}},
		Handover:  Handover{QuietMinutes: 60},
		Guardrails: Guardrails{
			BannedTopics:  []string{},
			UnknownAnswer: "say_not_listed",
		},
	}
}

// Validate normalizes cfg (applying the §7.4 zero-value defaults) and returns
// every field-level violation, empty when the config is valid.
func Validate(cfg Config) (Config, ValidationErrors) {
	var errs ValidationErrors
	add := func(field, format string, args ...any) {
		errs = append(errs, ValidationError{Field: field, Message: fmt.Sprintf(format, args...)})
	}

	// Defaults: zero means "platform default" (§7.4).
	if cfg.Agent.MaxReplyChars == 0 {
		cfg.Agent.MaxReplyChars = 600
	}
	if cfg.Commerce.MaxQtyPerOrder == 0 {
		cfg.Commerce.MaxQtyPerOrder = 5
	}
	if cfg.Handover.QuietMinutes == 0 {
		cfg.Handover.QuietMinutes = 60
	}
	if cfg.Guardrails.UnknownAnswer == "" {
		cfg.Guardrails.UnknownAnswer = "say_not_listed"
	}

	if cfg.Schema != Schema {
		add("schema", "must be %d, got %d", Schema, cfg.Schema)
	}

	// CONCEPT §12: no deceptive personas — the disclosure is the one required
	// text in the whole document.
	if strings.TrimSpace(cfg.Agent.Disclosure) == "" {
		add("agent.disclosure", "must not be empty")
	}
	addStrLen(&errs, "agent.name", cfg.Agent.Name, 64)
	addStrLen(&errs, "agent.disclosure", cfg.Agent.Disclosure, 512)
	addEnum(&errs, "agent.tone", cfg.Agent.Tone, toneEnum)
	addEnum(&errs, "agent.emoji", cfg.Agent.Emoji, emojiEnum)
	addEnum(&errs, "agent.language", cfg.Agent.Language, languageEnum)
	addStrLen(&errs, "agent.greeting", cfg.Agent.Greeting, 512)
	addIntRange(&errs, "agent.max_reply_chars", cfg.Agent.MaxReplyChars, 100, 2000)

	addStrLen(&errs, "business.store_name", cfg.Business.StoreName, 128)
	addStrLen(&errs, "business.about", cfg.Business.About, 1024)
	addStrLen(&errs, "business.hours", cfg.Business.Hours, 256)
	addStrLen(&errs, "business.service_area", cfg.Business.ServiceArea, 256)
	addStrLen(&errs, "business.delivery_time", cfg.Business.DeliveryTime, 256)

	if len(cfg.Commerce.PaymentMethods) == 0 {
		add("commerce.payment_methods", "must list at least one payment method")
	}
	for i, pm := range cfg.Commerce.PaymentMethods {
		base := fmt.Sprintf("commerce.payment_methods[%d]", i)
		addEnum(&errs, base+".method", pm.Method, methodEnum)
		addEnum(&errs, base+".prepay", pm.Prepay, prepayEnum)
		addStrLen(&errs, base+".instructions", pm.Instructions, 512)
	}
	addIntRange(&errs, "commerce.delivery_charge.flat", cfg.Commerce.DeliveryCharge.Flat, 0, 0)
	addIntRange(&errs, "commerce.max_qty_per_order", cfg.Commerce.MaxQtyPerOrder, 1, 100)

	var hasPhone, hasAddress bool
	for i, f := range cfg.Commerce.RequiredFields {
		if !contactFields[f] {
			errs = append(errs, ValidationError{
				Field:   fmt.Sprintf("commerce.required_fields[%d]", i),
				Message: fmt.Sprintf("must be one of name, phone, address (got %q)", f),
			})
			continue
		}
		hasPhone = hasPhone || f == "phone"
		hasAddress = hasAddress || f == "address"
	}
	if !hasPhone {
		add("commerce.required_fields", "must include phone")
	}
	if !hasAddress {
		add("commerce.required_fields", "must include address")
	}

	addStrLen(&errs, "knowledge.policies.returns", cfg.Knowledge.Policies.Returns, 1024)
	addStrLen(&errs, "knowledge.policies.exchange", cfg.Knowledge.Policies.Exchange, 1024)
	addStrLen(&errs, "knowledge.policies.warranty", cfg.Knowledge.Policies.Warranty, 1024)
	if len(cfg.Knowledge.FAQ) > 50 {
		add("knowledge.faq", "has %d items, at most 50", len(cfg.Knowledge.FAQ))
	}
	for i, item := range cfg.Knowledge.FAQ {
		addStrLen(&errs, fmt.Sprintf("knowledge.faq[%d].q", i), item.Q, 512)
		addStrLen(&errs, fmt.Sprintf("knowledge.faq[%d].a", i), item.A, 1024)
	}

	if len(cfg.Handover.Keywords) > 20 {
		add("handover.keywords", "has %d items, at most 20", len(cfg.Handover.Keywords))
	}
	for i, kw := range cfg.Handover.Keywords {
		addStrLen(&errs, fmt.Sprintf("handover.keywords[%d]", i), kw, 64)
	}
	addStrLen(&errs, "handover.message", cfg.Handover.Message, 512)
	addIntRange(&errs, "handover.quiet_minutes", cfg.Handover.QuietMinutes, 0, 1440)

	if len(cfg.Guardrails.BannedTopics) > 20 {
		add("guardrails.banned_topics", "has %d items, at most 20", len(cfg.Guardrails.BannedTopics))
	}
	for i, topic := range cfg.Guardrails.BannedTopics {
		addStrLen(&errs, fmt.Sprintf("guardrails.banned_topics[%d]", i), topic, 64)
	}
	addEnum(&errs, "guardrails.unknown_answer", cfg.Guardrails.UnknownAnswer, unknownAnswerEnum)

	return cfg, errs
}

func addStrLen(errs *ValidationErrors, field, value string, max int) {
	if len(value) > max {
		*errs = append(*errs, ValidationError{
			Field:   field,
			Message: fmt.Sprintf("is %d characters, at most %d", len(value), max),
		})
	}
}

func addEnum(errs *ValidationErrors, field, value string, allowed map[string]bool) {
	if !allowed[value] {
		names := make([]string, 0, len(allowed))
		for n := range allowed {
			names = append(names, `"`+n+`"`)
		}
		slices.Sort(names) // map iteration is random: keep error text stable
		*errs = append(*errs, ValidationError{
			Field:   field,
			Message: fmt.Sprintf("must be one of %s (got %q)", strings.Join(names, "|"), value),
		})
	}
}

// addIntRange checks [lo, hi]; hi = 0 means "no upper bound".
func addIntRange(errs *ValidationErrors, field string, value, lo, hi int) {
	if value < lo || (hi > 0 && value > hi) {
		if hi > 0 {
			*errs = append(*errs, ValidationError{Field: field, Message: fmt.Sprintf("must be %d–%d, got %d", lo, hi, value)})
		} else {
			*errs = append(*errs, ValidationError{Field: field, Message: fmt.Sprintf("must be ≥ %d, got %d", lo, value)})
		}
	}
}
