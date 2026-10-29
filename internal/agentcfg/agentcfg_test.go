package agentcfg_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agentcfg"
)

// valid returns a valid v1 config to mutate in tests: the platform default,
// plus the seed's persona so the shape is the one tenants actually use.
func valid() agentcfg.Config {
	cfg := agentcfg.DefaultConfig()
	cfg.Agent.Name = "Rina"
	cfg.Agent.Disclosure = "ami Dhaka Threads er AI assistant"
	cfg.Agent.Tone = "friendly"
	cfg.Agent.Emoji = "light"
	cfg.Agent.Language = "auto"
	return cfg
}

// TestDefaultConfigIsValid: DefaultConfig must be valid as saved — new configs
// start from the platform's default disclosure copy (CONCEPT §12).
func TestDefaultConfigIsValid(t *testing.T) {
	_, errs := agentcfg.Validate(agentcfg.DefaultConfig())
	if len(errs) != 0 {
		t.Fatalf("default config invalid: %v", errs)
	}
}

func TestDefaultConfigValues(t *testing.T) {
	cfg := agentcfg.DefaultConfig()
	if cfg.Agent.Disclosure != "ami AI assistant" {
		t.Errorf("disclosure %q", cfg.Agent.Disclosure)
	}
	if cfg.Agent.Tone != "friendly" || cfg.Agent.Emoji != "none" || cfg.Agent.Language != "auto" {
		t.Errorf("agent defaults: %+v", cfg.Agent)
	}
	if cfg.Agent.MaxReplyChars != 600 {
		t.Errorf("max_reply_chars %d, want 600", cfg.Agent.MaxReplyChars)
	}
	pm := cfg.Commerce.PaymentMethods
	if len(pm) != 1 || pm[0].Method != "cod" || pm[0].Prepay != "none" {
		t.Errorf("payment methods: %+v", pm)
	}
	if cfg.Commerce.DeliveryCharge.Flat != 60 {
		t.Errorf("delivery_charge.flat %d, want 60", cfg.Commerce.DeliveryCharge.Flat)
	}
	if cfg.Commerce.MaxQtyPerOrder != 5 {
		t.Errorf("max_qty_per_order %d, want 5", cfg.Commerce.MaxQtyPerOrder)
	}
	if !slices.Equal(cfg.Commerce.RequiredFields, []string{"name", "phone", "address"}) {
		t.Errorf("required_fields %v", cfg.Commerce.RequiredFields)
	}
	if cfg.Handover.QuietMinutes != 60 {
		t.Errorf("quiet_minutes %d, want 60", cfg.Handover.QuietMinutes)
	}
	if cfg.Guardrails.UnknownAnswer != "say_not_listed" {
		t.Errorf("unknown_answer %q, want say_not_listed", cfg.Guardrails.UnknownAnswer)
	}
	if cfg.Schema != agentcfg.Schema {
		t.Errorf("schema %d, want %d", cfg.Schema, agentcfg.Schema)
	}
}

