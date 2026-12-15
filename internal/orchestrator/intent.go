package orchestrator

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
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
// punctuation, emoji — separates; ZWJ/ZWNJ and the variation selectors / keycap
// mark are dropped so a Bangla conjunct or an emoji written with or without
// them is the same token, and a token with no letter or digit is ignored).
// Every keyword is matched as a whole token; a multi-word phrase matches as a
// run of consecutive tokens, so it must start and end on token boundaries.
// There is NO substring fallback: "no" does not match "now"/"know", "na" does
// not match "nagad" or "Banani", "pack" does not match "packaging", "hobe na"
// does not match "hobe nai". A single-word entry in a *Phrases list is a
// whole-token match. (Handover keywords are the one deliberate exception: see
// HandoverKeyword.)
//
// Affirm is the COMMIT signal: at checkout_collect it commits the order and
// decrements stock, so it is an allowlist, not a keyword hit. A message is
// Affirm only when ALL hold:
//   - it carries no '?' / '？' and no question word (questionTokens, whole
//     token: "koto", "kobe", "kemon", "keno", "ki", "naki", "kothay", "kto",
//     "kmn", "kokhon", "kivabe", "কত", "কবে", "কেমন", "কি", "কী", ...);
//   - Deny is false;
//   - at least one STRONG affirm token or phrase is present (affirmStrong*);
//   - EVERY token is in the affirm/filler allowlist (affirmFiller plus the
//     strong words). A message with any other word ("exchange hobe", "kalke
//     confirm korbo", "ok wait", "thik ache, Banani te pathan") is not a clean
//     confirmation; it goes to the LLM turn, which fails safe as a lost sale
//     and never as a wrong order.
//
// Deny is deliberately broader than Affirm, because a false Deny only loses a
// commit: besides the whole-token refusals it catches a refusal glued onto a
// verb or need-word ("korbona", "lagbena", "chaina", "নিবোনা"; gluedNegation)
// and "not", "nai", "nei", "naa", "noo…", "cancel…". Deny clears Affirm. Deny
// and Status are not affected by the question guard.
//
// Defence in depth: the allowlist alone already rejects every refusal and
// question word (none of them is an allowed token), so the Deny check and the
// question words are a second layer. T11 reuses these lists, and
// TestAffirmAllowlistInvariants pins that no allowlisted word is a deny token or
// a question word, so a future filler such as "na" or "ki" cannot reopen the
// gate.

// statusKeywords raise the Flow B branch (read-only order status reply; no
// machine event).
var statusTokens = []string{
	"status", "track", "kothay", "কোথায়",
}
var statusPhrases = []string{
	"where is my order", "order status", "order ta kothay", "amar order er khobor",
	"order number", "order id", "kothay amar order", "track koro", "order er khobor",
}

// affirmStrongTokens / affirmStrongPhrases are the words that say "yes, order
// it" on their own; Affirm needs at least one of them. The bare "ache" is NOT
// one (every availability question "r blue L ache?" contains it), nor are
// "hobe", "koren", "korbo", "kinbo": they ride along as filler only.
var affirmStrongTokens = []string{
	"ha", "hae", "haa", "haan", "ji", "jee", "yes", "yess", "yeah", "yep", "yeps",
	"ok", "okk", "okkk", "okay", "okey", "confirm", "confirmed", "thikache",
	"হ্যাঁ", "হ্যা", "জি", "ওকে", "কনফার্ম",
}
var affirmStrongPhrases = []string{
	"thik ache", "thik ase", "ঠিক আছে", "order kore dao", "order kore den",
	"order koren", "order ta dao", "confirm koren", "confirm korun", "confirm koro",
}

// affirmFillerTokens may surround a strong affirm token without spoiling it
// ("ok bhai confirm koren", "yes please confirm"). Together with the strong
// tokens and the words of the strong phrases they are the allowlist: every
// token of an Affirm message must be one of them.
var affirmFillerTokens = []string{
	"koren", "korun", "korben", "kore", "den", "din", "dao", "order", "ta", "eta",
	"thik", "ache", "ase", "hobe", "please", "plz", "pls", "bhai", "vai", "apu",
	"sir", "accha", "acha", "nibo", "kinbo", "ami", "the",
	"ঠিক", "আছে", "করুন", "অর্ডার", "দিন", "করে", "দেন", "ভাই", "আপু",
}

