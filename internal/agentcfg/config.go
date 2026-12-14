// Package agentcfg owns agent configuration v1 (BUILD-PLAN §7.4): the frozen
// types, the platform defaults, strict validation with field-level errors, and
// the versioned store behind tenant_settings + tenant_config_versions.
//
// Every save writes an immutable history row and bumps tenant_settings.version
// in the caller's transaction (optimistic: the save names the version it
// edited; a stale one fails with nothing written). Conversations pin the
// version they started with (CONCEPT §15) and load config from the history.
package agentcfg

// Schema is the only config schema version strict decoding accepts.
const Schema = 1

// MaxDocBytes is the whole-document ceiling: a config document larger than
// this is rejected before decoding (documented in §7.4).
const MaxDocBytes = 64 << 10 // 64 KiB

// Config is the tenant's agent configuration (§7.4; frozen shape).
type Config struct {
	Schema     int        `json:"schema"`
	Agent      Agent      `json:"agent"`
	Business   Business   `json:"business"`
	Commerce   Commerce   `json:"commerce"`
	Knowledge  Knowledge  `json:"knowledge"`
	Handover   Handover   `json:"handover"`
	Guardrails Guardrails `json:"guardrails"`
}

type Agent struct {
	Name          string `json:"name"`            // display persona name; ≤ 64 chars
	Disclosure    string `json:"disclosure"`      // required — never a deceptive persona (CONCEPT §12); ≤ 512 chars
	Tone          string `json:"tone"`            // "friendly" | "formal" | "playful"
	Emoji         string `json:"emoji"`           // "none" | "light" | "rich"
	Language      string `json:"language"`        // "auto" | "bn" | "banglish" | "en"
	Greeting      string `json:"greeting"`        // ≤ 512 chars
	MaxReplyChars int    `json:"max_reply_chars"` // 100–2000; default 600
}

type Business struct {
	StoreName    string `json:"store_name"`    // ≤ 128 chars
	About        string `json:"about"`         // ≤ 1024 chars
	Hours        string `json:"hours"`         // ≤ 256 chars
	ServiceArea  string `json:"service_area"`  // ≤ 256 chars
	DeliveryTime string `json:"delivery_time"` // ≤ 256 chars
}

type Commerce struct {
	PaymentMethods []PaymentMethod `json:"payment_methods"` // at least one
	DeliveryCharge DeliveryCharge  `json:"delivery_charge"`
	MaxQtyPerOrder int             `json:"max_qty_per_order"` // 1–100; default 5
	RequiredFields []string        `json:"required_fields"`   // subset of {name, phone, address}; must include phone + address
}

type PaymentMethod struct {
	Method       string `json:"method"`       // "cod" | "bkash" | "nagad" | "bank"
	Prepay       string `json:"prepay"`       // "none" | "delivery_charge" | "full"
	Instructions string `json:"instructions"` // ≤ 512 chars
}

// DeliveryCharge is flat Bangladeshi Taka in Sprint 1 (§7.4 — zone-based
// charges need the address zone, a §7.2 contract change, Sprint 2).
type DeliveryCharge struct {
	Flat int `json:"flat"` // BDT, ≥ 0
}

type Knowledge struct {
	Policies Policies  `json:"policies"`
	FAQ      []FAQItem `json:"faq"` // ≤ 50 items
}

type Policies struct {
	Returns  string `json:"returns"`  // ≤ 1024 chars
	Exchange string `json:"exchange"` // ≤ 1024 chars
	Warranty string `json:"warranty"` // ≤ 1024 chars
}

type FAQItem struct {
	Q string `json:"q"` // ≤ 512 chars
	A string `json:"a"` // ≤ 1024 chars
}

type Handover struct {
	Keywords     []string `json:"keywords"`      // ≤ 20 items, each ≤ 64 chars
	Message      string   `json:"message"`       // ≤ 512 chars
	QuietMinutes int      `json:"quiet_minutes"` // 0–1440; default 60
}

type Guardrails struct {
	BannedTopics  []string `json:"banned_topics"`  // ≤ 20 items, each ≤ 64 chars
	UnknownAnswer string   `json:"unknown_answer"` // "say_not_listed" | "escalate"; default "say_not_listed"
}
