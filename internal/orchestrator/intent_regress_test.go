package orchestrator

import (
	"reflect"
	"testing"
)

// Regression tests for the whole-token keyword rule, the question guard, the
// Affirm allowlist and the asymmetric Deny (intent.go). A false Affirm at
// checkout_collect commits the order and takes stock, so each message here
// pins one way an ordinary question, sentence or refusal used to read as a
// confirmation (or a refusal).

func TestClassifyWholeTokensAndQuestionGuard(t *testing.T) {
	cases := []struct {
		name                 string
		text                 string
		status, affirm, deny bool
	}{
		// Questions that carry an affirm token must not confirm.
		{"hobe in a price question", "total koto hobe?", false, false, false},
		{"hobe in a date question", "delivery kobe hobe?", false, false, false},
		{"pack substring of packaging", "packaging kemon?", false, false, false},
		{"question word without a question mark", "total koto hobe", false, false, false},
		{"question mark without a question word", "ok?", false, false, false},
		{"fullwidth question mark", "ok？", false, false, false},
		{"keno", "keno confirm korbo", false, false, false},
		{"naki", "ok naki", false, false, false},
		{"bangla question word", "হ্যাঁ কত", false, false, false},
		{"bangla question word ki", "হ্যাঁ কি", false, false, false},
		{"bangla question word ki, long vowel", "হ্যাঁ কী", false, false, false},
		// Substrings of longer words must not fire Deny; the message is not a
		// clean confirmation either (extra words), so it goes to the LLM turn.
		{"na inside nagad", "ok nagad e pay korbo", false, false, false},
		{"no inside now", "yes please send it now", false, false, false},
		{"na inside Banani", "thik ache, Banani te pathan", false, false, false},
		{"na inside bangla word", "নাম", false, false, false},
		{"bangla naki is not na", "নাকি", false, false, false},
		// Short replies still confirm.
		{"ha hobe", "ha hobe", false, true, false},
		{"bare hobe is only filler", "hobe", false, false, false},
		{"bangla yes", "হ্যাঁ", false, true, false},
		// Bangla token among punctuation and emoji.
		{"bangla yes in brackets", "(হ্যাঁ)!", false, true, false},
		{"bangla yes before danda", "হ্যাঁ।", false, true, false},
		{"bangla yes with emoji", "👍 হ্যাঁ 👍", false, true, false},
		{"bangla yes with ZWNJ", "হ\u200c্যাঁ", false, true, false},
		{"bangla yes with ZWJ", "হ্\u200dযাঁ", false, true, false},
		{"bangla no in dots", "...না...", false, false, true},
		{"bangla no", "না", false, false, true},
		{"bangla where", "এই কোথায়?", true, false, false},
		// Deny and Status are not touched by the guard; Deny clears Affirm.
		{"hobe na", "hobe na", false, false, true},
		{"deny question", "kinbo na?", false, false, true},
		{"deny with affirm token", "ok na", false, false, true},
		{"status question", "amar order ta kothay?", true, false, false},
		{"status english", "where is my order", true, false, false},
		{"status keyword in a longer word", "tracking", false, false, false},
		// Phrase boundaries: start and end on a token.
		{"phrase thik ache", "thik ache", false, true, false},
		{"phrase glued before", "xthik ache", false, false, false},
		{"phrase order kore dao", "order kore dao", false, true, false},
		{"phrase glued before (no affirm token)", "xorder kore dao", false, false, false},
		{"phrase split by a word", "order ta kore dao", false, false, false},
		{"phrase suffix glued", "order kore daoo", false, false, false},
		{"filler alone is not strong", "kinbo", false, false, false},
		{"filler inside a word", "akinbo", false, false, false},
		{"filler paiso", "paiso", false, false, false},
		{"multi-word deny phrase", "lagbe na", false, false, true},
		{"multi-word deny phrase with nai", "lagbe nai", false, false, true},
		{"empty", "", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Classify(c.text)
			if got.Status != c.status || got.Affirm != c.affirm || got.Deny != c.deny {
				t.Errorf("Classify(%q) = %+v, want status=%v affirm=%v deny=%v", c.text, got, c.status, c.affirm, c.deny)
			}
		})
	}
}

