package gateway

import (
	"fmt"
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
	send := func(acct uuid.UUID, key string) time.Time {
		for {
			w := l.Reserve(acct, key)
			if w == 0 {
				return clock.now
			}
			clock.now = clock.now.Add(w)
		}
	}
	var times []time.Time
	for i := range 10 {
		times = append(times, send(a, fmt.Sprint("m", i)))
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
	// Asking again for the same key keeps its place: same wait, no extra slot.
	full := uuid.New()
	for i := range 3 {
		l.Reserve(full, fmt.Sprint("f", i))
	}
	w1, w2 := l.Reserve(full, "x"), l.Reserve(full, "x")
	if w1 != time.Second || w2 != time.Second {
		t.Errorf("Reserve(x) = %s then %s, want 1s both times", w1, w2)
	}
	// y is behind x: the window at +1s still has room at 3/s, so the same wait.
	if w := l.Reserve(full, "y"); w != time.Second {
		t.Errorf("Reserve(y) = %s, want 1s", w)
	}
	// Another account has its own budget.
	for i := range 3 {
		if w := l.Reserve(b, fmt.Sprint("b", i)); w != 0 {
			t.Fatalf("account B waits %s on account A's budget", w)
		}
	}
}

// A caller that has to wait is not overtaken by a later one: slots go in
// arrival order (first come, first served), so no send starves.
func TestRateLimiterFirstComeFirstServed(t *testing.T) {
	acct := uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(1, clock)
	if w := l.Reserve(acct, "m1"); w != 0 {
		t.Fatalf("m1 waits %s", w)
	}
	if w := l.Reserve(acct, "m2"); w != time.Second {
		t.Fatalf("m2 waits %s, want 1s", w)
	}
	if w := l.Reserve(acct, "m3"); w != 2*time.Second {
		t.Fatalf("m3 waits %s, want 2s", w)
	}
	// At m2's slot a newcomer asks first: it queues behind m3, it does not take m2's slot.
	clock.now = t0.Add(time.Second)
	if w := l.Reserve(acct, "m4"); w != 2*time.Second {
		t.Fatalf("newcomer m4 waits %s at m2's slot, want 2s (behind m3)", w)
	}
	if w := l.Reserve(acct, "m2"); w != 0 {
		t.Fatalf("m2 at its slot waits %s", w)
	}
	clock.now = t0.Add(2 * time.Second)
	if w := l.Reserve(acct, "m3"); w != 0 {
		t.Fatalf("m3 at its slot waits %s", w)
	}
}

// The limit holds on actual sends: a caller back late for its slot does not
// send in a window another caller already filled.
func TestRateLimiterLateReturnKeepsLimit(t *testing.T) {
	acct := uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(1, clock)
	l.Reserve(acct, "m1") // sent at t0
	l.Reserve(acct, "m2") // slot t0+1s
	l.Reserve(acct, "m3") // slot t0+2s
	clock.now = t0.Add(2 * time.Second)
	if w := l.Reserve(acct, "m3"); w != 0 { // on time
		t.Fatalf("m3 waits %s", w)
	}
	if w := l.Reserve(acct, "m2"); w != time.Second { // late, and m3 just sent
		t.Fatalf("late m2 waits %s, want 1s", w)
	}
	clock.now = t0.Add(3 * time.Second)
	if w := l.Reserve(acct, "m2"); w != 0 {
		t.Fatalf("m2 waits %s after the window cleared", w)
	}
}

// Unused reservations expire and idle accounts are forgotten.
func TestRateLimiterSweep(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(1, clock)
	l.Reserve(a, "m1")
	l.Reserve(a, "gone") // reserved at t0+1s, never comes back
	clock.now = t0.Add(2 * time.Minute)
	l.Reserve(b, "x")
	if n := l.accounts(); n != 1 { // b only
		t.Errorf("tracked accounts after sweep = %d, want 1", n)
	}
	// The expired key is a newcomer again: it gets a fresh slot, now.
	if w := l.Reserve(a, "gone"); w != 0 {
		t.Errorf("expired reservation still held: waits %s", w)
	}
}
