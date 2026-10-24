package agent

import (
	"regexp"
	"strings"
)

const emDash = "\u2014"

var (
	// digitDashRe is an em dash between two digits (any script: 10—20,
	// ১০—২০): a numeric range, written with a hyphen.
	digitDashRe = regexp.MustCompile(`(\p{Nd})` + emDash + `(\p{Nd})`)

	// dashRunRe is a run of em dashes with the spaces (and a stray comma)
	// around it, so the replacement never leaves ", ," or double spaces.
	dashRunRe = regexp.MustCompile(`[ \t]*,?(?:[ \t]*` + emDash + `)+[ \t]*,?[ \t]*`)
)

// StripEmDash removes every em dash (U+2014) from a customer-facing reply
// (the human does not want them in agent output; the prompt asks, this
// guarantees). A numeric range "10—20" becomes "10-20"; any other dash,
// spaced or not, becomes ", " (a dash that opens or closes the text or a
// line is dropped with its spaces). En dashes, hyphens and all other text
// are left byte-identical. The result contains no em dash, so the function
// is idempotent.
func StripEmDash(s string) string {
	if !strings.Contains(s, emDash) {
		return s
	}
	// Chained ranges (1—2—3) share a digit, so one pass is not enough.
	for digitDashRe.MatchString(s) {
		s = digitDashRe.ReplaceAllString(s, "$1-$2")
	}
	var b strings.Builder
	last := 0
	for _, m := range dashRunRe.FindAllStringIndex(s, -1) {
		b.WriteString(s[last:m[0]])
		atEdge := m[0] == 0 || s[m[0]-1] == '\n' || m[1] == len(s) || strings.IndexByte("\n.!?;:", s[m[1]]) >= 0
		if !atEdge {
			b.WriteString(", ")
		}
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}