// affirmAllowed is the allowlist as a set (strong tokens, filler, and the
// words of the strong phrases).
var affirmAllowed = func() map[string]bool {
	m := map[string]bool{}
	for _, list := range [][]string{affirmStrongTokens, affirmFillerTokens} {
		for _, w := range list {
			m[w] = true
		}
	}
	for _, p := range affirmStrongPhrases {
		for _, w := range tokenize(p) {
			m[w] = true
		}
	}
	return m
}()

// denyTokens refuse (stay; the agent's reply already asks again). Repeated-o
// "noo…", "cancel…" (cancelled, canceled) and glued negations are handled in
// denyToken.
var denyTokens = []string{
	"no", "nah", "nope", "na", "না", "cancel", "nao", "niyo", "bad",
	"not", "nai", "nei", "naa", "dont", "don", "never",
	"নাই", "নেই", "চাইনা",
}
var denyPhrases = []string{
	"hobe na", "bad dao", "lagbe na", "nage hobe", "kinbo na",
	"lagbe nai", "dorkar nai", "dorkar na", "দরকার নাই", "দরকার নেই", "দরকার না",
}

// negSuffixes are the refusal words that get glued onto the end of a verb or
// need-word ("korbo"+"na"). Longest first is not required: every one is tried.
var negSuffixes = []string{"nai", "naa", "na", "নাই", "না"}

// negStems are the verbs and need-words a glued negation may follow. The
// generic rule (negStemEndings) covers the rest of the future/need forms.
var negStems = map[string]bool{
	"korbo": true, "korbe": true, "korben": true, "kori": true, "nibo": true, "nebo": true,
	"nite": true, "lagbe": true, "lage": true, "kinbo": true, "kinbe": true, "hobe": true,
	"hoy": true, "chai": true, "chaibo": true, "dibo": true, "debo": true, "dite": true,
	"pabo": true, "jabo": true, "parbo": true, "dorkar": true,
	"করব": true, "করবো": true, "নিব": true, "নিবো": true, "নেব": true, "নেবো": true,
	"কিনব": true, "কিনবো": true, "লাগবে": true, "লাগে": true, "হবে": true, "চাই": true,
	"দিব": true, "দিবো": true, "দেব": true, "দেবো": true, "পাব": true, "পাবো": true,
	"যাব": true, "যাবো": true, "দরকার": true,
}

// negStemEndings are the future/polite verb endings a longer stem may end in
// ("lagbe", "kinbo", "korben", "লাগবে", "নিবো"); the stem needs at least four
// runes so "bona", "kamna", "banana" never qualify.
var negStemEndings = []string{"bo", "be", "ben", "বো", "বে", "বেন"}

// questionTokens are the Bangla/Banglish question words; any one as a whole
// token makes the message a question (see the Affirm rule above).
var questionTokens = []string{
	"koto", "kobe", "kemon", "keno", "ki", "naki", "kothay",
	"kto", "kmn", "kno", "koi", "kokhon", "kivabe", "kon", "koydin", "kotodin", "kothai",
	"কত", "কবে", "কেমন", "কি", "কী", "কখন", "কিভাবে", "কোন", "কেন", "কয়",
}

// Intent is the classified customer message. Affirm is the commit signal and
// means "a clean confirmation and nothing else" (see the file comment), not
// "an affirm word occurs".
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
	hasStatus := false
	for _, k := range statusTokens {
		if contains(tokens, k) {
			hasStatus = true
			break
		}
	}
	want := Intent{
		Status: hasStatus || hasPhrase(statusPhrases, tokens),
		Deny:   hasDeny(tokens),
	}
	// A refusal is a refusal even when its words also carry an affirm token
	// ("hobe na", "ok nibona"): Affirm commits the order, so it is only ever
	// computed for a message that is not refused.
	want.Affirm = !want.Deny && affirmOnly(lower, tokens)
	return want
}