// TestConfigRoundTrip: Encode → Decode → re-Encode is exact — the same struct
// and the same document (the form's round trip, T18).
func TestConfigRoundTrip(t *testing.T) {
	cfg := valid()
	cfg.Commerce.PaymentMethods = append(cfg.Commerce.PaymentMethods,
		agentcfg.PaymentMethod{Method: "bkash", Prepay: "full", Instructions: "Send to merchant"})
	cfg.Knowledge.FAQ = []agentcfg.FAQItem{{Q: "delivery koto?", A: "60 taka."}}
	cfg.Handover.Keywords = []string{"manager", "human"}
	cfg.Guardrails.BannedTopics = []string{"politics"}

	doc, err := agentcfg.Encode(cfg)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, errs, err := agentcfg.Decode(doc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(errs) != 0 {
		t.Fatalf("decode errors: %v", errs)
	}
	if !slices.EqualFunc([]agentcfg.Config{decoded}, []agentcfg.Config{cfg}, func(a, b agentcfg.Config) bool {
		return equalConfig(a, b)
	}) {
		t.Fatalf("round trip changed the config:\n%+v\n%+v", decoded, cfg)
	}
	doc2, err := agentcfg.Encode(decoded)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if string(doc2) != string(doc) {
		t.Fatalf("re-encoded document differs:\n%s\n%s", doc, doc2)
	}
}

// equalConfig compares two configs deep (their types contain slices, so =]
// struct equality is unavailable).
func equalConfig(a, b agentcfg.Config) bool {
	aDoc, aErr := agentcfg.Encode(a)
	bDoc, bErr := agentcfg.Encode(b)
	if aErr != nil || bErr != nil {
		return false
	}
	return string(aDoc) == string(bDoc)
}

// findErr locates one field's error in a validation list.
func findErr(t *testing.T, errs agentcfg.ValidationErrors, field string) agentcfg.ValidationError {
	t.Helper()
	for _, e := range errs {
		if e.Field == field {
			return e
		}
	}
	t.Fatalf("no error for field %q in %v", field, errs)
	return agentcfg.ValidationError{}
}

func fieldNames(errs agentcfg.ValidationErrors) []string {
	names := make([]string, len(errs))
	for i, e := range errs {
		names[i] = e.Field
	}
	return names
}

// Every rule names its field; the §12 disclosure rule first.
func TestValidationNamesFields(t *testing.T) {
	t.Run("disclosure empty", func(t *testing.T) {
		cfg := valid()
		cfg.Agent.Disclosure = "   "
		_, errs := agentcfg.Validate(cfg)
		if e := findErr(t, errs, "agent.disclosure"); !strings.Contains(e.Message, "must not be empty") {
			t.Fatalf("agent.disclosure: %q, want the emptiness rule", e.Message)
		}
	})

	t.Run("bad enums", func(t *testing.T) {
		cfg := valid()
		cfg.Agent.Tone = "sassy"
		cfg.Agent.Emoji = ""
		cfg.Agent.Language = "bn-en"
		_, errs := agentcfg.Validate(cfg)
		if len(errs) != 3 {
			t.Fatalf("want 3 enum errors, got %v", errs)
		}
		findErr(t, errs, "agent.tone")
		findErr(t, errs, "agent.emoji")
		findErr(t, errs, "agent.language")
		// unknown_answer is the one enum with a default (set separately).
		if _, errs2 := agentcfg.Validate(func() agentcfg.Config { c := valid(); c.Guardrails.UnknownAnswer = "go_away"; return c }()); len(errs2) == 0 {
			t.Fatal("a bad unknown_answer was accepted")
		} else {
			findErr(t, errs2, "guardrails.unknown_answer")
		}
	})

	t.Run("ranges", func(t *testing.T) {
		cfg := valid()
		cfg.Agent.MaxReplyChars = 50
		cfg.Commerce.DeliveryCharge.Flat = -1
		cfg.Commerce.MaxQtyPerOrder = 101
		cfg.Handover.QuietMinutes = 1441
		_, errs := agentcfg.Validate(cfg)
		if len(errs) != 4 {
			t.Fatalf("want 4 field errors, got %v (%v)", fieldNames(errs), errs)
		}
		findErr(t, errs, "agent.max_reply_chars")
		findErr(t, errs, "commerce.delivery_charge.flat")
		findErr(t, errs, "commerce.max_qty_per_order")
		findErr(t, errs, "handover.quiet_minutes")
	})

	t.Run("payment methods", func(t *testing.T) {
		cfg := valid()
		cfg.Commerce.PaymentMethods = nil
		_, errs := agentcfg.Validate(cfg)
		if e := findErr(t, errs, "commerce.payment_methods"); !strings.Contains(e.Message, "at least one") {
			t.Fatalf("commerce.payment_methods: %q", e.Message)
		}
	})

	t.Run("required fields", func(t *testing.T) {
		cfg := valid()
		cfg.Commerce.RequiredFields = []string{"name", "email", "phone"}
		_, errs := agentcfg.Validate(cfg)
		if len(errs) != 2 {
			t.Fatalf("want 2 field errors (bad item + missing address), got %v", errs)
		}
		findErr(t, errs, "commerce.required_fields[1]")
		findErr(t, errs, "commerce.required_fields")
	})

	t.Run("over-long text", func(t *testing.T) {
		cfg := valid()
		cfg.Agent.Name = strings.Repeat("x", 65)
		cfg.Agent.Greeting = strings.Repeat("x", 513)
		cfg.Business.StoreName = strings.Repeat("x", 129)
		_, errs := agentcfg.Validate(cfg)
		findErr(t, errs, "agent.name")
		findErr(t, errs, "agent.greeting")
		findErr(t, errs, "business.store_name")
	})

	t.Run("array caps", func(t *testing.T) {
		cfg := valid()
		cfg.Commerce.PaymentMethods = make([]agentcfg.PaymentMethod, 2)
		cfg.Commerce.PaymentMethods[0] = agentcfg.PaymentMethod{Method: "cod", Prepay: "none"}
		cfg.Commerce.PaymentMethods[1] = agentcfg.PaymentMethod{Method: "westerUnion", Prepay: "none"}
		cfg.Knowledge.FAQ = make([]agentcfg.FAQItem, 51)
		cfg.Handover.Keywords = make([]string, 21)
		cfg.Guardrails.BannedTopics = make([]string, 21)
		_, errs := agentcfg.Validate(cfg)
		findErr(t, errs, "commerce.payment_methods[1].method")
		findErr(t, errs, "knowledge.faq")
		findErr(t, errs, "handover.keywords")
		findErr(t, errs, "guardrails.banned_topics")
	})
}

// TestZeroValuesGetDefaults: a zero value means "platform default" on save —
// the numeric scalars and the one defaulted enum.
func TestZeroValuesGetDefaults(t *testing.T) {
	cfg := agentcfg.Config{
		Schema: agentcfg.Schema,
		Agent:  agentcfg.Agent{Disclosure: "x", Tone: "friendly", Emoji: "none", Language: "auto"},
		Commerce: agentcfg.Commerce{
			PaymentMethods: []agentcfg.PaymentMethod{{Method: "cod", Prepay: "none"}},
			RequiredFields: []string{"phone", "address"},
		},
	}
	norm, errs := agentcfg.Validate(cfg)
	if len(errs) != 0 {
		t.Fatalf("minimal config rejected: %v", errs)
	}
	if norm.Agent.MaxReplyChars != 600 || norm.Commerce.MaxQtyPerOrder != 5 || norm.Handover.QuietMinutes != 60 {
		t.Fatalf("defaults not applied: %+v", norm)
	}
	if norm.Guardrails.UnknownAnswer != "say_not_listed" {
		t.Fatalf("unknown_answer default not applied: %q", norm.Guardrails.UnknownAnswer)
	}
}

// TestUnknownFieldNamed: strict decoding — any unknown field, at any depth, is
// rejected with the full path named (never silently ignored).
func TestUnknownFieldNamed(t *testing.T) {
	cases := []struct {
		name  string
		doc   string
		field string
	}{
		{"top level", `{"schema":1,"bogus":1}`, "bogus"},
		{"agent", `{"schema":1,"agent":{"disclosure":"x","nickname":"n"}}`, "agent.nickname"},
		{"payment method", `{"schema":1,"commerce":{"payment_methods":[{"method":"cod","prepay":"none","fee":1}],"required_fields":["phone","address"],"delivery_charge":{"flat":0}}}`, "commerce.payment_methods[0].fee"},
		{"faq item", `{"schema":1,"knowledge":{"faq":[{"q":"a","a":"b","source":3}]},"commerce":{"payment_methods":[{"method":"cod","prepay":"none"}],"required_fields":["phone","address"],"delivery_charge":{"flat":0}}}`, "knowledge.faq[0].source"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs, err := agentcfg.Decode([]byte(tc.doc))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			e := findErr(t, errs, tc.field)
			if !strings.Contains(e.Message, "unknown field") {
				t.Fatalf("%s: %q, want the unknown-field rule", tc.field, e.Message)
			}
			// Decode must only name real problems:
			if got := fieldNames(errs); len(got) != 1 {
				t.Fatalf("unexpected extra errors: %v", errs)
			}
		})
	}
}

