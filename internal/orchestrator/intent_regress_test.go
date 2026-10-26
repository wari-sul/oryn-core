package orchestrator

import (
	"reflect"
	"testing"
)

// Regression tests for the whole-token keyword rule and the question guard
// (intent.go). A false Affirm at checkout_collect commits the order and takes
// stock, so each message here pins one way an ordinary question or sentence
// used to read as a confirmation (or a refusal).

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
		// Substrings of longer words used to fire Deny.
		{"na inside nagad", "ok nagad e pay korbo", false, true, false},
		{"no inside now", "yes please send it now", false, true, false},
		{"na inside Banani", "thik ache, Banani te pathan", false, true, false},
		{"na inside bangla word", "নাম", false, false, false},
		{"bangla naki is not na", "নাকি", false, false, false},
		// Short replies still confirm.
		{"bare hobe", "hobe", false, true, false},
		{"ha hobe", "ha hobe", false, true, false},
		{"hobe with a full stop", "hobe.", false, true, false},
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
		{"single-word phrase kinbo", "kinbo", false, true, false},
		{"single-word phrase inside a word", "akinbo", false, false, false},
		{"single-word phrase paiso", "paiso", false, true, false},
		{"single-word phrase inside another", "paisotto", false, false, false},
		{"multi-word deny phrase boundary", "lagbe nai", false, false, false},
		{"multi-word deny phrase", "lagbe na", false, false, true},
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
	}
	for _, c := range cases {
		got := tokenize(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("tokenize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHandoverKeywordWholeTokens(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		keywords []string
		want     bool
	}{
		{"single word fires", "manager please", []string{"manager"}, true},
		{"single word inside a longer word", "managerial", []string{"manager"}, false},
		{"single word as a longer word's prefix", "managerial role", []string{"manager"}, false},
		{"single word as a longer word's suffix", "submanager", []string{"manager"}, false},
		{"single word with punctuation and case", "MANAGER, please", []string{"manager"}, true},
		{"multi-word keyword fires", "can i talk to human please", []string{"talk to human"}, true},
		{"multi-word keyword with punctuation", "talk, to human!", []string{"talk to human"}, true},
		{"multi-word keyword last word extended", "talk to humanity", []string{"talk to human"}, false},
		{"multi-word keyword first word glued", "xtalk to human", []string{"talk to human"}, false},
		{"multi-word keyword words not adjacent", "talk to the human", []string{"talk to human"}, false},
		{"keyword padded with spaces", "manager", []string{"  Manager "}, true},
		{"bangla keyword in punctuation", "(ম্যানেজার) দিন", []string{"ম্যানেজার"}, true},
		{"bangla keyword with ZWNJ in text", "ম্যানেজার\u200c", []string{"ম্যানেজার"}, true},
		{"bangla keyword as a prefix of a longer word", "ম্যানেজারিয়াল", []string{"ম্যানেজার"}, false},
		{"emoji keyword", "this is bad 😡", []string{"😡"}, true},
		{"emoji keyword absent", "this is fine", []string{"😡"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HandoverKeyword(c.text, c.keywords); got != c.want {
				t.Errorf("HandoverKeyword(%q, %q) = %v, want %v", c.text, c.keywords, got, c.want)
			}
		})
	}
}