// Each of these used to commit the order: the refusal is glued onto a verb or
// is an English/Banglish negation. Deny must be true and Affirm false.
func TestClassifyDenyIsBroaderThanAffirm(t *testing.T) {
	for _, text := range []string{
		"confirm korbona", "ok order korbona", "ok, ami nibona", "thik ache, lagbena",
		"ok, kinbona", "ok hobena", "ok chaina", "ok lagbe nai", "thik ache dorkar nai",
		"ok nai", "ok naa", "ok nibo naa", "ok not now", "ok, not interested", "ok noo",
		"ok nooo", "ok cancelled", "ok canceled", "ok cancel", "ok লাগবেনা", "ok নিবোনা",
		"ok চাইনা", "ok দরকার নাই", "ok nei", "ok dorkar nai", "yes but dont",
	} {
		t.Run(text, func(t *testing.T) {
			got := Classify(text)
			if !got.Deny || got.Affirm {
				t.Errorf("Classify(%q) = %+v, want deny=true affirm=false", text, got)
			}
		})
	}
}

// Words that merely contain a refusal must not read as Deny.
func TestClassifyNoFalseDeny(t *testing.T) {
	for _, text := range []string{
		"nagad", "Banani", "now", "know", "kamna", "banana", "নাম", "নাকি",
		"ok nagad e pay korbo", "thik ache, Banani te pathan", "yes please send it now",
		"cash on delivery hobe", "nogod", "noon", "snow",
	} {
		t.Run(text, func(t *testing.T) {
			if got := Classify(text); got.Deny {
				t.Errorf("Classify(%q).Deny = true, want false", text)
			}
		})
	}
}

// The commit gate is an allowlist: a strong affirm word plus nothing but
// affirm/filler words, no question, no refusal.
func TestClassifyNotAffirm(t *testing.T) {
	for _, text := range []string{
		"exchange hobe", "cash on delivery hobe", "size change hobe",
		"delivery charge kto hobe", "thik ache but total kto", "ok kmn lagbe",
		"ok koi theke pathaben", "kokhon pabo ok", "kivabe payment korbo",
		"koydin lagbe ok", "ok kotodin lagbe", "ok kothai pathaben",
		"হ্যাঁ কিভাবে পেমেন্ট করবো", "হ্যাঁ কখন পাবো", "হ্যাঁ কোন কুরিয়ার", "হ্যাঁ কেন",
		"ok what is the total", "yes how much is delivery", "is it ok", "ok when will it arrive",
		"ektu wait koren", "amake call koren", "bhai ektu kom koren", "ami pore order korbo",
		"kalke confirm korbo", "pore nibo", "ok wait", "ok let me think", "gift pack hobe",
		"thik ache, Banani te pathan", "ok nagad e pay korbo", "yes please send it now",
		// filler without a strong word, and strong words with a question.
		"hobe", "koren", "kinbo", "ok kobe pabo", "ok keno", "confirm korbo ki",
	} {
		t.Run(text, func(t *testing.T) {
			if got := Classify(text); got.Affirm {
				t.Errorf("Classify(%q).Affirm = true, want false", text)
			}
		})
	}
}

func TestClassifyAffirm(t *testing.T) {
	for _, text := range []string{
		"ha", "haa", "haan", "hae", "ji", "jee", "জি", "হ্যা", "হ্যাঁ", "ok", "okk", "okey",
		"yess", "confirmed", "thikache", "thik ache", "ঠিক আছে", "ওকে",
		"অর্ডার কনফার্ম করুন", "order kore den", "order kore dao", "confirm koren",
		"yes confirm", "yes, please confirm", "ok bhai confirm koren", "OK!", "Yes.",
		"hae kinbo", "yes thik ache", "ha hobe", "ok ami nibo",
		"thik ase", "order koren", "order ta dao", "confirm koro", "yes confirm the order",
	} {
		t.Run(text, func(t *testing.T) {
			got := Classify(text)
			if !got.Affirm || got.Deny || got.Status {
				t.Errorf("Classify(%q) = %+v, want affirm only", text, got)
			}
		})
	}
}