// hasDeny reports whether any token (or phrase) refuses.
func hasDeny(tokens []string) bool {
	for _, t := range tokens {
		if denyToken(t) {
			return true
		}
	}
	return hasPhrase(denyPhrases, tokens)
}

// denyToken reports whether one token is a refusal: a denyTokens entry,
// "cancel…", "noo…" (an n and two or more o), or a glued negation.
func denyToken(t string) bool {
	if contains(denyTokens, t) || strings.HasPrefix(t, "cancel") {
		return true
	}
	if len(t) >= 3 && t[0] == 'n' && strings.Trim(t[1:], "o") == "" {
		return true
	}
	return gluedNegation(t)
}

// gluedNegation reports a refusal glued onto a verb or need-word:
// "korbona", "nibonaa", "lagbena", "chaina", "কিনবোনা", "লাগবেনা". The stem
// must be a known verb/need-word (negStems) or a longer word ending in a
// future/polite verb ending (negStemEndings), so "nagad" (no suffix), "banani"
// (suffix "ni") and "kamna" (stem "kam") are not refusals.
func gluedNegation(t string) bool {
	for _, s := range negSuffixes {
		stem, ok := strings.CutSuffix(t, s)
		if !ok || stem == "" {
			continue
		}
		if negStems[stem] {
			return true
		}
		if utf8.RuneCountInString(stem) < 4 {
			continue
		}
		for _, e := range negStemEndings {
			if strings.HasSuffix(stem, e) {
				return true
			}
		}
	}
	return false
}

// affirmOnly is the commit gate: a clean confirmation with nothing else in
// it (see the file comment). The caller has already ruled out Deny.
func affirmOnly(lower string, tokens []string) bool {
	if isQuestion(lower, tokens) {
		return false
	}
	strong := hasPhrase(affirmStrongPhrases, tokens)
	for _, t := range tokens {
		if !affirmAllowed[t] {
			return false
		}
		if contains(affirmStrongTokens, t) {
			strong = true
		}
	}
	return strong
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
// Handover is the one place a token may carry a suffix, because a missed
// handover loses a customer who asked for a person: for a keyword of n tokens
// the first n-1 tokens must equal consecutive text tokens and the LAST text
// token must equal the keyword's last token or that token plus one of
// inflectionSuffixes. "manager" fires on "manager", "managerke", "managers"
// and "managerer", not on "managerial" or "submanager"; "talk to human" fires
// on "talk to humans", not on "talk to humanity". A keyword with no letters or
// digits at all (an emoji such as "😡") has no tokens to match, so it is
// matched as a plain substring of the text (invisible marks stripped from both).
func HandoverKeyword(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	tokens := tokenize(lower)
	folded := stripInvisible(lower)
	for _, k := range keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if kt := tokenize(k); len(kt) > 0 {
			if hasRunInflected(tokens, kt) {
				return true
			}
		} else if fk := stripInvisible(k); fk != "" && strings.Contains(folded, fk) {
			return true
		}
	}
	return false
}

// stripInvisible removes the code points that carry no word of their own and
// must not split or distinguish tokens: ZWJ/ZWNJ (U+200D/U+200C, category Cf;
// Bangla conjuncts), the variation selectors VS15/VS16 (U+FE0E/U+FE0F; emoji
// vs text presentation) and the combining keycap (U+20E3).
func stripInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u200c', '\u200d', '\ufe0e', '\ufe0f', '\u20e3':
			return -1
		}
		return r
	}, s)
}

// tokenize splits lowercased text into tokens: maximal runs of letters,
// combining marks (Bangla virama, vowel signs, candrabindu: Mn/Mc) and digits.
// Everything else separates. stripInvisible runs first so ZWJ/ZWNJ neither
// split a Bangla word nor make "হ্যাঁ" with and without them differ, and a
// lone variation selector (which is category Mn) never becomes a token; a
// token with no letter or digit is dropped. Keywords and phrases go through
// the same function.
func tokenize(lower string) []string {
	fields := strings.FieldsFunc(stripInvisible(lower), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	})
	out := fields[:0]
	for _, f := range fields {
		if strings.IndexFunc(f, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
			out = append(out, f)
		}
	}
	return out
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
	return len(findRuns(tokens, run)) > 0
}

