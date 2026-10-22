package agent

import (
	"regexp"
	"strconv"
	"strings"
)

// GuardrailFallbackText replaces a reply whose numeric stock/price claim has
// no source (BUILD-PLAN §8 T7): the agent never states a number it cannot
// back.
const GuardrailFallbackText = "Sorry — I need to verify that detail. One moment while I check."

// claimRe matches a numeric claim in the final reply: a number adjacent to
// the taka/stock wording, from either side:
//
//	৳1,500   ৳60            (the currency symbol)
//	Tk 1500  BDT: 60  taka 1500
//	stock: 20  quantity 5  pcs 20
//	1290 taka  20 pcs  price 1500
//
// Word matches are case-insensitive. The claim's digit runs ("1,500" →
// "1500") are what the check compares.
var claimRe = regexp.MustCompile(
	`(?i)` +
		`৳\s*[\d][\d,]*(?:\.\d+)?` + // ৳1,500 / ৳60
		`|(?:\btk\b|\bbdt\b|\btaka\b|\bprice\b|\bstock\b|\bpcs\b|\bquantity\b|\bqty\b)\s*:?\s*[\d][\d,]*(?:\.\d+)?` + // "Tk 1500"
		`|[\d][\d,]*(?:\.\d+)?\s*(?:\btk\b|\bbdt\b|\btaka\b|price\b|stock\b|pcs\b|quantity\b|qty\b|টাকা)`) // "1290 taka" / "20 pcs" / "১২৯০ টাকা"-adjacent digits

// digitsRe extracts the digit runs of a claim ("৳1,500" → "1500") and of each
// source.
var digitsRe = regexp.MustCompile(`\d+`)

// CheckGuardrail scans the final reply for numeric stock/price claims: every
// such claim's digits must appear in one of the sources — this turn's tool
// results, the A3-6 price snapshot and the current quote from
// conversations.state, or the pinned config's flat delivery charge. The
// comparison uses digit runs only (a "৳1,500" claim is matched by a "1500"
// or "1,500" occurrence anywhere in a source's digits). The first unbacked
// claim replaces the WHOLE reply with GuardrailFallbackText.
//
// Pure and unit-testable; the runner assembles the sources.
func CheckGuardrail(reply string, sources []string) (fixed string, tripped bool) {
	for _, claim := range claimRe.FindAllString(reply, -1) {
		digits := strings.Join(digitsRe.FindAllString(claim, -1), "")
		if digits == "" {
			continue
		}
		if !containsDigits(sources, digits) {
			return GuardrailFallbackText, true
		}
	}
	return reply, false
}

// containsDigits reports whether any source's digit runs, joined in order,
// contain the claim's digits: "৳1,290 … ৳60" joins to "1290" and "60" runs
// — a claim of either matches there.
func containsDigits(sources []string, digits string) bool {
	for _, s := range sources {
		joined := strings.Join(digitsRe.FindAllString(s, -1), "")
		if strings.Contains(joined, digits) {
			return true
		}
	}
	return false
}

// SourceFee formats the pinned config's flat delivery charge as a guardrail
// source (the ONE config figure a reply may quote, §7.4): the word form the
// prompt uses plus the bare digits, so back-free "60" claims pass.
func SourceFee(flat int) string {
	return "delivery charge: flat " + strconv.Itoa(flat) + " BDT"
}