// TestDecodeTypeErrorsNameField: a wrong type is reported on the JSON path.
func TestDecodeTypeErrorsNameField(t *testing.T) {
	_, errs, err := agentcfg.Decode([]byte(`{"schema":1,"agent":{"max_reply_chars":"lots"}}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if findErr(t, errs, "agent.max_reply_chars"); errs[0].Message == "" {
		t.Fatalf("empty type-error message: %v", errs)
	}
}

func TestDecodeDocTooBig(t *testing.T) {
	big := make([]byte, agentcfg.MaxDocBytes+1)
	if _, _, err := agentcfg.Decode(big); err == nil || !strings.Contains(err.Error(), "limit is") {
		t.Fatalf("oversized document accepted: %v", err)
	}
	if _, _, err := agentcfg.Decode([]byte(`not json`)); err == nil {
		t.Fatal("unparseable document accepted")
	}
}

func TestEncodeRejectsInvalid(t *testing.T) {
	cfg := valid()
	cfg.Agent.Disclosure = ""
	_, err := agentcfg.Encode(cfg)
	var errs agentcfg.ValidationErrors
	if !asErrors(err, &errs) {
		t.Fatalf("Encode returned %v, want ValidationErrors", err)
	}
	findErr(t, errs, "agent.disclosure")
}

func asErrors(err error, target *agentcfg.ValidationErrors) bool {
	e, ok := err.(agentcfg.ValidationErrors)
	if ok {
		*target = e
	}
	return ok
}

// TestSchemaEnforced: the schema version must be the frozen 1.
func TestSchemaEnforced(t *testing.T) {
	cfg := valid()
	cfg.Schema = 2
	_, errs := agentcfg.Validate(cfg)
	findErr(t, errs, "schema")
}

// The marshaled document is ordinary JSON the console can serve verbatim:
// sanity-check one key of the rendered body round-trips through plain json.
func TestEncodeIsPlainJSON(t *testing.T) {
	doc, err := agentcfg.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(doc, &generic); err != nil {
		t.Fatalf("encode output is not plain JSON: %v", err)
	}
	for _, key := range []string{"schema", "agent", "business", "commerce", "knowledge", "handover", "guardrails"} {
		if _, ok := generic[key]; !ok {
			t.Errorf("encode output dropped key %q", key)
		}
	}
}
