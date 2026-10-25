package gateway

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/events"
)

func TestMaskKeepsTheLastFourCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "***",
		"abc":              "***",
		"abcd":             "***",
		"abcde":            "***bcde",
		"7000000000000001": "***0001",
		"psid:7000000001":  "***0001",
		"আমি একটা পাঞ্জাবি চাই": "*** চাই",
	} {
		if got := mask(in); got != want {
			t.Errorf("mask(%q) = %q, want %q", in, got, want)
		}
	}
}

// The message.in key's channel must be the channel the account was resolved
// under (#34): the matching key builds, any other is refused, and the event
// schema is untouched.
func TestMessageInKeyChannelMustMatchTheResolvedAccount(t *testing.T) {
	acct, tenant := uuid.New(), uuid.New()
	m := InboundMessage{SenderID: "s1", MessageID: "m1", Text: "hi"}
	at := time.Now()

	ev, err := newMessageIn("messenger", acct, tenant, events.MessageInKey("messenger", acct, "m1"), m, at)
	if err != nil {
		t.Fatalf("matching key refused: %v", err)
	}
	if want := "messenger:" + acct.String() + ":msg:m1"; ev.DedupeKey != want || ev.ChannelAccountID != acct || ev.TenantID != tenant {
		t.Errorf("event = %+v, want key %q", ev, want)
	}
	for name, key := range map[string]string{
		"another channel":     events.MessageInKey("mock", acct, "m1"),
		"channel prefix only": "messenger2:" + acct.String() + ":msg:m1",
		"no channel":          ":" + acct.String() + ":msg:m1",
		"not a key":           "m1",
	} {
		if _, err := newMessageIn("messenger", acct, tenant, key, m, at); err == nil {
			t.Errorf("%s: key %q accepted for a messenger account", name, key)
		}
	}
}

func TestGraphPermanent(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		status, code, subcode      int
		transientFlag, wantPermant bool
	}{
		{"429", 429, 0, 0, false, false},
		{"500", 500, 0, 0, false, false},
		{"500 with a permanent code", 500, 100, 0, false, false},
		{"599", 599, 0, 0, false, false},
		{"400", 400, 0, 0, false, true},
		{"403", 403, 0, 0, false, true},
		{"code 100", 400, 100, 0, false, true},
		{"code 190", 401, 190, 0, false, true},
		{"code 10", 403, 10, 0, false, true},
		{"subcode 2018278", 400, 0, 2018278, false, true},
		{"subcode 2018278 beats a temporary code", 400, 2, 2018278, false, true},
		{"code 200", 403, 200, 0, false, true},
		{"code 250", 400, 250, 0, false, true},
		{"code 299", 400, 299, 0, false, true},
		{"rate limit code 4 beats a 400", 400, 4, 0, false, false},
		{"rate limit code 17", 400, 17, 0, false, false},
		{"rate limit code 32", 403, 32, 0, false, false},
		{"rate limit code 613", 400, 613, 0, false, false},
		{"temporary code 2", 400, 2, 0, false, false},
		{"is_transient flag", 400, 100, 0, true, false},
		{"408", 408, 0, 0, false, false},
		{"unexpected 3xx", 302, 0, 0, false, false},
	} {
		if got := graphPermanent(tc.status, tc.code, tc.subcode, tc.transientFlag); got != tc.wantPermant {
			t.Errorf("%s: graphPermanent = %v, want %v", tc.name, got, tc.wantPermant)
		}
	}
}