// findRuns returns every start index at which run occurs in tokens as
// consecutive elements (overlapping occurrences included). An empty run
// never matches.
func findRuns(tokens, run []string) []int {
	var starts []int
	if len(run) == 0 {
		return starts
	}
	for i := 0; i+len(run) <= len(tokens); i++ {
		j := 0
		for j < len(run) && tokens[i+j] == run[j] {
			j++
		}
		if j == len(run) {
			starts = append(starts, i)
		}
	}
	return starts
}

// inflectionSuffixes are the English and Banglish/Bangla endings a handover
// keyword's last token may carry in the customer's text: plurals and tenses
// ("managers", "refunded"), possessives and case markers ("managerer",
// "humanke", "complaintta"). A fixed list, not an open prefix, so unrelated
// words that merely start with the keyword ("managerial", "humanity",
// "refundable", "helpful", "personal", "callback") do not escalate.
var inflectionSuffixes = []string{
	"s", "es", "ed", "er", "ere", "ke", "ta", "ti", "re", "ra", "der",
	"কে", "এর", "ের", "টা", "টি", "রা", "রে", "দের",
}

// hasRunInflected is hasRun with an inflected match on the last element:
// run[:n-1] equal consecutive tokens and the token after them is run[n-1]
// itself or run[n-1] plus one of inflectionSuffixes. An empty run never
// matches.
func hasRunInflected(tokens, run []string) bool {
	if len(run) == 0 {
		return false
	}
	last := len(run) - 1
	for i := 0; i+len(run) <= len(tokens); i++ {
		j := 0
		for j < last && tokens[i+j] == run[j] {
			j++
		}
		if j != last {
			continue
		}
		suffix, ok := strings.CutPrefix(tokens[i+last], run[last])
		if ok && (suffix == "" || contains(inflectionSuffixes, suffix)) {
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
// "size":"M"} → ["blue", "m"]) into distinct lowercase tokens, with Bangla
// digits normalised to ASCII (see normalizeBanglaDigits).
func (v catalogVariantRef) attrTokens() []string {
	var m map[string]any
	if err := json.Unmarshal(v.Attrs, &m); err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, val := range m {
		s, ok := val.(string)
		if !ok || s == "" {
			continue
		}
		for _, tok := range tokenize(strings.ToLower(s)) {
			tok = normalizeBanglaDigits(tok)
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
	}
	return out
}

// normalizeBanglaDigits maps Bengali digits ০-৯ (U+09E6–U+09EF) to ASCII
// 0-9, leaving every other rune unchanged ("৪২" → "42"), so a size typed
// in Bangla digits matches the same size stored in ASCII — and reverse.
// Local to variant matching: T20's guardrail/phone normalisation should
// subsume this copy when it lands, not duplicate it.
func normalizeBanglaDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '\u09e6' && r <= '\u09ef' {
			return '0' + (r - '\u09e6')
		}
		return r
	}, s)
}

// normalizeTokens applies normalizeBanglaDigits to every token.
func normalizeTokens(tokens []string) []string {
	out := make([]string, len(tokens))
	for i, t := range tokens {
		out[i] = normalizeBanglaDigits(t)
	}
	return out
}

// matchCandidate is one variant the message matched, with the evidence
// that matched: a SKU token run (every occurrence span
// [s, s+len(skuTokens)) for s in skuStarts) and/or a full attr match. A
// variant matching both ways is still one candidate. skuTokens/attrNeed
// are nil when that evidence is absent. attrNeed is distinct-token by
// the attrTokens contract, and lengths below rely on that.
type matchCandidate struct {
	id        string
	skuTokens []string
	skuStarts []int
	skuSet    map[string]bool
	attrNeed  []string
}

// candidateSubsumedBy reports whether every piece of a's evidence is
// strictly contained in some piece of b's evidence, so a adds nothing b
// does not already say more specifically. Containment is strict (equal
// evidence never subsumes) and is span containment for SKU-vs-SKU, token
// set containment across evidence kinds.
func candidateSubsumedBy(a, b matchCandidate, counts map[string]int, tokens []string) bool {
	if a.skuTokens != nil && !skuSubsumedBy(a, b, counts) {
		return false
	}
	if a.attrNeed != nil && !attrSubsumedBy(a, b, tokens, counts) {
		return false
	}
	return true
}

// skuSubsumedBy reports whether a's SKU match is strictly contained in
// b: every occurrence span inside some occurrence span of b's SKU, or
// its token set a strict subset of b's attr tokens with the SKU entirely
// consumed by one match of b's attrs (the attrs-named-SKU case: SKU
// "WHITE-XL" inside "off-white XL" — but not in "WHITE-XL ar off-white
// XL", where WHITE-XL was typed separately and remains after one
// off/white/xl match consumes its three tokens).
func skuSubsumedBy(a, b matchCandidate, counts map[string]int) bool {
	if b.skuTokens != nil && len(a.skuTokens) < len(b.skuTokens) {
		contained := true
		for _, sa := range a.skuStarts {
			inside := false
			for _, sb := range b.skuStarts {
				if sa >= sb && sa+len(a.skuTokens) <= sb+len(b.skuTokens) {
					inside = true
					break
				}
			}
			if !inside {
				contained = false
				break
			}
		}
		if contained {
			return true
		}
	}
	if b.attrNeed != nil && everyTokenIn(b.attrNeed, a.skuTokens) && len(a.skuSet) < len(b.attrNeed) &&
		skuEntirelyConsumed(a, counts) {
		return true
	}
	return false
}

// skuEntirelyConsumed reports whether one match of the other candidate's
// attrs (one instance of each attr token; the caller has established
// a's SKU token set is a subset of those tokens) leaves fewer instances
// of every SKU token than a single SKU occurrence needs — i.e. every
// SKU token lacks a spare instance beyond that one attr match, so
// every SKU occurrence is entirely consumed by that one attr match.
func skuEntirelyConsumed(a matchCandidate, counts map[string]int) bool {
	return tokensEntirelyConsumed(a.skuTokens, counts)
}

// tokensEntirelyConsumed reports whether one match consuming one
// instance of each token of a superset evidence (the caller has
// established need's token set is a subset of those tokens) leaves
// fewer instances of every token in need than one occurrence of need
// needs — i.e. every token in need lacks a spare instance beyond that
// one match. Counts are the message token frequencies.
func tokensEntirelyConsumed(need []string, counts map[string]int) bool {
	for t, freq := range tokenCountsOf(need) {
		if counts[t]-1 >= freq {
			return false
		}
	}
	return true
}

// attrSubsumedBy reports whether a's attr match is strictly contained
// in b: a strict subset of b's attr tokens only when one match of b's
// attrs consumes every instance of a's attr tokens (a separately
// typed "white XL ar off-white XL" survives, mirroring
// skuEntirelyConsumed for a SKU under attrs — attr evidence is
// bag-of-words, so counts cannot attribute spare instances to a
// separate mention and any spare instance of any of a's tokens, even
// from a repeated subsuming mention, stays ambiguous), or a strict
// subset of b's named-SKU tokens only when every occurrence of each
// of a's attr tokens lies inside some occurrence span of b's SKU (an
// incidental {size:"M"} inside "PJB-BLU-M"; a separately typed "M"
// beside it survives).
func attrSubsumedBy(a, b matchCandidate, tokens []string, counts map[string]int) bool {
	if b.attrNeed != nil && everyTokenIn(b.attrNeed, a.attrNeed) && len(a.attrNeed) < len(b.attrNeed) &&
		tokensEntirelyConsumed(a.attrNeed, counts) {
		return true
	}
	if b.skuTokens != nil && everyTokenIn(b.skuTokens, a.attrNeed) && len(a.attrNeed) < len(b.skuSet) &&
		everyOccurrenceInsideSKU(a.attrNeed, b, tokens) {
		return true
	}
	return false
}

// everyOccurrenceInsideSKU reports whether every occurrence in tokens
// of each need token lies inside some occurrence span of b's SKU.
func everyOccurrenceInsideSKU(need []string, b matchCandidate, tokens []string) bool {
	for _, t := range need {
		for i, tok := range tokens {
			if tok != t {
				continue
			}
			inside := false
			for _, s := range b.skuStarts {
				if i >= s && i < s+len(b.skuTokens) {
					inside = true
					break
				}
			}
			if !inside {
				return false
			}
		}
	}
	return true
}

func tokenSetOf(tokens []string) map[string]bool {
	set := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		set[t] = true
	}
	return set
}

