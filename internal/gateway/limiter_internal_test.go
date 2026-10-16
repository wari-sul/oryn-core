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

// A caller back late for its turn keeps its place: one that came on time but
// is behind it in line waits, and the limit still holds.
func TestRateLimiterLateReturnKeepsPlace(t *testing.T) {
	acct := uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(1, clock)
	l.Reserve(acct, "m1") // sent at t0
	l.Reserve(acct, "m2") // turn t0+1s
	l.Reserve(acct, "m3") // turn t0+2s
	clock.now = t0.Add(2 * time.Second)
	if w := l.Reserve(acct, "m3"); w != time.Second { // on time, but m2 is ahead
		t.Fatalf("m3 waits %s, want 1s behind m2", w)
	}
	if w := l.Reserve(acct, "m2"); w != 0 { // late, still first
		t.Fatalf("late m2 waits %s", w)
	}
	if w := l.Reserve(acct, "m3"); w != time.Second { // the window holds m2's send
		t.Fatalf("m3 waits %s after m2 sent, want 1s", w)
	}
	clock.now = t0.Add(3 * time.Second)
	if w := l.Reserve(acct, "m3"); w != 0 {
		t.Fatalf("m3 waits %s once the window cleared", w)
	}
}

// As the queue behaves: every snoozed caller returns some time after its turn
// (poll delay). Sends still go in arrival order (window by window), never over
// the limit, and each within a bounded time of its ideal turn.
func TestRateLimiterBacklogWithLateReturns(t *testing.T) {
	const perSecond, jobs = 3, 30
	acct := uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(perSecond, clock)
	type ret struct {
		at time.Time
		id int
	}
	var due []ret // callers waiting to come back
	for id := range jobs {
		due = append(due, ret{t0, id})
	}
	var order []int
	var times []time.Time
	for steps := 0; len(due) > 0; steps++ {
		if steps > 100*jobs {
			t.Fatalf("no progress: %d callers still waiting after %d calls", len(due), steps)
		}
		// The earliest return next (ties: earlier arrival first).
		i := 0
		for k, r := range due {
			if r.at.Before(due[i].at) || r.at.Equal(due[i].at) && r.id < due[i].id {
				i = k
			}
		}
		r := due[i]
		due = append(due[:i], due[i+1:]...)
		clock.now = r.at
		if w := l.Reserve(acct, fmt.Sprint(r.id)); w > 0 {
			delay := time.Duration(50+37*r.id%150) * time.Millisecond // 50–200ms late
			due = append(due, ret{r.at.Add(w + delay), r.id})
			continue
		}
		order, times = append(order, r.id), append(times, r.at)
	}
	// Arrival order across windows; within one window (perSecond places) the
	// callers may send in whichever order they come back.
	for i, id := range order {
		if id/perSecond != i/perSecond {
			t.Fatalf("send order %v: %d left its window", order, id)
		}
	}
	for i := perSecond; i < len(times); i++ {
		if d := times[i].Sub(times[i-perSecond]); d < time.Second {
			t.Errorf("sends %d and %d are %s apart: over the limit", i-perSecond, i, d)
		}
	}
	// Each send within a bounded drift of its ideal turn (i/perSecond s): at most
	// one late return (≤ 200ms here, plus margin) per window ahead of it — the
	// throughput cost of late returns tracked in #27, not unbounded.
	for i, at := range times {
		ideal := t0.Add(time.Duration(i/perSecond) * time.Second)
		if late := at.Sub(ideal); late > time.Duration(i/perSecond+1)*250*time.Millisecond {
			t.Errorf("send %d at +%s, ideal +%s", i, at.Sub(t0), ideal.Sub(t0))
		}
	}
}

// A caller that stops coming back loses its place, so it holds up the line
// for no longer than its grace.
func TestRateLimiterVanishedWaiter(t *testing.T) {
	acct := uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(1, clock)
	l.Reserve(acct, "m1")   // sent
	l.Reserve(acct, "gone") // turn t0+1s, never returns
	l.Reserve(acct, "m3")   // turn t0+2s
	clock.now = t0.Add(5 * time.Second)
	if w := l.Reserve(acct, "m3"); w == 0 {
		t.Fatal("m3 went ahead of a waiter still within its grace")
	}
	clock.now = t0.Add(time.Second + waiterGrace + time.Millisecond)
	if w := l.Reserve(acct, "m3"); w != 0 {
		t.Fatalf("m3 still waits %s after the vanished waiter's grace", w)
	}
}

// Waiters that stop coming back and idle accounts are forgotten.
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

// A vanished waiter that had a long wait holds the line for waiterGrace past
// its turn, not for as long again as it had waited.
func TestRateLimiterVanishedLongWaiter(t *testing.T) {
	acct := uuid.New()
	t0 := time.Unix(1_000_000, 0)
	clock := &fakeClock{now: t0}
	l := NewRateLimiter(1, clock)
	l.Reserve(acct, "m0") // sent at t0
	for i := 1; i <= 15; i++ {
		l.Reserve(acct, fmt.Sprint("a", i)) // turns t0+1s … t0+15s
	}
	if w := l.Reserve(acct, "gone"); w != 16*time.Second { // turn t0+16s, never returns
		t.Fatalf("gone waits %s, want 16s", w)
	}
	for i := 1; i <= 15; i++ { // everyone ahead sends on time
		clock.now = t0.Add(time.Duration(i) * time.Second)
		if w := l.Reserve(acct, fmt.Sprint("a", i)); w != 0 {
			t.Fatalf("a%d waits %s at its turn", i, w)
		}
	}
	clock.now = t0.Add(16*time.Second + waiterGrace + time.Millisecond)
	if w := l.Reserve(acct, "late"); w != 0 {
		t.Fatalf("newcomer waits %s: the vanished waiter still holds the line past its grace", w)
	}
}
