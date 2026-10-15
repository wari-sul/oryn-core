package gateway

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func TestRateLimiterPerAccountPerSecond(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	l := NewRateLimiter(3, clock)
	// send waits as a caller would (snoozing for the returned delay) and returns
	// the send time.
	send := func(acct uuid.UUID) time.Time {
		for {
			w := l.Reserve(acct)
			if w == 0 {
				return clock.now
			}
			clock.now = clock.now.Add(w)
		}
	}
	var times []time.Time
	for range 10 {
		times = append(times, send(a))
	}
	// No one-second window holds more than 3 sends …
	for i := 3; i < len(times); i++ {
		if d := times[i].Sub(times[i-3]); d < time.Second {
			t.Errorf("sends %d and %d are %s apart: 4 sends within a second", i-3, i, d)
		}
	}
	// … and nobody waits longer than needed: 10 sends at 3/s end at 3s.
	if got := times[9].Sub(times[0]); got != 3*time.Second {
		t.Errorf("10 sends took %s, want 3s", got)
	}
	// Over budget, Reserve takes nothing: asking again gives the same wait.
	full := uuid.New()
	for range 3 {
		l.Reserve(full)
	}
	w1, w2 := l.Reserve(full), l.Reserve(full)
	if w1 != time.Second || w2 != time.Second {
		t.Errorf("over-budget Reserve = %s then %s, want 1s both times", w1, w2)
	}
	// Another account has its own budget.
	for range 3 {
		if w := l.Reserve(b); w != 0 {
			t.Fatalf("account B waits %s on account A's budget", w)
		}
	}
	// Idle accounts are forgotten.
	clock.now = clock.now.Add(2 * time.Minute)
	l.Reserve(b)
	if n := l.accounts(); n != 1 { // b only
		t.Errorf("tracked accounts after sweep = %d, want 1", n)
	}
}