func TestHasPhraseTokenBoundaries(t *testing.T) {
	cases := []struct {
		phrase, text string
		want         bool
	}{
		{"hobe na", "hobe na", true},
		{"hobe na", "ar hobe na, thanks", true},
		{"hobe na", "hobe nai", false},
		{"hobe na", "shobe na", false},
		{"hobe na", "hobe  na", true}, // runs of separators are one boundary
		{"hobe na", "hobe, na", true},
		{"hobe na", "na hobe", false}, // order matters
	}
	for _, c := range cases {
		if got := hasPhrase([]string{c.phrase}, tokenize(c.text)); got != c.want {
			t.Errorf("hasPhrase(%q, %q) = %v, want %v", c.phrase, c.text, got, c.want)
		}
	}
}

func TestTokenizeBangla(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"হ্যাঁ", []string{"হ্যাঁ"}},
		{"(হ্যাঁ)!", []string{"হ্যাঁ"}},
		{"হ্যাঁ, ঠিক আছে।", []string{"হ্যাঁ", "ঠিক", "আছে"}},
		{"হ\u200c্যাঁ", []string{"হ্যাঁ"}}, // ZWNJ dropped
		{"হ্\u200dযাঁ", []string{"হ্যাঁ"}}, // ZWJ dropped
		{"ok nagad e", []string{"ok", "nagad", "e"}},
		{"size-m, 500tk", []string{"size", "m", "500tk"}}, // input is already lowercased
		{"১২৩ টাকা", []string{"১২৩", "টাকা"}},
		{"😡!!", []string{}},
		{"thanks ❤\ufe0f", []string{"thanks"}},  // VS16 is not a token
		{"1\u20e3 ok", []string{"1", "ok"}},     // keycap mark dropped
		{"\u0301 ok \u09cd", []string{"ok"}},    // marks alone are not tokens
		{"☹\ufe0f☹\ufe0f", []string{}},          // symbols only
		{"ok\ufe0e now", []string{"ok", "now"}}, // VS15 dropped
		{"ঁ হ্যাঁ ্", []string{"হ্যাঁ"}},        // a bare candrabindu / virama is not a token
	}
	for _, c := range cases {
		got := tokenize(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("tokenize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHandoverKeywordInflectedLastToken(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		keywords []string
		want     bool
	}{
		{"single word fires", "manager please", []string{"manager"}, true},
		{"glued bangla-ish suffix", "managerke dao", []string{"manager"}, true},
		{"possessive suffix", "managerer sathe kotha bolbo", []string{"manager"}, true},
		{"plural", "managers", []string{"manager"}, true},
		{"human suffix", "humanke dao", []string{"human"}, true},
		{"human plural", "humans only", []string{"human"}, true},
		{"complaint plural", "complaints", []string{"complaint"}, true},
		{"complaint suffix and question", "complaintta niben?", []string{"complaint"}, true},
		{"refund plural", "refunds", []string{"refund"}, true},
		{"refund past tense and question", "refunded?", []string{"refund"}, true},
		{"refund suffix", "refundta koben", []string{"refund"}, true},
		{"seeded keywords together", "refundta koben", []string{"manager", "human", "complaint", "refund"}, true},
		{"managerial is not an inflection", "managerial", []string{"manager"}, false},
		{"humanity is not an inflection", "humanity", []string{"human"}, false},
		{"humanity after a multi-word keyword", "talk to humanity", []string{"talk to human"}, false},
		{"refundable is not an inflection", "eta ki refundable?", []string{"refund"}, false},
		{"helpful", "very helpful, thanks", []string{"help"}, false},
		{"personal", "personal use er jonno", []string{"person"}, false},
		{"administration", "administration", []string{"admin"}, false},
		{"ownership", "ownership", []string{"owner"}, false},
		{"callback", "callback", []string{"call"}, false},
		{"managerer", "managerer sathe", []string{"manager"}, true},
		{"bangla genitive suffix", "ম্যানেজারের সাথে", []string{"ম্যানেজার"}, true},
		{"bangla plural suffix", "ম্যানেজাররা", []string{"ম্যানেজার"}, true},
		{"bangla unrelated continuation", "ম্যানেজারিয়াল", []string{"ম্যানেজার"}, false},
		{"keyword only as a suffix of the token", "submanager", []string{"manager"}, false},
		{"keyword in the middle of the token", "xmanagerx", []string{"manager"}, false},
		{"truncated keyword", "manag er sathe kotha bolbo", []string{"manager"}, false},
		{"single word with punctuation and case", "MANAGER, please", []string{"manager"}, true},
		{"multi-word keyword fires", "can i talk to human please", []string{"talk to human"}, true},
		{"multi-word keyword with punctuation", "talk, to human!", []string{"talk to human"}, true},
		{"multi-word keyword prefix on the last token", "talk to humans", []string{"talk to human"}, true},
		{"multi-word keyword first word glued", "xtalk to human", []string{"talk to human"}, false},
		{"multi-word keyword first word extended", "talks to human", []string{"talk to human"}, false},
		{"multi-word keyword words not adjacent", "talk to the human", []string{"talk to human"}, false},
		{"keyword padded with spaces", "manager", []string{"  Manager "}, true},
		{"bangla keyword in punctuation", "(ম্যানেজার) দিন", []string{"ম্যানেজার"}, true},
		{"bangla keyword with ZWNJ in text", "ম্যানেজার\u200c", []string{"ম্যানেজার"}, true},
		{"bangla keyword with a glued suffix", "ম্যানেজারকে দিন", []string{"ম্যানেজার"}, true},
		{"bangla keyword as a suffix of a longer word", "সাবম্যানেজার", []string{"ম্যানেজার"}, false},
		{"emoji keyword", "this is bad 😡", []string{"😡"}, true},
		{"emoji keyword absent", "this is fine", []string{"😡"}, false},
		{"VS16 does not make a keyword", "thanks ❤\ufe0f", []string{"☹\ufe0f"}, false},
		{"emoji keyword matches itself", "☹\ufe0f☹\ufe0f", []string{"☹\ufe0f"}, true},
		{"emoji keyword in text without VS16", "so sad ☹", []string{"☹\ufe0f"}, true},
		{"literal VS16 call", "thanks ❤️", []string{"☹️"}, false},
		{"literal VS16 match", "☹️☹️", []string{"☹️"}, true},
		{"blank keywords never match", "human", []string{"", "  "}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HandoverKeyword(c.text, c.keywords); got != c.want {
				t.Errorf("HandoverKeyword(%q, %q) = %v, want %v", c.text, c.keywords, got, c.want)
			}
		})
	}
}

