package agent

import (
	"regexp"
	"strconv"
	"strings"
)

// GuardrailFallbackText replaces a reply whose numeric stock/price claim has
// no source (BUILD-PLAN §8 T7): the agent never states a number it cannot
// back.
const GuardrailFallbackText = "Sorry, I need to verify that detail. One moment while I check."

// A number in the reply is a claim when money/stock wording touches it on
// either side: "৳1,500", "1500৳", "Tk. 1500", "1500tk", "stock: 20", "20 pcs",
// "দাম ১৫০০", "১৫০০ টাকা", "Price: **1500**".
var (
	claimBeforeRe = regexp.MustCompile(`(?i)(?:৳|টাকা|দাম|স্টক|\b(?:tk\.?|bdt|taka|dam|price|stock|pcs|quantity|qty))[\s:*]*$`)
	// "৳" must touch the number: in "size 2 ৳1290" it belongs to 1290.
	claimAfterRe = regexp.MustCompile(`(?i)^(?:৳|[\s*]*(?:টাকা|পিস|taka|(?:tk|bdt|price|stock|pcs|quantity|qty)\b))`)
)

var (
	numberRe  = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)
	groupedRe = regexp.MustCompile(`^\d{1,3}(?:,\d{2,3})*,\d{3}(?:\.\d+)?$`) // 1,290 and 1,50,000
	uuidRe    = regexp.MustCompile(`(?i)\b[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\b`)
)

// CheckGuardrail scans the final reply for numeric stock/price claims: every
// claimed number must equal a whole number in one of the sources — this
// turn's tool results, the A3-6 price snapshot and the current quote from
// conversations.state, or the pinned config's flat delivery charge. Numbers
// compare by value, so "৳1,290", "1290.00" and "১২৯০" are the same; digits
// inside a longer number or a UUID never back a claim. The first unbacked
// claim replaces the WHOLE reply with GuardrailFallbackText.
//
// Pure and unit-testable; the runner assembles the sources.
func CheckGuardrail(reply string, sources []string) (fixed string, tripped bool) {
	backed := map[string]bool{}
	for _, src := range sources {
		for _, run := range numberRe.FindAllString(uuidRe.ReplaceAllString(NormalizeBanglaDigits(src), " "), -1) {
			for _, n := range numbers(run) {
				backed[n] = true
			}
		}
	}
	text := NormalizeBanglaDigits(reply)
	for _, at := range numberRe.FindAllStringIndex(text, -1) {
		if !claimBeforeRe.MatchString(text[:at[0]]) && !claimAfterRe.MatchString(text[at[1]:]) {
			continue
		}
		for _, n := range numbers(text[at[0]:at[1]]) {
			if !backed[n] {
				return GuardrailFallbackText, true
			}
		}
	}
	return reply, false
}

// numbers splits a numberRe match into comparable values: thousands commas
// and trailing decimal zeros are dropped ("1,290.00" → "1290"), while commas
// that only separate numbers split them ("38,40" → "38", "40").
func numbers(run string) []string {
	parts := []string{strings.ReplaceAll(run, ",", "")}
	if !groupedRe.MatchString(run) {
		parts = strings.FieldsFunc(run, func(r rune) bool { return r == ',' })
	}
	for i, p := range parts {
		if strings.Contains(p, ".") {
			parts[i] = strings.TrimRight(strings.TrimRight(p, "0"), ".")
		}
	}
	return parts
}

// NormalizeBanglaDigits maps Bengali digits ০-৯ (U+09E6–U+09EF) to ASCII
// 0-9, leaving every other rune unchanged ("৪২" → "42").
func NormalizeBanglaDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '\u09e6' && r <= '\u09ef' {
			return '0' + (r - '\u09e6')
		}
		return r
	}, s)
}

// SourceFee formats the pinned config's flat delivery charge as a guardrail
// source (the ONE config figure a reply may quote, §7.4): the word form the
// prompt uses plus the bare digits, so back-free "60" claims pass.
func SourceFee(flat int) string {
	return "delivery charge: flat " + strconv.Itoa(flat) + " BDT"
}
