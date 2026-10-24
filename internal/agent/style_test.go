package agent

import (
	"strings"
	"testing"
)

func TestStripEmDash(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"no dash passthrough", "Delivery charge: ৳60 flat.", "Delivery charge: ৳60 flat."},
		{"empty", "", ""},
		{"spaced", "I must be straight with you \u2014 we sell shirts", "I must be straight with you, we sell shirts"},
		{"spaced twice", "a \u2014 b \u2014 c", "a, b, c"},
		{"unspaced words", "yes\u2014no", "yes, no"},
		{"digit range", "Delivery in 10\u201420 days", "Delivery in 10-20 days"},
		{"bangla digit range", "১০\u2014২০ দিন", "১০-২০ দিন"},
		{"chained range", "1\u20142\u20143", "1-2-3"},
		{"bangla text", "আমরা জিন্স রাখি না \u2014 শার্ট আছে", "আমরা জিন্স রাখি না, শার্ট আছে"},
		{"comma before", "well, \u2014 ok", "well, ok"},
		{"comma after", "well \u2014, ok", "well, ok"},
		{"double comma artefact", "well,\u2014, ok", "well, ok"},
		{"dash run", "wait \u2014\u2014 what", "wait, what"},
		{"double spaces", "a  \u2014  b", "a, b"},
		{"leading", "\u2014 hello", "hello"},
		{"trailing", "hello \u2014", "hello"},
		{"before newline", "one \u2014\ntwo", "one\ntwo"},
		{"before full stop", "wait \u2014.", "wait."},
		{"en dash kept", "10\u201320 and a-b", "10\u201320 and a-b"},
		{"en dash kept next to em dash", "10\u201320 \u2014 ok", "10\u201320, ok"},
		{"fallback text is clean", GuardrailFallbackText, GuardrailFallbackText},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := StripEmDash(c.in)
			if got != c.want {
				t.Fatalf("StripEmDash(%q) = %q, want %q", c.in, got, c.want)
			}
			if strings.Contains(got, "\u2014") {
				t.Fatalf("em dash survived in %q", got)
			}
			if again := StripEmDash(got); again != got {
				t.Fatalf("not idempotent: %q -> %q", got, again)
			}
		})
	}
}