// The Affirm allowlist must never contain a word that refuses or asks: a
// future filler such as "na" or "ki" would reopen the commit gate. Deny and
// the question words are also checked in Classify, but this pins the lists
// themselves (T11 reuses them).
func TestAffirmAllowlistInvariants(t *testing.T) {
	for w := range affirmAllowed {
		if denyToken(w) {
			t.Errorf("allowlisted %q is a deny token", w)
		}
		if contains(questionTokens, w) {
			t.Errorf("allowlisted %q is a question word", w)
		}
	}
	for _, p := range affirmStrongPhrases {
		for _, w := range tokenize(p) {
			if denyToken(w) {
				t.Errorf("strong phrase %q has deny token %q", p, w)
			}
			if contains(questionTokens, w) {
				t.Errorf("strong phrase %q has question word %q", p, w)
			}
		}
		if hasDeny(tokenize(p)) {
			t.Errorf("strong phrase %q reads as Deny", p)
		}
		if got := Classify(p); !got.Affirm {
			t.Errorf("strong phrase %q does not classify as Affirm: %+v", p, got)
		}
	}
	for _, w := range affirmStrongTokens {
		if got := Classify(w); !got.Affirm {
			t.Errorf("strong token %q does not classify as Affirm: %+v", w, got)
		}
	}
}
