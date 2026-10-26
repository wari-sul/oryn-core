package orchestrator

import (
	"encoding/json"
	"strings"
	"unicode"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/agent"
)

// Customer-intent classification and turn-outcome → §7.3 event resolution
// (T9). The classifier is deliberately a small keyword/token heuristic over
// the message text (Bangla + Banglish + English variants); T11's simulator
// builds on the same lists. It decides NOTHING about commerce state — the
// frozen §7.3 machine owns every move (§4 rule 5); a false classification
// either maps to no event (no transition) or to an event the machine refuses.
//
// Matching rule: the text is lowercased and split into TOKENS (runs of
// letters, combining marks and digits; everything else — whitespace,
// punctuation, emoji — separates; ZWJ/ZWNJ are dropped so a Bangla conjunct
// written with or without them is the same token). Every keyword is matched
// as a whole token; a multi-word phrase matches as a run of consecutive
// tokens, so it must start and end on token boundaries. There is NO substring
// fallback: "no" does not match "now"/"know", "na" does not match "nagad" or
// "Banani", "pack" does not match "packaging", "hobe na" does not match
// "hobe nai". A single-word entry in a *Phrases list is a whole-token match.
//
// Question guard: a message that reads as a question is never Affirm. It is a
// question when it contains '?' or '？' (U+FF1F), or one of the question words
// in questionTokens as a whole token ("koto", "kobe", "kemon", "keno", "ki",
// "naki", "kothay", "কত", "কবে", "কেমন", "কি", "কী"). "total koto hobe?" and
// "delivery kobe hobe?" carry the affirm token "hobe" but ask something; the
// checkout affirm-commit decrements stock, so a question must not commit.
// Deny and Status are unaffected by the guard. A bare "hobe" / "ha hobe"
// reply still affirms.

// statusKeywords raise the Flow B branch (read-only order status reply; no
// machine event).
var statusTokens = []string{
	"status", "track", "kothay", "কোথায়",
}
var statusPhrases = []string{
	"where is my order", "order status", "order ta kothay", "amar order er khobor",
	"order number", "order id", "kothay amar order", "track koro", "order er khobor",
}

// affirmTokens accept the confirmation the checkout quote asks for
// (checkout_collect state + stored quote). The bare "ache" deliberately is
// NOT one: every availability question ("r blue L ache?") contains it; the
// acceptance sense rides the phrases ("thik ache", "order kore dao").
var affirmTokens = []string{
	"yes", "yeah", "yeps", "ok", "okay", "confirm", "hae", "হ্যাঁ",
	"thik", "hobe", "koren", "korbo", "pack", "kori",
}
var affirmPhrases = []string{
	"confirm koren", "confirm korbo", "thik ache", "order kore dao",
	"order ta dao", "kinbo", "nibo", "paiso",
}

// denyTokens refuse (stay; the agent's reply already asks again).
var denyTokens = []string{
	"no", "nah", "nope", "na", "না", "cancel", "nao", "niyo", "bad",
}
var denyPhrases = []string{
	"hobe na", "bad dao", "lagbe na", "nage hobe", "kinbo na",
}

// questionTokens are the Bangla/Banglish question words; any one as a whole
// token makes the message a question (see the question guard above).
var questionTokens = []string{
	"koto", "kobe", "kemon", "keno", "ki", "naki", "kothay",
	"কত", "কবে", "কেমন", "কি", "কী",
}

// Intent is the classified customer message.
type Intent struct {
	Status bool
	Affirm bool
	Deny   bool
}

// Classify maps one message to the intent flags. Handover is NOT here — it is
// tenant-configured (cfg.Handover.Keywords) and checked first in the flow.
func Classify(text string) Intent {
	lower := strings.ToLower(text)
	tokens := tokenize(lower)
	has := func(list []string) bool {
		for _, k := range list {
			if contains(tokens, k) {
				return true
			}
		}
		return false
	}
	phrases := func(list []string) bool { return hasPhrase(list, tokens) }
	want := Intent{
		Status: has(statusTokens) || phrases(statusPhrases),
		Affirm: has(affirmTokens) || phrases(affirmPhrases),
		Deny:   has(denyTokens) || phrases(denyPhrases),
	}
	// A refusal is a refusal even when its words also carry an affirm token
	// ("hobe na", "nage hobe"): the checkout affirm-commit reads Affirm, so a
	// coincidental token must never read as a confirmation.
	if want.Deny {
		want.Affirm = false
	}
	// A question is never a confirmation (see the question guard above).
	if want.Affirm && isQuestion(lower, tokens) {
		want.Affirm = false
	}
	return want
}

// isQuestion reports whether the message reads as a question: a '?' / '？'
// anywhere, or a question word as a whole token.
func isQuestion(lower string, tokens []string) bool {
	if strings.ContainsAny(lower, "?？") {
		return true
	}
	for _, q := range questionTokens {
		if contains(tokens, q) {
			return true
		}
	}
	return false
}