func tokenCountsOf(tokens []string) map[string]int {
	counts := make(map[string]int, len(tokens))
	for _, t := range tokens {
		counts[t]++
	}
	return counts
}

// matchVariant applies the T9 variant-answer heuristic to the message.
// Tokens are digit-normalised first (Bangla digits → ASCII on the message,
// SKU and attrs alike). Evidence per variant:
//
//   - SKU: the SKU's tokens occur in the message as a run of consecutive
//     whole tokens (never a raw substring, so "SB-1" cannot match inside
//     "SB-12" or "XPJB-BLU-M"); every occurrence's span is recorded, so
//     a separately typed short SKU beside the long one ("BLU-M ar
//     PJB-BLU-M") is not hidden behind its contained first occurrence.
//   - Attrs: EVERY distinct attr-value token is present (e.g. "blue m").
//     Matching is never partial — a partial pick would narrow the price
//     snapshot to a guessed variant.
//
// Both kinds are collected together (no tier wins by fiat). A candidate
// is dropped only when every evidence it has is strictly contained in
// another candidate's evidence (see candidateSubsumedBy): "off-white xl"
// drops white {white,xl} (attr and any SKU evidence) in favour of
// off-white {off,white,xl}, and a contained "BLU-M" span drops in favour
// of "PJB-BLU-M" — but only when every "BLU-M" occurrence is contained,
// and a SKU under another's attrs drops only when one attr match
// consumes every instance of its tokens (a separately typed "WHITE-XL
// ar off-white XL" survives); likewise an attr match under another's
// attrs drops only when one superset attr match consumes every
// instance of its tokens ("white XL ar off-white XL" survives — attr
// evidence is bag-of-words, so a repeated subsuming mention also
// survives), and an attr match under another's SKU drops only when
// every occurrence of its tokens lies inside that SKU's spans (a
// separately typed "M" beside "PJB-BLU-M" survives, while
// "PJB-BLU-M ar PJB-BLU-M" still drops the incidental {size:"M"}).
// Disjoint or merely overlapping matches —
// two SKUs, two disjoint attr sets, or one variant's SKU against
// another's attrs — subsume nothing and stay ambiguous. Exactly one
// maximal candidate →
// variant_selected (its id is returned for the price-snapshot
// narrowing); zero or several → no event, the agent's reply asks which
// one.
//
// No transliteration: romanised "lal" does not match the Bangla-script
// token "লাল", so such a message simply has no full match and fails safe
// to an LLM turn.
func matchVariant(text string, list catalogVariants) (matched string, ok bool) {
	if len(list) == 0 {
		return "", false
	}
	tokens := normalizeTokens(tokenize(strings.ToLower(text)))
	counts := tokenCountsOf(tokens)

	var candidates []matchCandidate
	for _, v := range list {
		c := matchCandidate{id: v.ID}
		if skuTokens := normalizeTokens(tokenize(strings.ToLower(v.SKU))); len(skuTokens) > 0 {
			if starts := findRuns(tokens, skuTokens); len(starts) > 0 {
				c.skuTokens, c.skuStarts, c.skuSet = skuTokens, starts, tokenSetOf(skuTokens)
			}
		}
		if need := v.attrTokens(); len(need) > 0 && everyTokenIn(tokens, need) {
			c.attrNeed = need
		}
		if c.skuTokens != nil || c.attrNeed != nil {
			candidates = append(candidates, c)
		}
	}

	var maximal []matchCandidate
	for i, a := range candidates {
		subsumed := false
		for j, b := range candidates {
			if i != j && candidateSubsumedBy(a, b, counts, tokens) {
				subsumed = true
				break
			}
		}
		if !subsumed {
			maximal = append(maximal, a)
		}
	}
	if len(maximal) == 1 {
		return maximal[0].id, true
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
