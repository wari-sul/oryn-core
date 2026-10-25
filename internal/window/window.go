// Package window computes the messaging window of a channel: how long after a
// customer's last message the business may still reply freely (Messenger: 24 h,
// CONCEPT §12). It is pure — callers pass the times — so the gateway, T10's
// pending_news path and tests share one rule.
package window

import "time"

// Default is Messenger's standard messaging window.
const Default = 24 * time.Hour

// Open reports whether a reply is allowed at now, given the customer's last
// inbound message at lastInbound and a window of d. The window closes at exactly
// lastInbound+d (conservative: a send at 24 h sharp is already outside). A zero
// lastInbound (the customer never wrote), a non-positive d, or a lastInbound
// after now (clock skew) counts as closed.
func Open(lastInbound, now time.Time, d time.Duration) bool {
	return Remaining(lastInbound, now, d) > 0
}

// Remaining is how long the window stays open after now; 0 once it has closed
// (and for the same degenerate inputs Open treats as closed).
func Remaining(lastInbound, now time.Time, d time.Duration) time.Duration {
	if lastInbound.IsZero() || d <= 0 || lastInbound.After(now) {
		return 0
	}
	return max(0, d-now.Sub(lastInbound))
}