// HandoverKeyword reports whether the §7.4 code-enforced handover keywords
// (from the conversation's pinned config) appear in the message — checked
// FIRST in any non-terminal state (§7.4: a keyword match moves the
// conversation to escalated and sends handover.message).
//
// Same token rule as Classify: a single-word keyword matches a whole token, a
// multi-word keyword matches a run of consecutive tokens; no substrings
// ("manager" does not fire on "managerial"). A keyword with no letters, marks
// or digits at all (an emoji such as "😡") has no tokens to match, so it is
// matched as a plain substring of the lowercased text.
func HandoverKeyword(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	tokens := tokenize(lower)
	for _, k := range keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if kt := tokenize(k); len(kt) > 0 {
			if hasRun(tokens, kt) {
				return true
			}
		} else if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// tokenize splits lowercased text into tokens: maximal runs of letters,
// combining marks (Bangla virama, vowel signs, candrabindu: Mn/Mc) and digits.
// Everything else separates. ZWJ/ZWNJ (U+200D/U+200C, category Cf) are removed
// first so they neither split a Bangla word nor make "হ্যাঁ" with and without
// them differ; keywords and phrases go through the same function.
func tokenize(lower string) []string {
	lower = strings.Map(func(r rune) rune {
		if r == '\u200c' || r == '\u200d' {
			return -1
		}
		return r
	}, lower)
	return strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	})
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// hasPhrase reports whether any phrase occurs in tokens as a run of
// consecutive whole tokens (a one-word phrase is a plain token match).
func hasPhrase(list []string, tokens []string) bool {
	for _, p := range list {
		if hasRun(tokens, tokenize(p)) {
			return true
		}
	}
	return false
}

// hasRun reports whether run occurs in tokens as consecutive elements. An
// empty run never matches.
func hasRun(tokens, run []string) bool {
	if len(run) == 0 {
		return false
	}
	for i := 0; i+len(run) <= len(tokens); i++ {
		j := 0
		for j < len(run) && tokens[i+j] == run[j] {
			j++
		}
		if j == len(run) {
			return true
		}
	}
	return false
}

// catalogVariantRef mirrors tools' conversations.state.catalog_variants entry
// (id, sku, attrs) — the variant-answer heuristic's matching data (kept as a
// local shape so the orchestrator never imports more of tools than the
// registry).
type catalogVariantRef struct {
	ID    string          `json:"id"`
	SKU   string          `json:"sku"`
	Attrs json.RawMessage `json:"attrs,omitempty"`
}

// catalogVariants decodes the state key the catalog tool persists on every
// found result (list replaced wholesale on each found lookup — the freshest
// catalog answer is the one the customer is choosing from).
type catalogVariants []catalogVariantRef

// attrTokens flattens one variant's attrs JSON values ({"color":"blue",
// "size":"M"} → ["blue", "m"]) into lowercase tokens.
func (v catalogVariantRef) attrTokens() []string {
	var m map[string]any
	if err := json.Unmarshal(v.Attrs, &m); err != nil {
		return nil
	}
	var out []string
	for _, val := range m {
		s, ok := val.(string)
		if !ok || s == "" {
			continue
		}
		out = append(out, tokenize(strings.ToLower(s))...)
	}
	return out
}

// matchVariant applies the T9 variant-answer heuristic to the message: the
// text names the variant by its SKU (substring, case-insensitive) or by
// EVERY attr-value token (e.g. "blue m"). Exactly one matching catalog
// variant → variant_selected (the matched id is returned for the price-
// snapshot narrowing); zero or several stays ambiguous → no event, the
// agent's reply asks which one.
func matchVariant(text string, list catalogVariants) (matched string, ok bool) {
	if len(list) == 0 {
		return "", false
	}
	lower := strings.ToLower(text)
	tokens := tokenize(lower)
	var found []string
	for _, v := range list {
		switch {
		case v.SKU != "" && strings.Contains(lower, strings.ToLower(v.SKU)):
			found = append(found, v.ID)
		case len(v.attrTokens()) > 0 && everyTokenIn(tokens, v.attrTokens()):
			found = append(found, v.ID)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

func everyTokenIn(tokens, need []string) bool {
	for _, n := range need {
		if !contains(tokens, n) {
			return false
		}
	}
	return true
}

// turnCall is one executed tool call, pre-parsed for the event resolution:
// provider tool calls arrive as §7.2 JSON strings; the resolver reads only
// the fields the mapping needs and ignores everything else.
type turnCall struct {
	name   string
	found  bool // catalog_lookup: found
	qty    int  // stock_check: qty_available
	ok     bool // checkout_collect: ok
	hasOK  bool // checkout_collect present at all
	hasQty bool // stock_check present at all
}

func parseTurnCalls(calls []agent.ToolCallRecord) []turnCall {
	out := make([]turnCall, 0, len(calls))
	for _, c := range calls {
		tc := turnCall{name: c.Name}
		var m map[string]any
		if err := json.Unmarshal([]byte(c.Result), &m); err == nil {
			if b, ok := m["found"].(bool); ok {
				tc.found = b
			}
			switch n := m["qty_available"].(type) {
			case float64:
				tc.qty, tc.hasQty = int(n), true
			}
			if b, ok := m["ok"].(bool); ok {
				tc.ok, tc.hasOK = b, true
			}
		}
		out = append(out, tc)
	}
	return out
}

// resolveTurnEvents maps ONE customer turn to the §7.3 machine events it
// implies (the brief's per-state mapping, generalized into a transducer over
// the turn's tool calls so a provider turn that does two steps — e.g.
// confirms the variant AND checks stock — still advances the machine
// honestly). events come back in order; each is legal for the cursor it
// reaches (the caller applies them with Apply and stops at the first error —
// a refusal means the heuristic mis-mapped, which is louder than a silent
// skip). resolvedNone: the reply stands alone, no event.
//
// Per-state mapping (BUILD-PLAN §8 T9):
//
//	new             → greeted (always; the first open turn greets — T6's move)
//	greeting        → catalog_lookup(found) → product_found
//	                  ALSO a variant-answer message → product_found + variant_selected
//	                  (the catalog was already resolved; the message picked one)
//	product_lookup  → catalog_lookup(found) → variant_selected (the call narrowed
//	                  the snapshot) · or a variant-answer message → variant_selected
//	variant_select  → stock_check.qty>0 → in_stock · qty==0 → out_of_stock
//	                  ALSO checkout_collect(ok) → in_stock + checkout_collected
//	                  (a valid quote means the variant+stock questions are answered)
//	availability    → checkout_collect(ok) → checkout_collected
//
// An event the heuristic adds never invents state: state moves only through
// Apply; the affirm→order_commit branch is the flow's (flow.go), not here.
func resolveTurnEvents(start State, calls []turnCall, msgText string, list catalogVariants) (events []Event, cursor State, variantHit string) {
	cursor = start
	events = []Event{}

	// The first open turn always greets (T6's move); the SAME turn's tool
	// results keep resolving from greeting — a provider turn that greets AND
	// answers the product question advances the machine honestly in one go.
	if cursor == StateNew {
		events = append(events, EventGreeted)
		cursor = StateGreeting
	}

	for _, tc := range calls {
		switch cursor {
		case StateGreeting:
			if tc.name == "catalog_lookup" && tc.found {
				events = append(events, EventProductFound)
				cursor = StateProductLookup
			}
		case StateProductLookup:
			if tc.name == "catalog_lookup" && tc.found {
				events = append(events, EventVariantSelected)
				cursor = StateVariantSelect
			}
		case StateVariantSelect:
			if tc.name == "stock_check" && tc.hasQty {
				if tc.qty > 0 {
					events = append(events, EventInStock)
					cursor = StateAvailability
				} else {
					events = append(events, EventOutOfStock)
					cursor = StateSoldOut
				}
			}
		case StateAvailability:
			if tc.name == "checkout_collect" && tc.hasOK && tc.ok {
				events = append(events, EventCheckoutCollected)
				cursor = StateCheckoutCollect
			}
		}
	}
	// Message-level heuristics AFTER the call walk: the snapshot/catalog list
	// then reflects the turn's OWN lookups (the customer names something the
	// catalog just answered or answered earlier).
	switch cursor {
	case StateGreeting:
		// A variant answer with the catalog already resolved skips straight
		// to the variant question: greeting → product_lookup → variant_select.
		if id, ok := matchVariant(msgText, list); ok {
			events = append(events, EventProductFound, EventVariantSelected)
			cursor = StateVariantSelect
			variantHit = id
		}
	case StateProductLookup:
		// A variant answer picks from the catalog (its list may have been
		// resolved by THIS turn's lookup — the found call right before it
		// counts; the message named the SKU it returned).
		if id, ok := matchVariant(msgText, list); ok && (len(events) == 0 || events[len(events)-1] == EventProductFound) {
			events = append(events, EventVariantSelected)
			cursor = StateVariantSelect
			variantHit = id
		}
	case StateVariantSelect:
		// checkout_collect ran in the variant state (provider combined the
		// steps): a valid quote answers variant AND stock.
		if tcContainsOK(calls) && len(events) == 0 {
			events = append(events, EventInStock, EventCheckoutCollected)
			cursor = StateCheckoutCollect
		}
	}
	return events, cursor, variantHit
}

func tcContainsOK(calls []turnCall) bool {
	for _, tc := range calls {
		if tc.name == "checkout_collect" && tc.hasOK && tc.ok {
			return true
		}
	}
	return false
}
